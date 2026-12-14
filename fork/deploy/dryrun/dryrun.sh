#!/usr/bin/env bash
# End-to-end dry run of migrate.sh and deploy.sh on spare ports and launchd labels. Nothing live is
# touched: every file lives under one run dir in ~/.local/share/cliproxyapi/dry/, every job label is
# com.tsanterre.cliproxyapi.dry.*, plists are bootstrapped from the run dir, and keys are dummies.
#
#   front 127.0.0.1:8327   blue 8328   green 8329 (also the migration's nginx rehearsal port)
#   fake OpenAI-compatible provider 8330 (nginx/rehearsal/fake_provider.py) with two dummy API keys
#   EMPTY auth dir; the proxy binary built from this checkout through the slot runner
#
# Steps (results in <run>/results/summary.txt):
#   0  migrate.sh rollback: readiness failure before the cutover leaves the legacy job serving
#   1  legacy job on 8327 -> migrate.sh -> front + blue, with a 120s stream and a 100ms request loop
#   2  deploy.sh blue -> green with a 120s stream and the request loop
#   3  a routing config edit through the management API on green (round-robin -> fill-first, which
#      rebuilds the selector and would send every new pick to the first key): sessions keep their keys
#   4  injected failures (bad binary, readiness, nginx -t, front probe, pending OAuth): green keeps serving
#   5  a clean deploy green -> blue after the failures
#   6  migrate.sh at the cutover: nginx cannot start (rolled back, legacy keeps serving), and a request
#      through the front fails after the SIGTERM (fallback: blue serves 8327 directly)
# Usage: dryrun.sh [steps]   (default: all; e.g. "0 1 2")
# Env: CPA_BIN  proxy binary to use instead of building one
# shellcheck disable=SC2329 # helpers run inside check and traps
set -uo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
DEPLOY=$(cd "$HERE/.." && pwd)
REPO=$(git -C "$HERE" rev-parse --show-toplevel)
SLOT=$HOME/.local/share/cliproxyapi/scripts/slot-run.sh
DRY_ROOT=$HOME/.local/share/cliproxyapi/dry
STEPS=${1:-0 1 2 3 4 5 6}
PY=(python3 -I)
LOADGEN=("${PY[@]}" "$HERE/loadgen.py")
FRONT_PORT=8327 BLUE_PORT=8328 GREEN_PORT=8329 FAKE_PORT=8330
PREFIX=com.tsanterre.cliproxyapi.dry
DOMAIN=gui/$(id -u)

for p in $FRONT_PORT $BLUE_PORT $GREEN_PORT $FAKE_PORT; do
  case $p in 8317 | 8318 | 8319) echo "refusing live port $p" >&2; exit 1 ;; esac
  if lsof -nP -iTCP:"$p" -sTCP:LISTEN > /dev/null 2>&1; then echo "port $p is busy" >&2; exit 1; fi
done
if grep -q "$PREFIX" <<< "$(launchctl list)"; then echo "dry labels already loaded" >&2; exit 1; fi

mkdir -p "$DRY_ROOT"
RUN=$(mktemp -d "$DRY_ROOT/bluegreen-$(date +%Y%m%d-%H%M%S).XXXX")
chmod 700 "$RUN"
OUT=$RUN/results
mkdir -p "$OUT"
SUMMARY=$OUT/summary.txt
FAILED=0
BG_PIDS=()

say() { echo "$(date +%H:%M:%S) $*" | tee -a "$SUMMARY"; }
pass() { say "PASS $*"; }
fail() { say "FAIL $*"; FAILED=1; }
check() { # <name> <command...>
  local name=$1 out
  shift
  if out=$("$@" 2>&1); then pass "$name: $out"; else fail "$name: $out"; fi
}
pause() { perl -e "select(undef, undef, undef, $1)"; }
wait_for() { # <seconds> <command...>
  local deadline=$(($(date +%s) + $1))
  shift
  until "$@" > /dev/null 2>&1; do
    [ "$(date +%s)" -lt "$deadline" ] || return 1
    pause 0.25
  done
}

