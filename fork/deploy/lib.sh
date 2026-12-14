# shellcheck shell=bash disable=SC2034
# Shared settings and helpers for deploy.sh and migrate.sh (blue/green proxy colours behind nginx).
# Sourced, not run. Every path, port, label, key file and binary location below can be overridden
# from the environment, which is how the dry run (fork/deploy/dryrun/dryrun.sh) drives the same
# scripts on spare ports and labels. See fork/context/deploy.md for the layout and procedure.

CPA_DEPLOY_DIR=${CPA_DEPLOY_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}

# --- layout -------------------------------------------------------------------------------------
: "${CPA_HOME:=$HOME/.local/share/cliproxyapi}"     # data dir (bin/, run/, state/, logs/, front/)
: "${CPA_CONFIG_DIR:=$HOME/.config/cliproxyapi}"    # config-blue.yaml, config-green.yaml, config.yaml link, static/
: "${CPA_STATE_DIR:=$CPA_HOME/state}"               # active, kv-<colour>.db, handoff/, deploy.lock, legacy/
: "${CPA_RUN_DIR:=$CPA_HOME/run}"                   # run/<colour>: WorkingDirectory, logs/
: "${CPA_BIN_DIR:=$CPA_HOME/bin}"                   # cli-proxy-api-<commit> binaries
: "${CPA_LINK_DIR:=$HOME/.local/bin}"               # cli-proxy-api-<colour> links the jobs run
: "${CPA_MAIN_LINK:=$CPA_LINK_DIR/cli-proxy-api}"   # convenience link to the active binary (legacy job's program)
: "${CPA_PLIST_DIR:=$HOME/Library/LaunchAgents}"    # where the colour and front plists are installed
: "${CPA_LABEL_PREFIX:=com.tsanterre.cliproxyapi}"  # jobs: <prefix>.blue, <prefix>.green, <prefix>.front
: "${CPA_DEPLOY_LOG:=$CPA_HOME/logs/deploy.log}"
# The single launchd job that migrate.sh replaces.
: "${CPA_LEGACY_LABEL:=com.tsanterre.cliproxyapi}"
: "${CPA_LEGACY_PLIST:=$CPA_PLIST_DIR/$CPA_LEGACY_LABEL.plist}"
: "${CPA_LEGACY_CONFIG:=$CPA_CONFIG_DIR/config.yaml}"
: "${CPA_LEGACY_LOG_DIR:=$CPA_HOME/logs}"

# --- ports and addresses ------------------------------------------------------------------------
: "${CPA_HOST:=127.0.0.1}"
: "${CPA_FRONT_PORT:=8317}"
: "${CPA_BLUE_PORT:=8318}"
: "${CPA_GREEN_PORT:=8319}"
: "${CPA_REHEARSE_PORT:=8320}"                      # migrate.sh rehearses nginx here before the cutover

# --- front proxy (fork/deploy/nginx) -------------------------------------------------------------
: "${CPA_FRONT_CONF_DIR:=$CPA_CONFIG_DIR/front}"
: "${CPA_FRONT_PREFIX:=$CPA_HOME/front}"
: "${NGINX:=/opt/homebrew/bin/nginx}"
export -n NGINX # nginx reads $NGINX itself (inherited listen sockets) and warns on a path

# --- keys (plaintext files; only their paths live in scripts) ---------------------------------------
: "${CPA_CLIENT_KEY_FILE:=$CPA_CONFIG_DIR/client.key}"
: "${CPA_MGMT_KEY_FILE:=$CPA_CONFIG_DIR/management.key}"

# --- tools ----------------------------------------------------------------------------------------
: "${YQ:=/opt/homebrew/bin/yq}"
: "${JQ:=jq}"
: "${CPA_JOB_PATH:=/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin}"  # PATH inside the colour jobs
: "${CPA_PROXY_ARGS:=--local-model}"                                   # extra proxy arguments after --config

# --- timings and checks ---------------------------------------------------------------------------
: "${CPA_SHUTDOWN_TIMEOUT:=900}"     # server.shutdown-timeout: drain after SIGTERM
: "${CPA_EXIT_TIMEOUT:=960}"         # plist ExitTimeOut, and how long to wait for a drained exit
: "${CPA_KV_TTL_REFRESH:=0.5}"       # server.kv-store.ttl-refresh-threshold
: "${CPA_SOAK_SECONDS:=30}"          # watch the new colour behind the front before committing
: "${CPA_READY_TIMEOUT:=90}"         # seconds for a new colour to list models
: "${CPA_READY_MODEL:=claude-haiku-4-5-20251001}"
: "${CPA_OAUTH_QUIET_SECONDS:=300}"  # refuse while the panel touched OAuth endpoints this recently
: "${CPA_FRONT_START_TIMEOUT:=15}"   # migrate: seconds for nginx to serve the front port after SIGTERM
: "${CPA_TEST_HOOK:=}"               # dry run only: file sourced at named points to inject failures

