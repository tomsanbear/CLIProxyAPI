#!/usr/bin/env bash
# One-time migration from the single legacy launchd job (proxy listening on the front port itself)
# to the blue/green layout: blue on its own port behind an nginx front that owns the front port.
#
#   1. preflight; give the legacy process a 900s drain (server.shutdown-timeout via its management API)
#   2. render config-blue.yaml from the legacy config.yaml, the colour plists and the front config
#   3. start blue beside the legacy job, hand the KV store over, check blue (models, messages, stream)
#   4. rehearse nginx on a spare port in front of blue, second KV handoff
#   5. cutover: park the legacy job's program link (so launchd cannot respawn the proxy when the
#      drained process exits), SIGTERM the legacy process (its listener closes at once, in-flight
#      requests keep draining), and as soon as the port refuses connections bootstrap the front job;
#      nginx retries its bind for ~2.5s on its own. Then probe through the front.
#   6. commit (state/active = blue); wait for the legacy process to drain and exit; boot the legacy
#      job out and move its plist aside; config.yaml becomes a link to config-blue.yaml; merge the
#      legacy KV file into blue.
#
# Rollback: before the cutover everything is undone (blue stopped, rendered files removed, the legacy
# drain setting restored) and the legacy job keeps serving untouched. If the front does not serve
# within CPA_FRONT_START_TIMEOUT after the SIGTERM, the fallback serves blue directly on the front
# port (config-blue.yaml port = front port, blue restarted) and the run exits 2; deploy.sh refuses to
# run until the front is fixed (fork/context/deploy.md).
#
# Usage: migrate.sh [binary]   (default: the binary the legacy job runs)
# Runs detached unless CPA_FOREGROUND=1. Log: $CPA_DEPLOY_LOG.
# shellcheck disable=SC2329 # on_signal and the rollback paths run from traps
set -uo pipefail
SCRIPT_NAME=migrate
# shellcheck source-path=SCRIPTDIR source=lib.sh disable=SC2034,SC2329
. "$(cd "$(dirname "$0")" && pwd)/lib.sh"

detach "$@"
mkdir -p "$(dirname "$CPA_DEPLOY_LOG")"

RUN_ID=$(date -u +%Y%m%dT%H%M%SZ)
LEGACY_DIR=$CPA_STATE_DIR/legacy
LEGACY_URL=http://$CPA_HOST:$CPA_FRONT_PORT
BLUE_PORT=$CPA_BLUE_PORT
BLUE_LABEL=$(colour_label blue)
GREEN_LABEL=$(colour_label green)
BLUE_URL=http://$CPA_HOST:$BLUE_PORT
PHASE=init
ORIG_SHUTDOWN=
LEGACY_LINK_PREV=
REHEARSE_PID=

finish() {
  if [ -n "$REHEARSE_PID" ]; then kill -TERM "$REHEARSE_PID" 2> /dev/null || true; fi
  cleanup_work
  lock_release
}
refuse() { log "REFUSED: $*"; finish; exit 1; }

set_legacy_shutdown() { # <seconds>: through the legacy process's own management API (it persists and reloads)
  local etag code
  etag=$(curl -s -D - -o /dev/null --max-time 10 -H @"$WORK/mgmt.h" "$LEGACY_URL/v8/management/config" | awk 'tolower($1) == "etag:" { print $2 }' | tr -d '\r')
  code=$(http_code "$WORK/put.json" --max-time 10 -X PUT -H @"$WORK/mgmt.h" -H "If-Match: $etag" -d "$1" "$LEGACY_URL/v8/management/config/server/shutdown-timeout")
  [ "$code" = 200 ] || { log "PUT server.shutdown-timeout: http $code $(head -c 200 "$WORK/put.json")"; return 1; }
  [ "$(mgmt GET "$LEGACY_URL" /config/server/shutdown-timeout)" = "$1" ]
}