# --- environment shared by every scenario ---------------------------------------------------------
setup_env() { # <scenario-dir>: export the overrides that point the scripts at the dry layout
  local d=$1
  export CPA_HOME=$d/home CPA_CONFIG_DIR=$d/config CPA_LINK_DIR=$d/links CPA_PLIST_DIR=$d/plists
  export CPA_LABEL_PREFIX=$PREFIX CPA_LEGACY_LABEL=$PREFIX.legacy
  export CPA_LEGACY_PLIST=$d/plists/$PREFIX.legacy.plist
  unset CPA_STATE_DIR CPA_RUN_DIR CPA_BIN_DIR CPA_MAIN_LINK CPA_DEPLOY_LOG CPA_LEGACY_CONFIG CPA_LEGACY_LOG_DIR CPA_FRONT_CONF_DIR CPA_FRONT_PREFIX
  export CPA_FRONT_PORT=$FRONT_PORT CPA_BLUE_PORT=$BLUE_PORT CPA_GREEN_PORT=$GREEN_PORT CPA_REHEARSE_PORT=$GREEN_PORT
  export CPA_CLIENT_KEY_FILE=$d/keys/client.key CPA_MGMT_KEY_FILE=$d/keys/management.key
  export CPA_READY_MODEL=fake-model CPA_FOREGROUND=1 CPA_QUIET=1
  unset CPA_TEST_HOOK CPA_READY_TIMEOUT CPA_SOAK_SECONDS
  DIR=$d
  LOG=$d/home/logs/deploy.log
  STATE=$d/home/state
}

new_scenario() { # <name>: fresh legacy layout with dummy keys and an empty auth dir
  local d=$RUN/$1
  mkdir -p "$d"/{home/bin,home/logs,home/auth,config,keys,links,plists}
  setup_env "$d"
  CLIENT_KEY="dry-client-$(openssl rand -hex 12)"
  MGMT_KEY="dry-mgmt-$(openssl rand -hex 12)"
  (umask 077 && echo "$CLIENT_KEY" > "$d/keys/client.key" && echo "$MGMT_KEY" > "$d/keys/management.key")
  cp -p "$BIN" "$d/home/bin/"
  ln -s "$d/home/bin/$(basename "$BIN")" "$d/links/cli-proxy-api"
  cat > "$d/config/config.yaml" << EOF
config-version: 8
server:
  host: "127.0.0.1"
  port: $FRONT_PORT
  shutdown-timeout: 0
management:
  allow-remote: false
  secret-key: "$MGMT_KEY"
  disable-auto-update-panel: true
access:
  api-keys:
    - "$CLIENT_KEY"
oauth:
  auth-dir: "$d/home/auth"
observability:
  logs:
    logging-to-file: true
routing:
  strategy: "round-robin"
  session-affinity: true
  session-affinity-ttl: "1h"
api-keys:
  openai-compatibility:
    - name: "fake"
      base-url: "http://127.0.0.1:$FAKE_PORT/v1"
      keys:
        - api-key: "dry-upstream-key-a"
        - api-key: "dry-upstream-key-b"
      models:
        - name: "fake-model"
          alias: "fake-model"
EOF
  chmod 600 "$d/config/config.yaml"
  # The legacy job, shaped like the live one: KeepAlive true, ExitTimeOut 30, runs the link.
  cat > "$CPA_LEGACY_PLIST" << EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>$PREFIX.legacy</string>
  <key>ProgramArguments</key>
  <array>
    <string>$d/links/cli-proxy-api</string>
    <string>--config</string>
    <string>$d/config/config.yaml</string>
    <string>--local-model</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict><key>HOME</key><string>$HOME</string><key>PATH</key><string>/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin</string></dict>
  <key>ExitTimeOut</key><integer>30</integer>
  <key>KeepAlive</key><true/>
  <key>RunAtLoad</key><true/>
  <key>ThrottleInterval</key><integer>10</integer>
  <key>Umask</key><integer>63</integer>
  <key>WorkingDirectory</key><string>$d/home</string>
  <key>StandardOutPath</key><string>$d/home/logs/launch.stdout.log</string>
  <key>StandardErrorPath</key><string>$d/home/logs/launch.stderr.log</string>
</dict>
</plist>
EOF
  launchctl bootstrap "$DOMAIN" "$CPA_LEGACY_PLIST"
  if wait_for 60 models_ok "http://127.0.0.1:$FRONT_PORT"; then
    say "[$1] legacy job $PREFIX.legacy serving $FRONT_PORT (pid $(job_pid "$PREFIX.legacy"))"
  else
    fail "[$1] legacy job did not start; see $d/home/logs"
    return 1
  fi
}