DOMAIN=gui/$(id -u)
LABEL_FRONT=$CPA_LABEL_PREFIX.front
HANDOFF_DIR=$CPA_STATE_DIR/handoff
LOCK_DIR=$CPA_STATE_DIR/deploy.lock
SCRIPT_NAME=${SCRIPT_NAME:-$(basename "$0" .sh)}

# --- logging --------------------------------------------------------------------------------------
ts() { perl -MPOSIX=strftime -MTime::HiRes=time -e '$t = time; printf "%s.%03dZ", strftime("%Y-%m-%dT%H:%M:%S", gmtime($t)), ($t - int($t)) * 1000'; }
log() {
  local line
  line="$(ts) ${SCRIPT_NAME}[$$] $*"
  printf '%s\n' "$line" >> "$CPA_DEPLOY_LOG"
  [ -n "${CPA_QUIET:-}" ] || printf '%s\n' "$line" >&2
}
now_ms() { perl -MTime::HiRes=time -e 'printf "%d", time * 1000'; }
hook() { # <point>: dry-run failure injection; a no-op unless CPA_TEST_HOOK names a file
  if [ -n "$CPA_TEST_HOOK" ]; then
    log "test hook: $1"
    # shellcheck disable=SC1090
    . "$CPA_TEST_HOOK" "$1"
  fi
}
pause() { perl -e "select(undef, undef, undef, $1)"; } # fractional sleep

# --- run in the background ------------------------------------------------------------------------
# A deploy outlives the caller's session (the old colour drains for up to 15 minutes) and a migration
# briefly closes the port the caller's own API traffic may use, so both re-exec themselves detached
# unless CPA_FOREGROUND=1.
detach() { # "$@" of the calling script
  if [ -z "${CPA_FOREGROUND:-}" ] && [ -z "${CPA_DETACHED:-}" ]; then
    mkdir -p "$(dirname "$CPA_DEPLOY_LOG")"
    CPA_DETACHED=1 CPA_QUIET=1 nohup "$0" "$@" < /dev/null >> "$CPA_DEPLOY_LOG" 2>&1 &
    echo "$SCRIPT_NAME running detached as pid $!; follow with: tail -f $CPA_DEPLOY_LOG"
    exit 0
  fi
}

# --- lock -----------------------------------------------------------------------------------------
LOCK_HELD=
lock_take() {
  mkdir -p "$CPA_STATE_DIR"
  if ! mkdir "$LOCK_DIR" 2> /dev/null; then
    local holder
    holder=$(cat "$LOCK_DIR/pid" 2> /dev/null || true)
    if [ -n "$holder" ] && kill -0 "$holder" 2> /dev/null; then
      log "another deploy or migration holds $LOCK_DIR (pid $holder)"
      exit 1
    fi
    log "removing stale lock $LOCK_DIR (pid ${holder:-unknown} is gone)"
    rm -rf "$LOCK_DIR"
    mkdir "$LOCK_DIR" || { log "cannot take $LOCK_DIR"; exit 1; }
  fi
  echo $$ > "$LOCK_DIR/pid"
  LOCK_HELD=1
}
lock_release() { if [ -n "$LOCK_HELD" ]; then rm -rf "$LOCK_DIR"; LOCK_HELD=; fi; }

# --- colours --------------------------------------------------------------------------------------
valid_colour() { [ "$1" = blue ] || [ "$1" = green ]; }
other_colour() { if [ "$1" = blue ]; then echo green; else echo blue; fi; }
colour_port() { if [ "$1" = blue ]; then echo "$CPA_BLUE_PORT"; else echo "$CPA_GREEN_PORT"; fi; }
colour_label() { echo "$CPA_LABEL_PREFIX.$1"; }
colour_plist() { echo "$CPA_PLIST_DIR/$CPA_LABEL_PREFIX.$1.plist"; }
colour_config() { echo "$CPA_CONFIG_DIR/config-$1.yaml"; }
colour_link() { echo "$CPA_LINK_DIR/cli-proxy-api-$1"; }
colour_kv() { echo "$CPA_STATE_DIR/kv-$1.db"; }
colour_run() { echo "$CPA_RUN_DIR/$1"; }
colour_logs() { echo "$CPA_RUN_DIR/$1/logs"; }
read_active() { tr -d '[:space:]' < "$CPA_STATE_DIR/active" 2> /dev/null || true; }
realdir() { (cd "$1" && pwd -P); }
sha() { shasum -a 256 "$1" 2> /dev/null | awk '{ print $1 }'; }