rollback() { # <reason>: only before the cutover
  trap - INT TERM HUP
  log "ROLLBACK from phase $PHASE: $*"
  if [ -n "$REHEARSE_PID" ]; then
    "$NGINX" -c "$WORK/rehearse/conf/nginx.conf" -p "$WORK/rehearse/prefix" -e "$WORK/rehearse/prefix/logs/error.log" -s quit 2> /dev/null || kill -TERM "$REHEARSE_PID" 2> /dev/null
    wait_pid_exit "$REHEARSE_PID" 10 || kill -KILL "$REHEARSE_PID" 2> /dev/null
    REHEARSE_PID=
  fi
  if job_loaded "$BLUE_LABEL"; then job_stop "$BLUE_LABEL" "$CPA_EXIT_TIMEOUT"; fi
  launchctl disable "$DOMAIN/$BLUE_LABEL" 2> /dev/null
  rm -f "$(colour_plist blue)" "$(colour_plist green)" "$CPA_PLIST_DIR/$LABEL_FRONT.plist" \
    "$(colour_config blue)" "$(colour_config green)" "$(colour_link blue)" "$(colour_kv blue)"
  rm -rf "$CPA_FRONT_CONF_DIR"
  if [ -n "$ORIG_SHUTDOWN" ] && [ "$ORIG_SHUTDOWN" != "$CPA_SHUTDOWN_TIMEOUT" ]; then
    if set_legacy_shutdown "$ORIG_SHUTDOWN"; then
      log "legacy server.shutdown-timeout restored to $ORIG_SHUTDOWN"
    else
      log "WARNING: could not restore the legacy server.shutdown-timeout to $ORIG_SHUTDOWN"
    fi
  fi
  log "ROLLED BACK: legacy job $CPA_LEGACY_LABEL still serves $CPA_FRONT_PORT ($(models_count "$LEGACY_URL" || echo '?') models)"
  finish
  exit 1
}
on_signal() {
  case "$PHASE" in
    prepared | started) rollback "interrupted by a signal" ;;
    cutover | committed) log "interrupted during $PHASE; finish by hand (fork/context/deploy.md)"; finish; exit 3 ;;
    *) refuse "interrupted by a signal" ;;
  esac
}
trap on_signal INT TERM HUP

lock_take
setup_work || refuse "keys unavailable"