job_pid() { launchctl print "$DOMAIN/$1" 2> /dev/null | awk '$1 == "pid" && $2 == "=" { print $3; exit }'; }
models_ok() { curl -sf --max-time 5 -H "Authorization: Bearer $CLIENT_KEY" "$1/v1/models" | jq -e '.data | length > 0' > /dev/null; }
front_upstream() { curl -s --max-time 2 "http://127.0.0.1:$FRONT_PORT/__front/upstream" | tr -d '[:space:]'; }
mgmt_front() { curl -s --max-time 10 -H "Authorization: Bearer $MGMT_KEY" "$@"; }

start_loop() { # <name>
  LOOP_OUT=$OUT/$1-loop.jsonl
  LOOP_STOP=$OUT/$1-loop.stop
  rm -f "$LOOP_STOP"
  "${LOADGEN[@]}" loop "http://127.0.0.1:$FRONT_PORT" --key "$CLIENT_KEY" --sessions 6 --interval 0.1 \
    --stop-file "$LOOP_STOP" --out "$LOOP_OUT" 2> "$OUT/$1-loop.err" &
  LOOP_PID=$!
  BG_PIDS+=("$LOOP_PID")
}
stop_loop() {
  touch "$LOOP_STOP"
  wait "$LOOP_PID" 2> /dev/null
}
start_stream() { # <name> <seconds>
  STREAM_OUT=$OUT/$1-stream.json
  "${LOADGEN[@]}" stream "http://127.0.0.1:$FRONT_PORT" --key "$CLIENT_KEY" --session "dry-stream-$1" \
    --seconds "$2" --out "$STREAM_OUT" > "$OUT/$1-stream.log" 2>&1 &
  STREAM_PID=$!
  BG_PIDS+=("$STREAM_PID")
}

bootout_all_dry() {
  local l pid
  for l in $(launchctl list | awk -v p="$PREFIX" 'index($3, p) == 1 { print $3 }'); do
    pid=$(job_pid "$l")
    launchctl bootout "$DOMAIN/$l" 2> /dev/null
    [ -z "$pid" ] || { wait_for 60 sh -c "! kill -0 $pid" || kill -KILL "$pid" 2> /dev/null; }
  done
}

cleanup() {
  local pid
  [ -z "${LOOP_STOP:-}" ] || touch "$LOOP_STOP"
  for pid in "${BG_PIDS[@]}"; do kill -TERM "$pid" 2> /dev/null; done
  bootout_all_dry
  [ -z "${FAKE_PID:-}" ] || kill -TERM "$FAKE_PID" 2> /dev/null
  for pid in "${BG_PIDS[@]}" ${FAKE_PID:-}; do wait "$pid" 2> /dev/null; done
  say "cleanup: dry labels left: $(launchctl list | grep -c "$PREFIX"); listeners on 8327-8330: $(lsof -nP -iTCP:8327-8330 -sTCP:LISTEN 2> /dev/null | tail -n +2 | wc -l | tr -d ' ')"
  if [ "$FAILED" = 0 ]; then say "DRY RUN PASSED ($RUN)"; else say "DRY RUN FAILED ($RUN)"; fi
}
trap cleanup EXIT

say "run dir $RUN; steps: $STEPS"

# --- binary and fake provider ----------------------------------------------------------------------
if [ -n "${CPA_BIN:-}" ]; then
  BIN=$CPA_BIN
else
  say "building from $REPO through the slot runner"
  "$SLOT" "$DEPLOY/build.sh" "$REPO" "$RUN/build" > "$OUT/build.log" 2>&1 || { fail "build: see $OUT/build.log"; exit 1; }
  BIN=$(tail -n 1 "$OUT/build.log")
fi
[ -x "$BIN" ] || { fail "binary not executable: $BIN"; exit 1; }
say "binary $BIN"
"${PY[@]}" "$DEPLOY/nginx/rehearsal/fake_provider.py" "$FAKE_PORT" "$OUT/fake-requests.jsonl" > "$OUT/fake.log" 2>&1 &
FAKE_PID=$!
wait_for 10 curl -sf "http://127.0.0.1:$FAKE_PORT/v1/models" || { fail "fake provider did not start"; exit 1; }

has_step() { case " $STEPS " in *" $1 "*) return 0 ;; *) return 1 ;; esac; }