write_atomic() { # <file> <content>
  local tmp
  tmp=$(mktemp "$1.XXXXXX")
  printf '%s\n' "$2" > "$tmp"
  mv -f "$tmp" "$1"
}
link_atomic() { # <target> <link>: replace a symlink in one rename
  local tmp
  tmp="$2.tmp.$$"
  rm -f "$tmp"
  ln -s "$1" "$tmp"
  mv -f "$tmp" "$2"
}

# --- launchd --------------------------------------------------------------------------------------
job_loaded() { launchctl print "$DOMAIN/$1" > /dev/null 2>&1; }
job_pid() { launchctl print "$DOMAIN/$1" 2> /dev/null | awk '$1 == "pid" && $2 == "=" { print $3; exit }'; }
wait_pid_exit() { # <pid> <seconds>: 0 once the process is gone, 1 on timeout
  local pid=$1 deadline=$(($(date +%s) + $2)) next_note=$(($(date +%s) + 60))
  while kill -0 "$pid" 2> /dev/null; do
    [ "$(date +%s)" -lt "$deadline" ] || return 1
    if [ "$(date +%s)" -ge "$next_note" ]; then
      log "pid $pid still draining"
      next_note=$(($(date +%s) + 60))
    fi
    pause 0.2
  done
}
# Stop a colour job and let it drain. Measured on dry labels (macOS 27.3): `launchctl bootout` returns
# at once, sends SIGTERM, and SIGKILLs the process 60s later even with ExitTimeOut 960, which would cut
# a long stream. So the job gets SIGTERM through `launchctl kill` (no stop timer), the script waits for
# the drained exit (status 0 is not respawned under KeepAlive {SuccessfulExit: false}), and only then
# boots the job out. A job with no running process (crash loop) is booted out at once.
job_stop() { # <label> <seconds to wait>
  local label=$1 pid
  pid=$(job_pid "$label")
  if [ -n "$pid" ]; then
    log "stopping $label (pid $pid): SIGTERM, waiting up to ${2}s for the drained exit"
    launchctl kill SIGTERM "$DOMAIN/$label" 2> /dev/null || kill -TERM "$pid" 2> /dev/null || true
    if ! wait_pid_exit "$pid" "$2"; then
      log "WARNING: $label pid $pid did not exit in ${2}s; sending SIGKILL"
      kill -KILL "$pid" 2> /dev/null || true
      wait_pid_exit "$pid" 10 || true
    fi
  fi
  if job_loaded "$label"; then
    log "$label exited; launchd last exit code: $(launchctl print "$DOMAIN/$label" 2> /dev/null | awk '$1 == "last" && $2 == "exit" { print $5; exit }')"
    launchctl bootout "$DOMAIN/$label" 2> /dev/null || true
  fi
  pid=$(job_pid "$label")
  if [ -n "$pid" ]; then # respawned between the exit and the bootout: it has no traffic yet
    wait_pid_exit "$pid" 70 || kill -KILL "$pid" 2> /dev/null || true
  fi
  local _
  for _ in $(seq 1 50); do job_loaded "$label" || return 0; pause 0.1; done
  log "WARNING: $label still listed by launchctl after its process exited"
}
job_start() { # <label> <plist>
  launchctl enable "$DOMAIN/$1"
  launchctl bootstrap "$DOMAIN" "$2"
}

