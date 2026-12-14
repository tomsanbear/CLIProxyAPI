#!/usr/bin/env bash
# Rehearse the nginx front proxy against throwaway proxy copies. Nothing live is touched.
#
# Layout (all under one fresh run dir in ~/.local/share/cliproxyapi/dry/):
#   fake OpenAI-compatible provider  127.0.0.1:8330  (rehearsal/fake_provider.py)
#   proxy copy A                     127.0.0.1:8328  (binary built from this checkout, EMPTY auth dir)
#   proxy copy B                     127.0.0.1:8329  (same binary, started for the switch test)
#   nginx front                      127.0.0.1:8320  (nginx.conf rendered by render.sh)
# Every config holds only dummy keys generated here. The live proxy, its config and its ports
# (8317-8319) are never used.
#
# Checks, each comparing the front (8320) with the proxy directly (8328) where both apply:
#   header forwarding (nginx pointed at the fake provider's /echo), /v1/models, chat completions and
#   /v1/messages (non-streaming and streaming), a WebSocket on /v1/responses, a ~100 MB body,
#   /management.html, the /v8/management API, a slow stream arriving incrementally, a failed
#   `nginx -t` rolling the include files back, and a colour switch while a stream is in flight.
#
# Usage: rehearse.sh
# Env: CPA_BIN       use this proxy binary instead of building one (default: build via slot runner)
#      SLOW_SECONDS  length of the slow stream (default 60)
#      PANEL_HTML    management.html copied into the copies' static dirs
#                    (default ~/.config/cliproxyapi/static/management.html, read only)
# Prints a PASS/FAIL line per check and exits 1 if any check failed. Results stay in <run>/results.
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(git -C "$HERE" rev-parse --show-toplevel)
DRY_ROOT=$HOME/.local/share/cliproxyapi/dry
SLOT=$HOME/.local/share/cliproxyapi/scripts/slot-run.sh
BUILD=$HOME/.local/share/cliproxyapi/build.sh
NGINX=/opt/homebrew/bin/nginx
PANEL_HTML=${PANEL_HTML:-$HOME/.config/cliproxyapi/static/management.html}
SLOW=${SLOW_SECONDS:-60}
SWITCH_SLOW=30
FRONT_PORT=8320 A_PORT=8328 B_PORT=8329 FAKE_PORT=8330 BROKEN_PORT=8321
FRONT=http://127.0.0.1:$FRONT_PORT
DIRECT=http://127.0.0.1:$A_PORT
PY=(python3 -I)
CLIENT=("${PY[@]}" "$HERE/rehearsal/client.py")

for p in $FRONT_PORT $A_PORT $B_PORT $FAKE_PORT $BROKEN_PORT; do
  case $p in 8317 | 8318 | 8319) echo "refusing live port $p" >&2; exit 1 ;; esac
  if lsof -nP -iTCP:"$p" -sTCP:LISTEN > /dev/null 2>&1; then echo "port $p is busy" >&2; exit 1; fi
done

mkdir -p "$DRY_ROOT"
RUN=$(mktemp -d "$DRY_ROOT/front-rehearsal-$(date +%Y%m%d-%H%M%S).XXXX")
chmod 700 "$RUN"
OUT=$RUN/results
mkdir -p "$OUT"
SUMMARY=$OUT/summary.txt
PIDS=()
FAILED=0

say() { echo "$(date +%H:%M:%S) $*" | tee -a "$SUMMARY"; }
pass() { say "PASS $*"; }
fail() { say "FAIL $*"; FAILED=1; }
check() { # <name> <command...>: PASS/FAIL on the command's exit status, output appended to the summary
  local name=$1 out
  shift
  if out=$("$@" 2>&1); then pass "$name: $out"; else fail "$name: $out"; fi
}

cleanup() {
  local pid i alive
  for pid in "${PIDS[@]}"; do kill -TERM "$pid" 2>/dev/null || true; done
  for i in $(seq 1 50); do
    alive=0
    for pid in "${PIDS[@]}"; do kill -0 "$pid" 2>/dev/null && alive=1; done
    [ "$alive" = 0 ] && break
    sleep 0.2
  done
  for pid in "${PIDS[@]}"; do kill -KILL "$pid" 2>/dev/null || true; done
  rm -f "$RUN/big.json" "$OUT"/big-*.body
  say "stopped pids: ${PIDS[*]:-none}; run dir $RUN"
}
trap cleanup EXIT