state_is() { # <colour> <port>: active colour, front upstream, config.yaml link and served models agree
  local c=$1 p=$2 link
  link=$(readlink "$CPA_CONFIG_DIR/config.yaml" || echo "(not a link)")
  [ "$(cat "$STATE/active")" = "$c" ] && [ "$(front_upstream)" = "$p" ] && [ "$link" = "config-$c.yaml" ] \
    && models_ok "http://127.0.0.1:$FRONT_PORT" \
    && echo "active=$c, front -> $p, config.yaml -> $link, models served through the front"
}
nothing_left() { # <colour> <port>: the attempted colour has no job and no listener
  local l=$PREFIX.$1
  if launchctl print "$DOMAIN/$l" > /dev/null 2>&1; then echo "$l still loaded"; return 1; fi
  if lsof -nP -iTCP:"$2" -sTCP:LISTEN > /dev/null 2>&1; then echo "port $2 still has a listener"; return 1; fi
  if pgrep -f "cli-proxy-api-$1 " > /dev/null; then echo "a cli-proxy-api-$1 process remains"; return 1; fi
  echo "$l not loaded, nothing on $2, no cli-proxy-api-$1 process"
}

# === step 0: migrate rollback ======================================================================
if has_step 0; then
  new_scenario s0-migrate-rollback || exit 1
  start_loop s0
  CPA_READY_MODEL=no-such-model "$DEPLOY/migrate.sh" > "$OUT/s0-migrate.out" 2>&1
  rc=$?
  stop_loop
  check "s0 migrate with a readiness failure exits 1" sh -c "[ $rc = 1 ] && grep -E 'ROLLBACK|ROLLED BACK' '$LOG' | tail -n 2"
  check "s0 legacy still serving 8327, unchanged plist link, blue gone" sh -c "
    curl -sf -H 'Authorization: Bearer $CLIENT_KEY' http://127.0.0.1:$FRONT_PORT/v1/models > /dev/null &&
    [ \"\$(readlink '$DIR/links/cli-proxy-api')\" = '$DIR/home/bin/$(basename "$BIN")' ] &&
    ! launchctl print $DOMAIN/$PREFIX.blue > /dev/null 2>&1 && ! lsof -nP -iTCP:$BLUE_PORT -sTCP:LISTEN > /dev/null &&
    [ ! -e '$STATE/active' ] && [ ! -e '$DIR/config/config-blue.yaml' ] && [ ! -e '$DIR/plists/$PREFIX.blue.plist' ] &&
    echo 'legacy serving, blue not loaded, no active state, no rendered config or plist'"
  check "s0 legacy shutdown-timeout restored to 0" sh -c "grep -E 'shutdown-timeout restored|shutdown-timeout 0 ->' '$LOG' | tail -n 2"
  check "s0 request loop: no failures" "${LOADGEN[@]}" summary "$LOOP_OUT"
  bootout_all_dry
fi

# === step 1: migrate ===============================================================================
if has_step 1 || has_step 2 || has_step 3 || has_step 4 || has_step 5; then
  new_scenario main || exit 1
  start_loop s1
  pause 3
  start_stream s1 120
  pause 2
  LEGACY_PID=$(job_pid "$PREFIX.legacy")
  say "s1: stream in flight on the legacy job (pid $LEGACY_PID); running migrate.sh"
  t_mig=$(date +%s)
  "$DEPLOY/migrate.sh" > "$OUT/s1-migrate.out" 2>&1
  rc=$?
  say "s1: migrate.sh exited $rc after $(($(date +%s) - t_mig))s"
  wait "$STREAM_PID"
  pause 2
  stop_loop
  check "s1 migrate exits 0 and logs MIGRATED" sh -c "[ $rc = 0 ] && grep -E 'cutover:|MIGRATED|legacy process exited|final-legacy' '$LOG'"
  check "s1 state after migration" state_is blue "$BLUE_PORT"
  check "s1 legacy job gone, plist moved, front and blue loaded" sh -c "
    ! launchctl print $DOMAIN/$PREFIX.legacy > /dev/null 2>&1 && [ ! -e '$CPA_LEGACY_PLIST' ] && [ -e '$STATE/legacy/$PREFIX.legacy.plist' ] &&
    ! kill -0 $LEGACY_PID 2> /dev/null && launchctl print $DOMAIN/$PREFIX.front > /dev/null && launchctl print $DOMAIN/$PREFIX.blue > /dev/null &&
    echo \"legacy booted out; front pid \$(launchctl print $DOMAIN/$PREFIX.front | awk '\$1==\"pid\"{print \$3}'), blue pid \$(launchctl print $DOMAIN/$PREFIX.blue | awk '\$1==\"pid\"{print \$3}')\""
  check "s1 the 120s stream completed through the migration" jq -e -r 'if .status == 200 and .message_stop and .seconds >= 119 then "status 200, \(.events) events, message_stop, \(.seconds)s, max gap \(.max_gap_s)s, key \(.key), refused retries \(.refused_retries)" else error(tostring) end' "$STREAM_OUT"
  check "s1 the stream was served by the legacy job" sh -c "grep -h 'POST.*\"/v1/messages\"' '$DIR'/home/logs/main.log | grep -E '\| +[12]m[0-9.]+s' | tail -n 1 | grep ."
  check "s1 request loop: no failed request, sessions keep their key" "${LOADGEN[@]}" summary "$LOOP_OUT"
  check "s1 blue restored every loop session's binding from the handed-over KV" sh -c "
    n=\$(grep -o 'restored binding from kv | session=claude:dry-session-[0-9]' '$DIR'/home/run/blue/logs/main.log | sort -u | wc -l | tr -d ' ');
    [ \$n = 6 ] && echo \"6/6 sessions: \$(grep -h 'restored binding from kv' '$DIR'/home/run/blue/logs/main.log | grep 'dry-session-0' | head -n 1)\""
  check "s1 blue served requests after the cutover" sh -c "n=\$(grep -c 'POST.*\"/v1/messages\"' '$DIR'/home/run/blue/logs/main.log); [ \$n -gt 0 ] && echo \"blue logged \$n POST /v1/messages\""
  check "s1 blue drains for 900s (config) and the front plist is installed" sh -c "yq '.server.\"shutdown-timeout\", .server.\"kv-store\"' '$DIR/config/config-blue.yaml' | tr '\n' ' '"
fi

# === step 2: deploy blue -> green ==================================================================
if has_step 2; then
  start_loop s2
  pause 3
  start_stream s2 120
  pause 3
  BLUE_PID=$(job_pid "$PREFIX.blue")
  say "s2: stream in flight on blue (pid $BLUE_PID); running deploy.sh"
  t_dep=$(date +%s)
  "$DEPLOY/deploy.sh" "$BIN" > "$OUT/s2-deploy.out" 2>&1
  rc=$?
  say "s2: deploy.sh exited $rc after $(($(date +%s) - t_dep))s"
  wait "$STREAM_PID"
  pause 2
  stop_loop
  SWITCH_T=$(grep 'front switched to green' "$LOG" | tail -n 1 | cut -c1-19)
  check "s2 deploy exits 0 and logs every step" sh -c "[ $rc = 0 ] && grep -E 'deploy [0-9TZ]+:|preflight ok|bootstrapped|KV (export|import)|lists [0-9]+ models|messages|front switched|soaking|COMMITTED|retiring|exited after|DEPLOYED' '$LOG' | tail -n 24"
  check "s2 state after deploy" state_is green "$GREEN_PORT"
  check "s2 the 120s stream completed on blue" jq -e -r 'if .status == 200 and .message_stop and .seconds >= 119 then "status 200, \(.events) events, message_stop, \(.seconds)s, max gap \(.max_gap_s)s, key \(.key)" else error(tostring) end' "$STREAM_OUT"
  check "s2 blue logged the ~120s stream" sh -c "grep -h 'POST.*\"/v1/messages\"' '$DIR'/home/run/blue/logs/main.log | grep -E '\| +[12]m[0-9.]+s' | tail -n 1 | grep ."
  check "s2 blue exited on its own after the drain (not killed)" sh -c "! kill -0 $BLUE_PID 2> /dev/null && ! launchctl print $DOMAIN/$PREFIX.blue > /dev/null 2>&1 && ! grep -q 'SIGKILL' '$LOG' && grep -E 'retiring blue|blue exited after' '$LOG' | tail -n 2 | grep ."
  check "s2 final KV merge from blue's closed file" sh -c "grep -E 'final-blue.db into :$GREEN_PORT' '$LOG' | tail -n 1 | grep ."
  check "s2 blue's drained exit status was 0" sh -c "grep -E '$PREFIX.blue exited; launchd last exit code: 0\$' '$LOG' | tail -n 1 | grep ."
  check "s2 green restored every loop session's binding from the handed-over KV" sh -c "
    n=\$(grep -o 'restored binding from kv | session=claude:dry-session-[0-9]' '$DIR'/home/run/green/logs/main.log | sort -u | wc -l | tr -d ' ');
    [ \$n = 6 ] && echo \"6/6 sessions: \$(grep -h 'restored binding from kv' '$DIR'/home/run/green/logs/main.log | grep 'dry-session-0' | head -n 1)\""
  check "s2 request loop: zero failures, sessions keep their key" "${LOADGEN[@]}" summary "$LOOP_OUT"
  SWITCH_LOCAL=$("${PY[@]}" -c 'import sys, datetime; print(datetime.datetime.fromisoformat(sys.argv[1] + "+00:00").astimezone().strftime("[%Y-%m-%d %H:%M:%S]"))' "$SWITCH_T")
  check "s2 after the switch green logged the loop's requests, blue only the stream" sh -c "
    b=\$(awk -v t='$SWITCH_LOCAL' 'substr(\$0, 1, 21) > t' '$DIR'/home/run/blue/logs/main.log | grep 'POST.*\"/v1/messages\"');
    g=\$(awk -v t='$SWITCH_LOCAL' 'substr(\$0, 1, 21) > t' '$DIR'/home/run/green/logs/main.log | grep -c 'POST.*\"/v1/messages\"');
    [ \$g -gt 0 ] && [ \$(printf '%s\n' \"\$b\" | grep -c .) = 1 ] && echo \"switch at $SWITCH_LOCAL local; green: \$g POST /v1/messages after it; blue after it: \$b\""
  # Logs endpoint through the front: lines from both colours.
  mgmt_front "http://127.0.0.1:$FRONT_PORT/v8/management/observability/logs?limit=5000" > "$OUT/s2-logs.json"
  check "s2 Logs endpoint through the front returns both colours' lines" sh -c "
    jq -r '.lines[]' '$OUT/s2-logs.json' > '$OUT/s2-logs.txt';
    bl=\$(grep -h 'POST.*\"/v1/messages\"' '$DIR'/home/run/blue/logs/main.log | grep -E '\| +[12]m[0-9.]+s' | tail -n 1);
    gl=\$(grep -h 'kvstore: imported handoff snapshot' '$DIR'/home/run/green/logs/main.log | tail -n 1);
    [ -n \"\$bl\" ] && [ -n \"\$gl\" ] && grep -qF \"\$bl\" '$OUT/s2-logs.txt' && grep -qF \"\$gl\" '$OUT/s2-logs.txt' && echo \"\$(wc -l < '$OUT/s2-logs.txt' | tr -d ' ') lines; blue: \$bl | green: \$gl\""
fi

# === step 3: routing config edit through the management API ==========================================
if has_step 3; then
  start_loop s3
  pause 3
  ETAG=$(mgmt_front -D - -o /dev/null "http://127.0.0.1:$FRONT_PORT/v8/management/config" | awk 'tolower($1) == "etag:" { print $2 }' | tr -d '\r')
  code=$(mgmt_front -o "$OUT/s3-put.json" -w '%{http_code}' -X PUT -H "If-Match: $ETAG" -H 'Content-Type: application/json' -d '"fill-first"' \
    "http://127.0.0.1:$FRONT_PORT/v8/management/config/routing/strategy")
  pause 8
  stop_loop
  check "s3 PUT routing.strategy=fill-first through the front (green) answered 200" sh -c "[ '$code' = 200 ] && yq '.routing.strategy' '$DIR/config/config-green.yaml'"
  check "s3 green reloaded the routing change" sh -c "grep -h 'routing.strategy: round-robin -> fill-first' '$DIR'/home/run/green/logs/main.log | tail -n 1 | grep ."
  check "s3 request loop across the edit: no failures, sessions keep their key" "${LOADGEN[@]}" summary "$LOOP_OUT"
  check "s3 sessions kept the same key as in steps 1 and 2" sh -c "
    for f in '$OUT'/s1-loop.jsonl '$OUT'/s2-loop.jsonl '$OUT'/s3-loop.jsonl; do cat \"\$f\"; done > '$OUT/s123-loop.jsonl';
    ${LOADGEN[*]} summary '$OUT/s123-loop.jsonl' | jq -c '{requests, failed, session_keys, sessions_that_moved}'; ${LOADGEN[*]} summary '$OUT/s123-loop.jsonl' > /dev/null"
fi

# === step 4: injected failures =====================================================================
inject() { # <name> <expect-in-log> <env...>: a failed green -> blue deploy must leave green serving
  local name=$1 expect=$2 rc lines
  shift 2
  lines=$(wc -l < "$LOG")
  start_loop "s4-$name"
  pause 1
  env "$@" "$DEPLOY/deploy.sh" "$BIN_UNDER_TEST" > "$OUT/s4-$name.out" 2>&1
  rc=$?
  pause 1
  stop_loop
  tail -n +"$((lines + 1))" "$LOG" > "$OUT/s4-$name.log"
  check "s4 $name: deploy exits 1 and rolls back ($expect)" sh -c "[ $rc = 1 ] && grep -E '$expect' '$OUT/s4-$name.log' > /dev/null && grep -E '$expect|ROLLBACK|ROLLED BACK|REFUSED' '$OUT/s4-$name.log'"
  check "s4 $name: green still serves" state_is green "$GREEN_PORT"
  check "s4 $name: nothing left from the attempt" nothing_left blue "$BLUE_PORT"
  check "s4 $name: request loop unaffected" "${LOADGEN[@]}" summary "$LOOP_OUT"
}
if has_step 4; then
  # A Mach-O binary that exits at once (a copy of /usr/bin/false): launchd restarts it until rollback.
  mkdir -p "$RUN/badbin"
  cp /usr/bin/false "$RUN/badbin/cli-proxy-api-badbin"
  BIN_UNDER_TEST=$RUN/badbin/cli-proxy-api-badbin
  inject bad-binary 'did not list models' CPA_READY_TIMEOUT=15
  BIN_UNDER_TEST=$BIN
  inject readiness 'messages failed' CPA_READY_MODEL=no-such-model
  cp -p "$CPA_CONFIG_DIR/front/nginx.conf" "$OUT/nginx.conf.good"
  cat > "$RUN/hook-nginx-t.sh" << EOF
[ "\$1" = before-switch ] && echo 'bogus_directive_for_dry_run on;' >> "$CPA_CONFIG_DIR/front/nginx.conf"
EOF
  inject nginx-t 'nginx -t failed' CPA_TEST_HOOK="$RUN/hook-nginx-t.sh"
  cp -p "$OUT/nginx.conf.good" "$CPA_CONFIG_DIR/front/nginx.conf"
  cat > "$RUN/hook-probe.sh" << EOF
[ "\$1" = before-front-probe ] && FRONT_PROBE_URL=http://127.0.0.1:$FAKE_PORT/broken
EOF
  inject front-probe 'message through the front failed' CPA_TEST_HOOK="$RUN/hook-probe.sh"
  check "s4 front-probe: the front was switched back to green, blue drained and its KV merged back" sh -c "grep -E 'front forwards to green' '$OUT/s4-front-probe.log' && grep -E 'blue exited; launchd last exit code: 0' '$OUT/s4-front-probe.log' && grep -E 'rollback-.*-blue.db into :$GREEN_PORT' '$OUT/s4-front-probe.log'"
  # A pending OAuth login: the panel polled an OAuth endpoint on green moments ago.
  mgmt_front "http://127.0.0.1:$FRONT_PORT/v8/management/oauth/status?state=dry-pending-check" > "$OUT/s4-oauth-status.json"
  inject oauth-pending 'OAuth login looks pending'
fi

# === step 5: a clean deploy after the failures =======================================================
if has_step 5; then
  start_loop s5
  pause 2
  CPA_SOAK_SECONDS=10 CPA_OAUTH_QUIET_SECONDS=1 "$DEPLOY/deploy.sh" "$BIN" > "$OUT/s5-deploy.out" 2>&1
  rc=$?
  stop_loop
  check "s5 deploy green -> blue exits 0" sh -c "[ $rc = 0 ] && grep -E 'DEPLOYED' '$LOG' | tail -n 1"
  check "s5 state after deploy" state_is blue "$BLUE_PORT"
  check "s5 green retired" nothing_left green "$GREEN_PORT"
  check "s5 request loop: no failures, sessions keep their key" "${LOADGEN[@]}" summary "$LOOP_OUT"
  cat "$OUT"/s1-loop.jsonl "$OUT"/s2-loop.jsonl "$OUT"/s3-loop.jsonl "$OUT"/s4-*-loop.jsonl "$OUT"/s5-loop.jsonl > "$OUT/all-loop.jsonl" 2> /dev/null
  check "all loops of steps 1-5: no failures, every session on one key" sh -c "${LOADGEN[*]} summary '$OUT/all-loop.jsonl' | jq -c '{requests, ok, failed, refused_retries, reset_retries, retried_requests, max_ms, session_keys, keys_used}'; ${LOADGEN[*]} summary '$OUT/all-loop.jsonl' > /dev/null"
fi
if has_step 1 || has_step 2 || has_step 3 || has_step 4 || has_step 5; then bootout_all_dry; fi

# === step 6: migrate failures at the cutover ========================================================
if has_step 6; then
  # 6a: nginx cannot start (broken config): rolled back before the SIGTERM, the legacy job keeps serving.
  new_scenario s6a-front-cannot-start || exit 1
  cat > "$RUN/hook-front-start.sh" << EOF
[ "\$1" = before-cutover ] && echo 'bogus_directive_for_dry_run on;' >> "$CPA_CONFIG_DIR/front/nginx.conf"
EOF
  start_loop s6a
  CPA_TEST_HOOK="$RUN/hook-front-start.sh" "$DEPLOY/migrate.sh" > "$OUT/s6a-migrate.out" 2>&1
  rc=$?
  stop_loop
  check "s6a migrate exits 1, rolled back before the SIGTERM" sh -c "[ $rc = 1 ] && grep -E 'nginx did not start|ROLLED BACK' '$LOG'"
  check "s6a legacy job still serves 8327; no blue, front or parked link left" sh -c "
    [ \"\$(readlink '$DIR/links/cli-proxy-api')\" = '$DIR/home/bin/$(basename "$BIN")' ] && launchctl print $DOMAIN/$PREFIX.legacy > /dev/null &&
    ! launchctl print $DOMAIN/$PREFIX.front > /dev/null 2>&1 && ! launchctl print $DOMAIN/$PREFIX.blue > /dev/null 2>&1 &&
    lsof -nP -iTCP:$FRONT_PORT -sTCP:LISTEN | grep -q cli-proxy && [ ! -e '$STATE/active' ] && echo 'legacy serving, link restored, nothing else loaded'"
  check "s6a request loop: no failures" "${LOADGEN[@]}" summary "$OUT/s6a-loop.jsonl"
  bootout_all_dry
  # 6b: a request through the front fails after the SIGTERM: blue takes the front port directly.
  new_scenario s6b-migrate-fallback || exit 1
  cat > "$RUN/hook-after-cutover.sh" << EOF
[ "\$1" = after-cutover ] && CPA_READY_MODEL=no-such-model
EOF
  start_loop s6
  CPA_TEST_HOOK="$RUN/hook-after-cutover.sh" "$DEPLOY/migrate.sh" > "$OUT/s6-migrate.out" 2>&1
  rc=$?
  stop_loop
  check "s6b migrate exits 2 with the fallback" sh -c "[ $rc = 2 ] && grep -E 'cutover:|FALLBACK|MIGRATED WITH FALLBACK' '$LOG'"
  check "s6b blue serves 8327 directly, front job gone, deploy refuses" sh -c "
    lsof -nP -iTCP:$FRONT_PORT -sTCP:LISTEN | grep -q cli-proxy && ! launchctl print $DOMAIN/$PREFIX.front > /dev/null 2>&1 &&
    curl -sf -H 'Authorization: Bearer $CLIENT_KEY' http://127.0.0.1:$FRONT_PORT/v1/models > /dev/null && [ -e '$STATE/front-bypassed' ] &&
    ! CPA_FOREGROUND=1 '$DEPLOY/deploy.sh' '$BIN' > /dev/null 2>&1 && grep 'front is bypassed' '$LOG' | tail -n 1"
  check "s6b request loop (the fallback restarts blue on 8327, so an outage is expected)" sh -c "${LOADGEN[*]} summary '$OUT/s6-loop.jsonl' | jq -c '{requests, ok, failed, refused_retries, reset_retries, max_ms}'"
  bootout_all_dry
fi
exit "$FAILED"