render_colour_plist() { # <colour>: write the colour's launchd plist from colour.plist.template
  local c=$1 dest tmp args="" a
  dest=$(colour_plist "$c")
  for a in $CPA_PROXY_ARGS; do args="$args    <string>$a</string>\\n"; done
  mkdir -p "$CPA_PLIST_DIR"
  tmp=$(mktemp "$dest.XXXXXX")
  sed -e "s|@LABEL@|$(colour_label "$c")|g" \
    -e "s|@PROGRAM@|$(colour_link "$c")|g" \
    -e "s|@CONFIG@|$(colour_config "$c")|g" \
    -e "s|@WORKDIR@|$(realdir "$(colour_run "$c")")|g" \
    -e "s|@HOME@|$HOME|g" \
    -e "s|@PATH@|$CPA_JOB_PATH|g" \
    -e "s|@EXIT_TIMEOUT@|$CPA_EXIT_TIMEOUT|g" \
    "$CPA_DEPLOY_DIR/colour.plist.template" | awk -v a="$args" '/@EXTRA_ARGS@/ { printf "%s", a; next } { print }' > "$tmp"
  if grep -q '@[A-Z_]*@' "$tmp"; then rm -f "$tmp"; log "unreplaced placeholder in the $c plist"; return 1; fi
  plutil -lint -s "$tmp" || { rm -f "$tmp"; return 1; }
  chmod 0644 "$tmp"
  mv -f "$tmp" "$dest"
}

# --- ports and HTTP -------------------------------------------------------------------------------
port_listening() { lsof -nP -iTCP:"$1" -sTCP:LISTEN -t > /dev/null 2>&1; }
port_refused() { # 0 when a connect to the port is refused (nothing listening)
  local rc=0
  curl -s -o /dev/null --max-time 0.5 "http://$CPA_HOST:$1/" || rc=$?
  [ "$rc" = 7 ]
}

WORK=
setup_work() { # private temp dir holding curl header files, so keys never appear in argv
  local key
  WORK=$(umask 077 && mktemp -d "${TMPDIR:-/tmp}/cpa-$SCRIPT_NAME.XXXXXX")
  [ -r "$CPA_CLIENT_KEY_FILE" ] || { log "client key file not readable: $CPA_CLIENT_KEY_FILE"; return 1; }
  [ -r "$CPA_MGMT_KEY_FILE" ] || { log "management key file not readable: $CPA_MGMT_KEY_FILE"; return 1; }
  key=$(tr -d '\r\n' < "$CPA_CLIENT_KEY_FILE")
  [ -n "$key" ] || { log "client key file is empty: $CPA_CLIENT_KEY_FILE"; return 1; }
  (umask 077 && printf 'Authorization: Bearer %s\n' "$key" > "$WORK/client.h")
  (umask 077 && printf 'x-api-key: %s\nanthropic-version: 2023-06-01\nContent-Type: application/json\n' "$key" > "$WORK/claude.h")
  key=$(tr -d '\r\n' < "$CPA_MGMT_KEY_FILE")
  [ -n "$key" ] || { log "management key file is empty: $CPA_MGMT_KEY_FILE"; return 1; }
  (umask 077 && printf 'Authorization: Bearer %s\nContent-Type: application/json\n' "$key" > "$WORK/mgmt.h")
}
cleanup_work() { [ -z "$WORK" ] || rm -rf "$WORK"; }

http_code() { # <out-file> <curl args...>: prints the status code (000 on a transport error)
  local out=$1
  shift
  curl -s -o "$out" -w '%{http_code}' "$@" 2> /dev/null || true
}

models_count() { # <base-url>: number of models listed, or empty on failure
  local code
  code=$(http_code "$WORK/models.json" --max-time 10 -H @"$WORK/client.h" "$1/v1/models")
  [ "$code" = 200 ] || return 1
  "$JQ" -r '.data | length' "$WORK/models.json" 2> /dev/null
}

wait_models() { # <base-url> <seconds>: until /v1/models lists at least one model
  local deadline=$(($(date +%s) + $2)) n
  while :; do
    n=$(models_count "$1" || true)
    if [ -n "$n" ] && [ "$n" -gt 0 ] 2> /dev/null; then
      log "$1/v1/models lists $n models"
      return 0
    fi
    [ "$(date +%s)" -lt "$deadline" ] || { log "$1/v1/models listed no models within ${2}s"; return 1; }
    pause 0.5
  done
}

message_check() { # <base-url>: one non-streaming /v1/messages answered 200 with content
  local code body
  body=$(printf '{"model":"%s","max_tokens":16,"messages":[{"role":"user","content":"Reply with the word ok."}]}' "$CPA_READY_MODEL")
  code=$(http_code "$WORK/message.json" --max-time 120 -H @"$WORK/claude.h" -d "$body" "$1/v1/messages")
  if [ "$code" = 200 ] && "$JQ" -e '.type == "message" and (.content | length) > 0' "$WORK/message.json" > /dev/null 2>&1; then
    log "$1/v1/messages: 200, $(head -c 160 "$WORK/message.json" | tr '\n' ' ')"
    return 0
  fi
  log "$1/v1/messages failed: http $code $(head -c 300 "$WORK/message.json" 2> /dev/null | tr '\n' ' ')"
  return 1
}