wait_for() { # <seconds> <command...>: retry the command every 0.25s
  local deadline=$(($(date +%s) + $1))
  shift
  until "$@" > /dev/null 2>&1; do
    [ "$(date +%s)" -lt "$deadline" ] || return 1
    sleep 0.25
  done
}

say "run dir $RUN"

# --- binary -----------------------------------------------------------------------------------
if [ -n "${CPA_BIN:-}" ]; then
  BIN=$CPA_BIN
else
  say "building proxy from $REPO (slot runner)"
  "$SLOT" "$BUILD" "$REPO" "$RUN/bin" > "$OUT/build.log" 2>&1 || { fail "build: see $OUT/build.log"; exit 1; }
  BIN=$(tail -n 1 "$OUT/build.log")
fi
[ -x "$BIN" ] || { fail "binary not executable: $BIN"; exit 1; }
say "binary $BIN"

# --- dummy keys and the fake provider ----------------------------------------------------------
API_KEY="dry-api-$(openssl rand -hex 12)"
MGMT_KEY="dry-mgmt-$(openssl rand -hex 12)"
printf 'API_KEY=%s\nMGMT_KEY=%s\n' "$API_KEY" "$MGMT_KEY" > "$RUN/dummy-keys.env"

"${PY[@]}" "$HERE/rehearsal/fake_provider.py" "$FAKE_PORT" "$OUT/fake-requests.jsonl" > "$OUT/fake.log" 2>&1 &
PIDS+=($!)
wait_for 10 curl -sf "http://127.0.0.1:$FAKE_PORT/v1/models" || { fail "fake provider did not start"; exit 1; }
say "fake provider pid ${PIDS[0]} on $FAKE_PORT"

# --- proxy copies ------------------------------------------------------------------------------
start_copy() { # <name> <port> <marker-alias>
  local dir=$RUN/$1
  # An existing ./logs keeps the proxy's log files out of the (empty) auth dir.
  mkdir -p "$dir/auths" "$dir/static" "$dir/logs"
  [ -f "$PANEL_HTML" ] && cp "$PANEL_HTML" "$dir/static/management.html"
  cat > "$dir/config.yaml" << EOF
config-version: 8
server:
  host: "127.0.0.1"
  port: $2
  shutdown-timeout: 30
  kv-store:
    path: "$dir/kv.db"
management:
  allow-remote: false
  secret-key: "$MGMT_KEY"
  disable-auto-update-panel: true
access:
  api-keys:
    - "$API_KEY"
oauth:
  auth-dir: "$dir/auths"
observability:
  logs:
    logging-to-file: true
api-keys:
  openai-compatibility:
    - name: "fake"
      base-url: "http://127.0.0.1:$FAKE_PORT/v1"
      keys:
        - api-key: "dry-upstream-key"
      models:
        - name: "fake-model"
          alias: "fake-model"
        - name: "fake-model"
          alias: "$3"
EOF
  (cd "$dir" && exec "$BIN" --config "$dir/config.yaml" --local-model > "$dir/stdout.log" 2>&1) &
  PIDS+=($!)
  if wait_for 60 sh -c "curl -sf -H 'Authorization: Bearer $API_KEY' http://127.0.0.1:$2/v1/models | grep -q '\"$3\"'"; then
    say "copy $1 pid ${PIDS[${#PIDS[@]} - 1]} serving on $2 (marker $3)"
  else
    fail "copy $1 did not become ready on $2; see $dir/stdout.log"
    exit 1
  fi
}

start_copy a "$A_PORT" copy-a-marker

# --- nginx front -------------------------------------------------------------------------------
FRONT_CONF=$RUN/front/conf
FRONT_PFX=$RUN/front/prefix
"$HERE/render.sh" "$FRONT_CONF" "$FRONT_PFX" "127.0.0.1:$FRONT_PORT" > /dev/null
export FRONT_CONF_DIR=$FRONT_CONF FRONT_PREFIX=$FRONT_PFX FRONT_LISTEN=127.0.0.1:$FRONT_PORT
# Point the first generation at the fake provider to see exactly which headers nginx forwards.
"$HERE/switch-upstream.sh" "$FAKE_PORT" 2>> "$OUT/switch.log"
"$NGINX" -c "$FRONT_CONF/nginx.conf" -p "$FRONT_PFX" -e "$FRONT_PFX/logs/error.log" -g 'daemon off;' > "$OUT/nginx.stdout.log" 2>&1 &
PIDS+=($!)
NGINX_PID=$!
workers() { pgrep -P "$NGINX_PID" | paste -sd, -; }
wait_for 10 sh -c "[ \"\$(curl -s $FRONT/__front/upstream)\" = $FAKE_PORT ]" || { fail "nginx did not start"; exit 1; }
say "nginx master pid $NGINX_PID on $FRONT_PORT -> $FAKE_PORT"