# --- preflight ------------------------------------------------------------------------------------
PHASE=preflight
log "migrate $RUN_ID: legacy $CPA_LEGACY_LABEL on $CPA_FRONT_PORT -> front + blue ($BLUE_PORT)"
[ -z "$(read_active)" ] || refuse "$CPA_STATE_DIR/active exists: already migrated"
[ -f "$CPA_LEGACY_PLIST" ] || refuse "missing legacy plist $CPA_LEGACY_PLIST"
[ -f "$CPA_LEGACY_CONFIG" ] && [ ! -L "$CPA_LEGACY_CONFIG" ] || refuse "legacy config $CPA_LEGACY_CONFIG is missing or already a link"
LEGACY_PID=$(job_pid "$CPA_LEGACY_LABEL")
[ -n "$LEGACY_PID" ] || refuse "legacy job $CPA_LEGACY_LABEL is not running"
LEGACY_PROGRAM=$(/usr/libexec/PlistBuddy -c 'Print :ProgramArguments:0' "$CPA_LEGACY_PLIST")
[ "$LEGACY_PROGRAM" = "$CPA_MAIN_LINK" ] || refuse "legacy plist runs $LEGACY_PROGRAM, expected the link $CPA_MAIN_LINK"
[ -L "$CPA_MAIN_LINK" ] || refuse "$CPA_MAIN_LINK is not a symlink"
LEGACY_LINK_PREV=$(readlink "$CPA_MAIN_LINK")
SRC_BIN=${1:-$LEGACY_LINK_PREV}
case "$SRC_BIN" in /*) ;; *) refuse "binary path must be absolute: $SRC_BIN" ;; esac
[ -f "$SRC_BIN" ] && [ -x "$SRC_BIN" ] || refuse "binary missing or not executable: $SRC_BIN"
grep -q 'Mach-O.*arm64' <<< "$(file "$SRC_BIN")" || refuse "not an arm64 Mach-O binary: $SRC_BIN"
n=$(models_count "$LEGACY_URL" || true)
[ -n "$n" ] && [ "$n" -gt 0 ] || refuse "legacy proxy on $CPA_FRONT_PORT does not list models"
for l in "$BLUE_LABEL" "$GREEN_LABEL" "$LABEL_FRONT"; do job_loaded "$l" && refuse "$l is already loaded"; done
for p in "$BLUE_PORT" "$CPA_GREEN_PORT" "$CPA_REHEARSE_PORT"; do port_listening "$p" && refuse "port $p is in use"; done
[ -x "$NGINX" ] || refuse "nginx not found at $NGINX"
[ -x "$YQ" ] || refuse "yq not found at $YQ"
if reason=$(oauth_pending "$LEGACY_PID" "$CPA_FRONT_PORT" "$CPA_LEGACY_LOG_DIR"); then
  refuse "an OAuth login looks pending on the legacy proxy: $reason"
fi
mkdir -p "$CPA_BIN_DIR"
BIN=$CPA_BIN_DIR/$(basename "$SRC_BIN")
if [ "$(realdir "$(dirname "$SRC_BIN")")" != "$(realdir "$CPA_BIN_DIR")" ]; then
  if [ -e "$BIN" ] && ! cmp -s "$SRC_BIN" "$BIN"; then refuse "$BIN exists with different content"; fi
  [ -e "$BIN" ] || cp -p "$SRC_BIN" "$BIN" || refuse "copy to $BIN failed"
fi
log "preflight ok: legacy pid $LEGACY_PID lists $n models; binary $BIN"

# --- prepare --------------------------------------------------------------------------------------
PHASE=prepared
mkdir -p "$LEGACY_DIR" "$HANDOFF_DIR" "$(colour_logs blue)" "$(colour_logs green)"
cp -p "$CPA_LEGACY_CONFIG" "$LEGACY_DIR/config.yaml.$RUN_ID"
cp -p "$CPA_LEGACY_PLIST" "$LEGACY_DIR/$(basename "$CPA_LEGACY_PLIST").$RUN_ID"
ORIG_SHUTDOWN=$(mgmt GET "$LEGACY_URL" /config/server/shutdown-timeout 2> /dev/null || true)
case "$ORIG_SHUTDOWN" in '' | *[!0-9]*) ORIG_SHUTDOWN=0 ;; esac
if [ "$ORIG_SHUTDOWN" != "$CPA_SHUTDOWN_TIMEOUT" ]; then
  log_lines=$(wc -l < "$CPA_LEGACY_LOG_DIR/main.log" 2> /dev/null | tr -d ' ')
  set_legacy_shutdown "$CPA_SHUTDOWN_TIMEOUT" || rollback "could not set the legacy server.shutdown-timeout"
  # The running process applies the saved value through its config reload; wait for that log line.
  deadline=$(($(date +%s) + 15))
  reloaded=
  while [ -z "$reloaded" ] && [ "$(date +%s)" -lt "$deadline" ]; do
    reloaded=$(tail -n +"$((${log_lines:-0} + 1))" "$CPA_LEGACY_LOG_DIR/main.log" 2> /dev/null | grep 'config successfully reloaded' | tail -n 1)
    [ -n "$reloaded" ] || pause 0.5
  done
  [ -n "$reloaded" ] || rollback "the legacy process logged no config reload after the shutdown-timeout change"
  log "legacy server.shutdown-timeout $ORIG_SHUTDOWN -> $CPA_SHUTDOWN_TIMEOUT; reloaded: $reloaded"
fi
LEGACY_SHA=$(sha "$CPA_LEGACY_CONFIG")
render_colour_config blue "$CPA_LEGACY_CONFIG" || rollback "rendering config-blue.yaml failed"
apply_shared_settings "$(colour_config blue)" || rollback "setting shared keys in config-blue.yaml failed"
render_colour_config green "$(colour_config blue)" || rollback "rendering config-green.yaml failed"
render_colour_plist blue || rollback "rendering the blue plist failed"
render_colour_plist green || rollback "rendering the green plist failed"
launchctl disable "$DOMAIN/$GREEN_LABEL"
FRONT_LABEL=$LABEL_FRONT NGINX=$NGINX "$CPA_DEPLOY_DIR/nginx/render.sh" "$CPA_FRONT_CONF_DIR" "$CPA_FRONT_PREFIX" "$CPA_HOST:$CPA_FRONT_PORT" > /dev/null \
  || rollback "rendering the front config failed"
front_switch "$BLUE_PORT" 2> "$WORK/switch.txt" || rollback "writing the front upstream failed: $(tr '\n' ' ' < "$WORK/switch.txt")"
front_test 2> "$WORK/nginx-t.txt" || rollback "nginx -t fails: $(tr '\n' ' ' < "$WORK/nginx-t.txt")"
rm -f "$(colour_kv blue)" "$(colour_kv green)"
link_atomic "$BIN" "$(colour_link blue)"
log "prepared: configs, plists, front config (upstream $BLUE_PORT), $(colour_link blue) -> $BIN"
hook prepared

# --- start blue beside the legacy job ---------------------------------------------------------------
PHASE=started
job_start "$BLUE_LABEL" "$(colour_plist blue)" || rollback "launchctl bootstrap $BLUE_LABEL failed"
wait_models "$BLUE_URL" "$CPA_READY_TIMEOUT" || rollback "blue did not list models on $BLUE_PORT"
BLUE_PID=$(job_pid "$BLUE_LABEL")
kv_handoff "$CPA_FRONT_PORT" "$BLUE_PORT" "migrate-$RUN_ID-1-legacy.db" || rollback "first KV handoff failed"
hook before-readiness
readiness "$BLUE_URL" || rollback "readiness failed on blue"

# Rehearse the front on a spare port, in front of blue, with the same nginx.conf template.
R=$WORK/rehearse
FRONT_LABEL=$LABEL_FRONT.rehearse NGINX=$NGINX "$CPA_DEPLOY_DIR/nginx/render.sh" "$R/conf" "$R/prefix" "$CPA_HOST:$CPA_REHEARSE_PORT" > /dev/null || rollback "rendering the rehearsal front failed"
FRONT_CONF_DIR=$R/conf FRONT_PREFIX=$R/prefix FRONT_LISTEN=$CPA_HOST:$CPA_REHEARSE_PORT NGINX=$NGINX \
  "$CPA_DEPLOY_DIR/nginx/switch-upstream.sh" "$BLUE_PORT" 2> /dev/null || rollback "rehearsal front config failed"
"$NGINX" -c "$R/conf/nginx.conf" -p "$R/prefix" -e "$R/prefix/logs/error.log" -g 'daemon off;' > "$R/stdout.log" 2>&1 &
REHEARSE_PID=$!
deadline=$(($(date +%s) + 10))
until [ "$(curl -s --max-time 1 "http://$CPA_HOST:$CPA_REHEARSE_PORT/__front/upstream" | tr -d '[:space:]')" = "$BLUE_PORT" ]; do
  [ "$(date +%s)" -lt "$deadline" ] || rollback "rehearsal nginx did not serve $CPA_REHEARSE_PORT: $(cat "$R/prefix/logs/error.log" 2> /dev/null)"
  pause 0.1
done
if ! { wait_models "http://$CPA_HOST:$CPA_REHEARSE_PORT" 5 && message_check "http://$CPA_HOST:$CPA_REHEARSE_PORT" \
  && stream_check "http://$CPA_HOST:$CPA_REHEARSE_PORT"; }; then
  rollback "rehearsal through nginx on $CPA_REHEARSE_PORT failed"
fi
"$NGINX" -c "$R/conf/nginx.conf" -p "$R/prefix" -e "$R/prefix/logs/error.log" -s quit
wait_pid_exit "$REHEARSE_PID" 10 || kill -KILL "$REHEARSE_PID"
REHEARSE_PID=
log "rehearsal: nginx on $CPA_REHEARSE_PORT forwarded models, a message and a stream to blue, then quit"

kv_handoff "$CPA_FRONT_PORT" "$BLUE_PORT" "migrate-$RUN_ID-2-legacy.db" || rollback "second KV handoff failed"
if [ "$(sha "$CPA_LEGACY_CONFIG")" != "$LEGACY_SHA" ]; then
  log "$CPA_LEGACY_CONFIG changed during the overlap; re-rendering config-blue.yaml"
  render_colour_config blue "$CPA_LEGACY_CONFIG" || rollback "re-rendering config-blue.yaml failed"
  apply_shared_settings "$(colour_config blue)" || rollback "re-applying shared keys to config-blue.yaml failed"
  render_colour_config green "$(colour_config blue)" || rollback "re-rendering config-green.yaml failed"
  pause 2
  wait_models "$BLUE_URL" 15 || rollback "blue stopped listing models after the config reload"
fi
[ "$(job_pid "$BLUE_LABEL")" = "$BLUE_PID" ] || rollback "blue restarted during the checks"
[ "$(job_pid "$CPA_LEGACY_LABEL")" = "$LEGACY_PID" ] || rollback "the legacy process changed (pid $LEGACY_PID -> $(job_pid "$CPA_LEGACY_LABEL"))"
cp -p "$CPA_FRONT_CONF_DIR/$LABEL_FRONT.plist" "$CPA_PLIST_DIR/$LABEL_FRONT.plist" || rollback "installing the front plist failed"
hook before-cutover

# --- cutover --------------------------------------------------------------------------------------
# The legacy job has KeepAlive=true: launchd would respawn the proxy the moment the drained process
# exits, and `launchctl bootout` would SIGKILL the drain after the job's ExitTimeOut (30s). So the
# program link the job runs is pointed at a parked stub first; a respawn then runs the stub, which
# only sleeps until the job is booted out.
#
# The front job starts before the SIGTERM. While the legacy process holds the port, nginx's bind fails
# and nginx retries it every 500ms (five tries) on its own; launchd spawning nginx and nginx parsing
# its config, which took up to 1.2s on a loaded machine in the dry run, happen while the legacy proxy
# still serves. The SIGTERM is timed against nginx's retry clock: the error log's modification time
# marks the failed bind, and the legacy process gets SIGTERM CPA_CUTOVER_LEAD_MS (150) before nginx's
# next try. Its listener closes at once, nginx binds on that try, and the port refuses connections for
# about the lead time; if the listener closes late, nginx binds 500ms later on the try after.
# (If nginx can bind beside the legacy listener, e.g. a specific address next to a wildcard one, it
# serves before the SIGTERM and nothing is refused.)
PHASE=cutover
ERR_LOG=$CPA_FRONT_PREFIX/logs/error.log
mkdir -p "$(dirname "$ERR_LOG")"
err_lines=$(wc -l < "$ERR_LOG" 2> /dev/null | tr -d ' ')
front_serves() { [ "$(curl -s --max-time 0.5 "http://$CPA_HOST:$CPA_FRONT_PORT/__front/upstream" 2> /dev/null | tr -d '[:space:]')" = "$BLUE_PORT" ]; }
link_atomic "$CPA_DEPLOY_DIR/parked.sh" "$CPA_MAIN_LINK"
t_boot=$(now_ms)
if ! launchctl bootstrap "$DOMAIN" "$CPA_PLIST_DIR/$LABEL_FRONT.plist"; then
  link_atomic "$LEGACY_LINK_PREV" "$CPA_MAIN_LINK"
  PHASE=started
  rollback "launchctl bootstrap $LABEL_FRONT failed"
fi
waiting=
until [ -n "$waiting" ]; do
  if front_serves; then
    waiting="serving beside the legacy listener"
  elif grep -q "bind() to .*:$CPA_FRONT_PORT failed" < <(tail -n +"$((${err_lines:-0} + 1))" "$ERR_LOG" 2> /dev/null); then
    # nginx retries 500ms after the failure it just logged; aim the SIGTERM just before that try.
    t_fail=$(stat -f %Fm "$ERR_LOG" | awk '{ printf "%d", $1 * 1000 }')
    t_target=$((t_fail + 500 - ${CPA_CUTOVER_LEAD_MS:-150}))
    while [ "$t_target" -lt $(($(now_ms) + 20)) ]; do t_target=$((t_target + 500)); done
    while [ "$(now_ms)" -lt "$t_target" ]; do pause 0.005; done
    waiting="bind failed at -$(($(now_ms) - t_fail))ms; SIGTERM aimed ${CPA_CUTOVER_LEAD_MS:-150}ms before nginx's next try"
  elif [ $(($(now_ms) - t_boot)) -gt 10000 ] || grep -q '\[emerg\]' < <(tail -n +"$((${err_lines:-0} + 1))" "$ERR_LOG" 2> /dev/null | grep -v 'bind()'); then
    job_stop "$LABEL_FRONT" 10
    link_atomic "$LEGACY_LINK_PREV" "$CPA_MAIN_LINK"
    PHASE=started
    rollback "nginx did not start within 10s: $(tail -n 3 "$ERR_LOG" 2> /dev/null | tr '\n' ' ')"
  else
    pause 0.01
  fi
done
t_term=$(now_ms)
kill -TERM "$LEGACY_PID"
front_ok=
until [ $(($(now_ms) - t_term)) -gt $((CPA_FRONT_START_TIMEOUT * 1000)) ]; do
  if front_serves; then
    front_ok=1
    break
  fi
  pause 0.01
done
t_up=$(now_ms)
log "cutover: front job bootstrapped at -$((t_term - t_boot))ms ($waiting), SIGTERM to the legacy pid at +0ms, front serving at +$((t_up - t_term))ms (refused window <= $((t_up - t_term))ms)"
hook after-cutover

if [ -z "$front_ok" ] || ! wait_models "$(front_url)" 5 || ! message_check "$(front_url)"; then
  # Fallback: serve blue directly on the front port. The legacy listener is already closed.
  log "FALLBACK: the front does not serve $CPA_FRONT_PORT; serving blue directly on it"
  job_stop "$LABEL_FRONT" 10
  rm -f "$CPA_PLIST_DIR/$LABEL_FRONT.plist"
  tmp=$(mktemp "$(colour_config blue).XXXXXX")
  PORT=$CPA_FRONT_PORT "$YQ" '.server.port = env(PORT)' "$(colour_config blue)" > "$tmp" && mv -f "$tmp" "$(colour_config blue)"
  job_stop "$BLUE_LABEL" "$CPA_EXIT_TIMEOUT"
  job_start "$BLUE_LABEL" "$(colour_plist blue)"
  if wait_models "$(front_url)" "$CPA_READY_TIMEOUT"; then
    log "FALLBACK: blue serves $CPA_FRONT_PORT directly"
  else
    log "CRITICAL: blue does not serve $CPA_FRONT_PORT either; restore the legacy job (fork/context/deploy.md)"
  fi
  write_atomic "$CPA_STATE_DIR/active" blue
  write_atomic "$CPA_STATE_DIR/front-bypassed" "$RUN_ID: blue listens on $CPA_FRONT_PORT directly; fix the front, then follow fork/context/deploy.md"
  FALLBACK=1
else
  FALLBACK=
fi

# --- commit and retire the legacy job ----------------------------------------------------------------
PHASE=committed
write_atomic "$CPA_STATE_DIR/active" blue
log "COMMITTED: blue active$([ -n "$FALLBACK" ] && echo ' (front bypassed)'); waiting for the legacy pid $LEGACY_PID to drain"
t0=$(date +%s)
if ! wait_pid_exit "$LEGACY_PID" "$CPA_EXIT_TIMEOUT"; then
  log "WARNING: legacy pid $LEGACY_PID still running after ${CPA_EXIT_TIMEOUT}s; SIGKILL"
  kill -KILL "$LEGACY_PID" 2> /dev/null
  wait_pid_exit "$LEGACY_PID" 10
fi
log "legacy process exited after $(($(date +%s) - t0))s"
job_stop "$CPA_LEGACY_LABEL" 10
mv -f "$CPA_LEGACY_PLIST" "$LEGACY_DIR/$(basename "$CPA_LEGACY_PLIST")"
link_atomic "$BIN" "$CPA_MAIN_LINK"
# Only now, with no process watching config.yaml any more, replace it by a link to the active file.
mv -f "$CPA_LEGACY_CONFIG" "$LEGACY_DIR/config.yaml"
link_atomic "config-blue.yaml" "$CPA_LEGACY_CONFIG"
log "legacy job booted out; plist and config.yaml moved to $LEGACY_DIR; config.yaml -> config-blue.yaml; $CPA_MAIN_LINK -> $BIN"
status=0
LEGACY_KV=$("$YQ" '.server."kv-store".path // ""' "$LEGACY_DIR/config.yaml")
if [ -z "$LEGACY_KV" ]; then
  LEGACY_AUTH=$("$YQ" '.oauth."auth-dir" // ""' "$LEGACY_DIR/config.yaml")
  # shellcheck disable=SC2088 # a literal ~/ prefix in the YAML value
  case "$LEGACY_AUTH" in "~/"*) LEGACY_AUTH=$HOME/${LEGACY_AUTH#\~/} ;; esac
  LEGACY_KV=$LEGACY_AUTH/kv.db
fi
kv_import_closed "$LEGACY_KV" "$([ -n "$FALLBACK" ] && echo "$CPA_FRONT_PORT" || echo "$BLUE_PORT")" "migrate-$RUN_ID-final-legacy.db" || { log "WARNING: final KV merge of $LEGACY_KV failed"; status=3; }
hook "done"
if [ -n "$FALLBACK" ]; then log "MIGRATED WITH FALLBACK (front bypassed)"; finish; exit 2; fi
log "MIGRATED: front $LABEL_FRONT on $CPA_FRONT_PORT -> blue $BLUE_PORT"
finish
exit "$status"