stream_check() { # <base-url>: one streaming /v1/messages that ends with message_stop
  local code body
  body=$(printf '{"model":"%s","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"Reply with the word ok."}]}' "$CPA_READY_MODEL")
  code=$(http_code "$WORK/stream.txt" --max-time 120 -N -H @"$WORK/claude.h" -d "$body" "$1/v1/messages")
  if [ "$code" = 200 ] && grep -q '^event: message_stop' "$WORK/stream.txt"; then
    log "$1/v1/messages stream: 200, $(grep -c '^event:' "$WORK/stream.txt") events ending with message_stop"
    return 0
  fi
  log "$1/v1/messages stream failed: http $code $(head -c 300 "$WORK/stream.txt" 2> /dev/null | tr '\n' ' ')"
  return 1
}

readiness() { # <base-url>: models listed, one non-streaming and one streaming message
  wait_models "$1" "$CPA_READY_TIMEOUT" && message_check "$1" && stream_check "$1"
}

# --- management API -------------------------------------------------------------------------------
mgmt() { # <method> <base-url> <path> [json-body]: prints the body; fails on a non-2xx status
  local code
  if [ $# -ge 4 ]; then
    code=$(http_code "$WORK/mgmt.json" --max-time 120 -X "$1" -H @"$WORK/mgmt.h" -d "$4" "$2/v8/management$3")
  else
    code=$(http_code "$WORK/mgmt.json" --max-time 120 -X "$1" -H @"$WORK/mgmt.h" "$2/v8/management$3")
  fi
  cat "$WORK/mgmt.json" 2> /dev/null
  case "$code" in 2??) return 0 ;; *) echo " (http $code)"; return 1 ;; esac
}

# Export a KV snapshot from the process on <src-port> and merge it into the one on <dst-port>.
# Export writes handoff/<name> next to the exporter's KV file; import reads handoff/<name> next to the
# importer's. When the two differ (the legacy job keeps its KV in the auth dir), the file is copied.
kv_handoff() { # <src-port> <dst-port> <name>
  local out path
  if ! out=$(mgmt POST "http://$CPA_HOST:$1" /kv/handoff/export "{\"name\":\"$3\"}"); then
    log "KV export $3 from :$1 failed: $out"
    return 1
  fi
  path=$(printf '%s' "$out" | "$JQ" -r '.path')
  log "KV export from :$1 -> $path ($(printf '%s' "$out" | "$JQ" -r '.size') bytes)"
  mkdir -p "$HANDOFF_DIR"
  if [ "$(realdir "$(dirname "$path")")" != "$(realdir "$HANDOFF_DIR")" ]; then
    cp -p "$path" "$HANDOFF_DIR/$3" || { log "copy $path to $HANDOFF_DIR failed"; return 1; }
    rm -f "$path"
  fi
  kv_import "$2" "$3"
}
kv_import() { # <dst-port> <name>: merge handoff/<name> into the process on <dst-port>, then delete it
  local out
  if ! out=$(mgmt POST "http://$CPA_HOST:$1" /kv/handoff/import "{\"name\":\"$2\"}"); then
    log "KV import $2 into :$1 failed: $out"
    return 1
  fi
  log "KV import $2 into :$1: $(printf '%s' "$out" | "$JQ" -c '{copied, merged, skipped, expired}')"
  rm -f "$HANDOFF_DIR/$2"
}
kv_import_closed() { # <closed-kv-file> <dst-port> <name>: merge a KV file whose process has exited
  [ -f "$1" ] || { log "no KV file at $1 to merge"; return 1; }
  mkdir -p "$HANDOFF_DIR"
  cp -p "$1" "$HANDOFF_DIR/$3" || return 1
  kv_import "$2" "$3"
}