# 1. Header forwarding, seen by the upstream itself.
"${CLIENT[@]}" fetch GET "$FRONT/echo/path//with%20escapes?q=1&b=%2F" \
  -H 'Host: front-check.example:4321' -H 'Upgrade: websocket' -H 'Connection: Upgrade' \
  -H 'X_Under_Score: kept' -H 'X.Dotted.Name: kept' -H 'User-Agent: claude-cli/test' \
  --out "$OUT/echo-upgrade.json" > /dev/null
"${CLIENT[@]}" fetch POST "$FRONT/echo/plain" -H 'Content-Type: application/json' \
  --body "$HERE/rehearsal/client.py" --out "$OUT/echo-plain.json" > /dev/null
check "headers: Host, underscore, invalid name, upgrade pair and raw URI reach the upstream; no X-Forwarded-*/X-Real-IP" \
  jq -e -r '
    (.headers | map({key: (.[0] | ascii_downcase), value: .[1]}) | from_entries) as $h
    | if $h.host == "front-check.example:4321" and $h.x_under_score == "kept" and $h["x.dotted.name"] == "kept"
         and $h.upgrade == "websocket" and $h.connection == "upgrade"
         and .path == "/echo/path//with%20escapes?q=1&b=%2F"
         and ([$h | keys[] | select(startswith("x-forwarded") or . == "x-real-ip" or . == "forwarded")] | length) == 0
      then "forwarded: \(.headers | map(.[0]) | join(","))" else error("unexpected: \(.)") end' \
  "$OUT/echo-upgrade.json.body"
check "headers: a plain request carries no Upgrade and no Connection header (upstream keepalive), body streamed" \
  jq -e -r --arg size "$(wc -c < "$HERE/rehearsal/client.py" | tr -d ' ')" '
    (.headers | map(.[0] | ascii_downcase)) as $n
    | if ($n | index("upgrade")) == null and ($n | index("connection")) == null and (.body_bytes | tostring) == $size
      then "forwarded: \(.headers | map(.[0]) | join(",")); \(.body_bytes) body bytes" else error("unexpected: \(.)") end' \
  "$OUT/echo-plain.json.body"

# 2. A failing `nginx -t` restores the include files (separate conf and prefix; never started).
BROKEN_CONF=$RUN/front-broken/conf
BROKEN_PFX=$RUN/front-broken/prefix
"$HERE/render.sh" "$BROKEN_CONF" "$BROKEN_PFX" "127.0.0.1:$BROKEN_PORT" > /dev/null
FRONT_CONF_DIR=$BROKEN_CONF FRONT_PREFIX=$BROKEN_PFX FRONT_LISTEN=127.0.0.1:$BROKEN_PORT \
  "$HERE/switch-upstream.sh" "$A_PORT" 2>> "$OUT/switch.log"
before=$(cat "$BROKEN_CONF/active-upstream.conf" "$BROKEN_CONF/active-port.conf" | shasum -a 256)
echo "bogus_directive_for_rehearsal on;" >> "$BROKEN_CONF/nginx.conf"
if FRONT_CONF_DIR=$BROKEN_CONF FRONT_PREFIX=$BROKEN_PFX FRONT_LISTEN=127.0.0.1:$BROKEN_PORT \
  "$HERE/switch-upstream.sh" "$B_PORT" 2>> "$OUT/switch.log"; then
  fail "rollback: switch succeeded despite a broken nginx.conf"
else
  after=$(cat "$BROKEN_CONF/active-upstream.conf" "$BROKEN_CONF/active-port.conf" | shasum -a 256)
  if [ "$before" = "$after" ]; then
    pass "rollback: nginx -t failed, include files restored ($(tr -d '\n' < "$BROKEN_CONF/active-upstream.conf"))"
  else
    fail "rollback: include files changed after a failed nginx -t"
  fi
fi

# 3. Switch the live front to copy A.
check "switch to copy A ($A_PORT)" "$HERE/switch-upstream.sh" "$A_PORT"
check "probe reports $A_PORT on 20 fresh connections right after the switch" sh -c \
  "for i in \$(seq 1 20); do [ \"\$(curl -s $FRONT/__front/upstream)\" = $A_PORT ] || exit 1; done; echo 20/20"

# --- front versus direct -----------------------------------------------------------------------
AUTH=(-H "Authorization: Bearer $API_KEY")
CLAUDE=(-H "x-api-key: $API_KEY" -H 'anthropic-version: 2023-06-01')
MGMT=(-H "Authorization: Bearer $MGMT_KEY")
cat > "$RUN/chat.json" << 'EOF'
{"model":"fake-model","messages":[{"role":"user","content":"hello"}]}
EOF
cat > "$RUN/chat-stream.json" << 'EOF'
{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"hello stream"}]}
EOF
cat > "$RUN/messages.json" << 'EOF'
{"model":"fake-model","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}
EOF
cat > "$RUN/messages-stream.json" << 'EOF'
{"model":"fake-model","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hello stream"}]}
EOF
cat > "$RUN/slow.json" << EOF
{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"slow:$SLOW"}]}
EOF
cat > "$RUN/switch-slow.json" << EOF
{"model":"fake-model","stream":true,"messages":[{"role":"user","content":"slow:$SWITCH_SLOW"}]}
EOF

pair() { # <name> <client subcommand and args; @BASE@ becomes the base URL, @HOSTPORT@ host:port>
  local name=$1 base args a
  shift
  for base in direct front; do
    args=()
    for a in "$@"; do
      if [ "$base" = direct ]; then a=${a//@BASE@/$DIRECT}; a=${a//@HOSTPORT@/127.0.0.1:$A_PORT}; else a=${a//@BASE@/$FRONT}; a=${a//@HOSTPORT@/127.0.0.1:$FRONT_PORT}; fi
      args+=("$a")
    done
    "${CLIENT[@]}" "${args[@]}" --out "$OUT/$name-$base.json" >> "$OUT/requests.log" 2>&1 || {
      fail "$name ($base): client error, see $OUT/requests.log"
      return 0
    }
  done
  check "$name: $(jq -r '"\(.status), \(.body_bytes // (.messages | length)) \(if .kind == "ws" then "messages" else "bytes" end), front \(.seconds_total // "-")s"' "$OUT/$name-front.json")" \
    "${CLIENT[@]}" compare "$OUT/$name-direct.json" "$OUT/$name-front.json"
}

pair models fetch GET @BASE@/v1/models "${AUTH[@]}"
pair models-unauthenticated fetch GET @BASE@/v1/models
pair chat fetch POST @BASE@/v1/chat/completions "${AUTH[@]}" --body "$RUN/chat.json"
pair chat-stream stream @BASE@/v1/chat/completions "${AUTH[@]}" --body "$RUN/chat-stream.json"
pair messages fetch POST @BASE@/v1/messages "${CLAUDE[@]}" --body "$RUN/messages.json"
pair messages-stream stream @BASE@/v1/messages "${CLAUDE[@]}" --body "$RUN/messages-stream.json"
pair panel fetch GET @BASE@/management.html
pair mgmt-config fetch GET @BASE@/v8/management/config "${MGMT[@]}"
pair mgmt-server-id fetch GET @BASE@/v8/management/server/server-id "${MGMT[@]}"
pair mgmt-unauthenticated fetch GET @BASE@/v8/management/config
WS_CREATE='{"type":"response.create","model":"fake-model","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello websocket"}]}]}'
pair websocket ws "ws://@HOSTPORT@/v1/responses" "${AUTH[@]}" --send "$WS_CREATE" --until response.completed
check "websocket: 101 with a valid accept key through the front, events received" \
  jq -e -r 'if .status == 101 and .accept_valid and (.types | index("response.completed")) != null
            then "\(.status_line); \(.types | length) events: \(.types | unique | join(","))" else error("unexpected: \(.status_line) \(.types) \(.close // "") \(.read_error // "")") end' \
  "$OUT/websocket-front.json"
check "management API through the front answers 200 (localhost check sees 127.0.0.1)" \
  jq -e -r 'if .status == 200 then "status \(.status)" else error("status \(.status)") end' "$OUT/mgmt-config-front.json"

# ~100 MB request body.
"${PY[@]}" -c '
import json, sys
n = 100 * 1000 * 1000
with open(sys.argv[1], "w") as fh:
    fh.write("{\"model\":\"fake-model\",\"messages\":[{\"role\":\"user\",\"content\":\"")
    fh.write("x" * n)
    fh.write("\"}]}")
' "$RUN/big.json"
say "large body: $(wc -c < "$RUN/big.json" | tr -d ' ') bytes"
pair big fetch POST @BASE@/v1/chat/completions "${AUTH[@]}" --body "$RUN/big.json"
check "large body reached the upstream whole through the front" \
  jq -e -r '.choices[0].message.content | if test("longest_message_chars=100000000 ") then . else error(.) end' "$OUT/big-front.json.body"

# --- slow stream, direct and front side by side ------------------------------------------------
say "slow stream: ${SLOW}s, direct and front in parallel"
"${CLIENT[@]}" stream "$DIRECT/v1/chat/completions" "${AUTH[@]}" --body "$RUN/slow.json" --out "$OUT/slow-direct.json" >> "$OUT/requests.log" 2>&1 &
slow_direct=$!
"${CLIENT[@]}" stream "$FRONT/v1/chat/completions" "${AUTH[@]}" --body "$RUN/slow.json" --out "$OUT/slow-front.json" >> "$OUT/requests.log" 2>&1 &
slow_front=$!
wait "$slow_direct" "$slow_front" || true
check "slow stream through the front matches direct" "${CLIENT[@]}" compare "$OUT/slow-direct.json" "$OUT/slow-front.json"
check "slow stream arrives incrementally through the front (not buffered)" \
  jq -e -r --argjson n "$SLOW" '
    if .status == 200 and .first_event_s < 2 and .max_gap_s < 2 and .seconds_total >= ($n - 1)
       and (.event_arrivals[($n / 2 | floor)] < (.seconds_total - 10))
    then "\(.events) events; first \(.first_event_s)s, mid event at \(.event_arrivals[($n / 2 | floor)])s, max gap \(.max_gap_s)s, total \(.seconds_total)s"
    else error("buffered or broken: \(del(.headers))") end' "$OUT/slow-front.json"

# --- colour switch with a stream in flight -----------------------------------------------------
start_copy b "$B_PORT" copy-b-marker
"${CLIENT[@]}" stream "$FRONT/v1/chat/completions" "${AUTH[@]}" --body "$RUN/switch-slow.json" \
  --progress "$OUT/switch-stream.progress" --out "$OUT/switch-stream.json" >> "$OUT/requests.log" 2>&1 &
switch_stream=$!
wait_for 15 sh -c "[ \$(wc -l < '$OUT/switch-stream.progress' 2>/dev/null || echo 0) -ge 4 ]" || fail "switch: stream did not start"
upstream_conns() { # <lsof output>: "pid->port" for each nginx connection to a proxy copy
  awk '$1 == "nginx" && match($9, /->127\.0\.0\.1:83(28|29)$/) { print $2 "->" substr($9, RSTART + 12) }' "$1" | sort -u | paste -sd' ' -
}
lsof -nP -a -p "$(workers)" -iTCP -sTCP:ESTABLISHED > "$OUT/switch-conns-before.txt" 2>&1 || true
say "switch: stream in flight ($(wc -l < "$OUT/switch-stream.progress" | tr -d ' ') events); nginx worker conns to copies (pid->port): $(upstream_conns "$OUT/switch-conns-before.txt")"
check "switch to copy B ($B_PORT) with the stream in flight" "$HERE/switch-upstream.sh" "$B_PORT"
check "switch: probe reports $B_PORT" sh -c "[ \"\$(curl -s $FRONT/__front/upstream)\" = $B_PORT ] && echo $B_PORT"
"${CLIENT[@]}" fetch GET "$FRONT/v1/models" "${AUTH[@]}" --out "$OUT/switch-models.json" >> "$OUT/requests.log" 2>&1 || true
check "switch: new requests reach copy B (models list carries copy-b-marker, not copy-a-marker)" \
  jq -e -r '[.data[].id] | if index("copy-b-marker") != null and index("copy-a-marker") == null then join(",") else error(join(",")) end' \
  "$OUT/switch-models.json.body"
"${CLIENT[@]}" fetch POST "$FRONT/v1/chat/completions" "${AUTH[@]}" --body "$RUN/chat.json" --out "$OUT/switch-chat.json" >> "$OUT/requests.log" 2>&1 || true
check "switch: a chat request after the switch succeeds" jq -e -r 'if .status == 200 then "status 200" else error("status \(.status)") end' "$OUT/switch-chat.json"
"${CLIENT[@]}" fetch GET "$DIRECT/v8/management/observability/requests/in-flight" "${MGMT[@]}" --out "$OUT/switch-inflight-a.json" >> "$OUT/requests.log" 2>&1 || true
"${CLIENT[@]}" fetch GET "http://127.0.0.1:$B_PORT/v8/management/observability/requests/in-flight" "${MGMT[@]}" --out "$OUT/switch-inflight-b.json" >> "$OUT/requests.log" 2>&1 || true
ps -o pid,ppid,command -p "$(workers)" > "$OUT/switch-workers-during.txt" 2>&1 || true
lsof -nP -a -p "$(workers)" -iTCP -sTCP:ESTABLISHED > "$OUT/switch-conns-during.txt" 2>&1 || true
old_worker=$(awk '/shutting down/ { print $1 }' "$OUT/switch-workers-during.txt" | paste -sd' ' -)
new_worker=$(awk '/worker process *$/ { print $1 }' "$OUT/switch-workers-during.txt" | paste -sd' ' -)
say "switch: old worker (shutting down) $old_worker, new worker $new_worker; conns to copies (pid->port): $(upstream_conns "$OUT/switch-conns-during.txt")"
check "switch: the shutting-down worker still holds the stream's connection to copy A" sh -c \
  "[ -n '$old_worker' ] && grep -E '^nginx +$old_worker .*->127\\.0\\.0\\.1:$A_PORT ' '$OUT/switch-conns-during.txt' > /dev/null && echo 'worker $old_worker -> $A_PORT'"
check "switch: copy A reports the stream in flight, copy B none" \
  jq -e -r -n --slurpfile a "$OUT/switch-inflight-a.json.body" --slurpfile b "$OUT/switch-inflight-b.json.body" '
    if $a[0].in_flight == 1 and $b[0].in_flight == 0 then "A in_flight=1 (\($a[0].by_provider | tostring)), B in_flight=0"
    else error("A \($a[0]) B \($b[0])") end'
wait "$switch_stream" || true
check "switch: the in-flight stream completed on copy A without a cut" \
  jq -e -r --argjson n "$SWITCH_SLOW" '
    if .status == 200 and .events >= ($n + 3) and .max_gap_s < 2
    then "\(.events) events, max gap \(.max_gap_s)s, total \(.seconds_total)s" else error("broken: \(del(.headers))") end' \
  "$OUT/switch-stream.json"
check "switch: the stream ended with [DONE]" sh -c "tail -c 200 '$OUT/switch-stream.json.body' | grep -q 'data: \[DONE\]' && echo yes"
check "switch: copy A logged the ${SWITCH_SLOW}s stream, copy B logged the post-switch requests" sh -c "
  a=\$(grep -h 'POST.*chat/completions' '$RUN'/a/logs/*.log | grep -E '\| +(2[5-9]|3[0-9])\.[0-9]+s' | tail -n 1)
  b=\$(grep -h 'POST.*chat/completions' '$RUN'/b/logs/*.log | tail -n 1)
  bm=\$(grep -h 'GET.*v1/models' '$RUN'/b/logs/*.log | tail -n 1)
  [ -n \"\$a\" ] && [ -n \"\$b\" ] && [ -n \"\$bm\" ] && printf 'A: %s | B: %s | B: %s' \"\$a\" \"\$b\" \"\$bm\""
wait_for 10 sh -c "! ps -o command= -p \"\$(pgrep -P $NGINX_PID | paste -sd, -)\" | grep -q 'shutting down'" \
  && pass "switch: old nginx worker exited once its stream finished" \
  || fail "switch: old nginx worker still running after the stream finished"
"${CLIENT[@]}" fetch GET "$FRONT/v1/models" "${AUTH[@]}" --out "$OUT/after-models.json" >> "$OUT/requests.log" 2>&1 || true
check "after switch: front serves copy B" jq -e -r '[.data[].id] | if index("copy-b-marker") != null then join(",") else error(join(",")) end' "$OUT/after-models.json.body"
check "nginx error log has no errors" sh -c "! grep -E '\[(error|crit|alert|emerg)\]' '$FRONT_PFX/logs/error.log' && echo clean"

say "fake provider saw $(wc -l < "$OUT/fake-requests.jsonl" | tr -d ' ') requests"
if [ "$FAILED" = 0 ]; then say "REHEARSAL PASSED"; else say "REHEARSAL FAILED"; fi
exit "$FAILED"