# --- pending OAuth logins -------------------------------------------------------------------------
# The proxy keeps OAuth login sessions in process memory and has no endpoint that lists them, so a
# login started on the old process cannot finish once it exits. Two signs of one in progress:
#   1. the process listens on a port besides its own: the web panel's login starts a callback
#      forwarder (Claude 54545, Codex 1455, Antigravity 51121, Google Ultra 8787) until it completes;
#   2. the panel called a /v8/management/oauth/ endpoint (auth-url, status polling, callback) within
#      the last CPA_OAUTH_QUIET_SECONDS; this also covers device-code logins, which listen nowhere.
oauth_pending() { # <pid> <port> <logs-dir>: 0 (and a reason on stdout) when a login looks pending
  local extra cutoff recent
  extra=$(lsof -nP -a -p "$1" -iTCP -sTCP:LISTEN 2> /dev/null | awk -v own=":$2" 'NR > 1 && $9 !~ (own "$") { print $9 }' | paste -sd' ' -)
  if [ -n "$extra" ]; then
    echo "pid $1 listens on $extra besides :$2 (an OAuth callback forwarder)"
    return 0
  fi
  cutoff=$(date -v-"${CPA_OAUTH_QUIET_SECONDS}"S '+%Y-%m-%d %H:%M:%S')
  recent=$(cat "$3"/main.log 2> /dev/null | awk -v c="[$cutoff]" 'substr($0, 1, 21) >= c && /"\/v[08]\/management\/(oauth\/|[a-z-]+-auth-url|get-auth-status)/' | tail -n 1)
  if [ -n "$recent" ]; then
    echo "OAuth endpoint used within ${CPA_OAUTH_QUIET_SECONDS}s: $recent"
    return 0
  fi
  return 1
}

# --- configs --------------------------------------------------------------------------------------
# Render a colour's config from another config file: copy it and set only the instance keys.
render_colour_config() { # <colour> <source-config>
  local c=$1 src=$2 dest tmp other_logs legacy_logs
  dest=$(colour_config "$c")
  mkdir -p "$(colour_logs blue)" "$(colour_logs green)" "$CPA_LEGACY_LOG_DIR" "$CPA_STATE_DIR"
  other_logs=$(realdir "$(colour_logs "$(other_colour "$c")")")
  legacy_logs=$(realdir "$CPA_LEGACY_LOG_DIR")
  if [ "$("$YQ" '.port // ""' "$src")" != "" ]; then
    log "$src has a flat top-level port key; expected the v8 nested layout"
    return 1
  fi
  tmp=$(mktemp "$dest.XXXXXX")
  PORT=$(colour_port "$c") KV=$(colour_kv "$c") OTHER_LOGS=$other_logs LEGACY_LOGS=$legacy_logs \
    "$YQ" '.server.port = env(PORT)
      | .server."kv-store".path = strenv(KV)
      | .observability.logs."extra-log-dirs" = [strenv(OTHER_LOGS), strenv(LEGACY_LOGS)]' "$src" > "$tmp" || {
    rm -f "$tmp"
    log "yq failed rendering $dest"
    return 1
  }
  chmod 0600 "$tmp"
  mv -f "$tmp" "$dest"
  log "rendered $dest from $src (port $(colour_port "$c"), kv $(colour_kv "$c"), extra logs $other_logs $legacy_logs)"
}
# Shared settings every colour needs, set once by migrate.sh in the first colour's file.
apply_shared_settings() { # <config>
  local tmp
  tmp=$(mktemp "$1.XXXXXX")
  ST=$CPA_SHUTDOWN_TIMEOUT TR=$CPA_KV_TTL_REFRESH "$YQ" '.server."shutdown-timeout" = env(ST)
    | .server."kv-store"."ttl-refresh-threshold" = env(TR)' "$1" > "$tmp" || { rm -f "$tmp"; return 1; }
  chmod 0600 "$tmp"
  mv -f "$tmp" "$1"
}

# --- front ----------------------------------------------------------------------------------------
front_env() { env FRONT_CONF_DIR="$CPA_FRONT_CONF_DIR" FRONT_PREFIX="$CPA_FRONT_PREFIX" FRONT_LISTEN="$CPA_HOST:$CPA_FRONT_PORT" NGINX="$NGINX" "$@"; }
front_switch() { front_env "$CPA_DEPLOY_DIR/nginx/switch-upstream.sh" "$1"; }
front_test() { "$NGINX" -t -q -c "$CPA_FRONT_CONF_DIR/nginx.conf" -p "$CPA_FRONT_PREFIX" -e "$CPA_FRONT_PREFIX/logs/error.log"; }
front_upstream() { curl -s --max-time 2 "http://$CPA_HOST:$CPA_FRONT_PORT/__front/upstream" 2> /dev/null | tr -d '[:space:]'; }
front_url() { echo "http://$CPA_HOST:$CPA_FRONT_PORT"; }
