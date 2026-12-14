#!/usr/bin/env bash
# Blue/green deploy: start the new binary as the idle colour beside the active one, hand the KV store
# over, check it, switch the nginx front to it with a graceful reload, soak, commit, then let the old
# colour drain its in-flight requests and exit. Every step before the commit rolls back on failure,
# leaving the old colour serving and nothing from the attempt running.
#
# Usage: deploy.sh <binary>
#   binary  a cli-proxy-api build (build.sh prints its path); copied into $CPA_BIN_DIR if outside it
# Runs detached unless CPA_FOREGROUND=1 (the old colour drains for up to 15 minutes); the log is
# $CPA_DEPLOY_LOG. Layout, environment overrides and the step list: fork/context/deploy.md.
# Exit status (foreground): 0 deployed, 1 refused or rolled back, 3 deployed but the old colour's
# retirement needs attention (see the log).
# shellcheck disable=SC2329 # on_signal and the rollback paths run from traps
set -uo pipefail
SCRIPT_NAME=deploy
# shellcheck source-path=SCRIPTDIR source=lib.sh disable=SC2034,SC2329
. "$(cd "$(dirname "$0")" && pwd)/lib.sh"

[ $# -eq 1 ] || { echo "usage: deploy.sh <binary>" >&2; exit 1; }
detach "$@"
mkdir -p "$(dirname "$CPA_DEPLOY_LOG")"

SRC_BIN=$1
RUN_ID=$(date -u +%Y%m%dT%H%M%SZ)
PHASE=init
NEW_LINK_PREV=
NEW=
OLD=

finish() { cleanup_work; lock_release; }

# Undo the attempt according to how far it got. The old colour keeps serving throughout.
rollback() { # <reason>
  local reason=$1
  trap - INT TERM HUP
  log "ROLLBACK from phase $PHASE: $reason"
  case "$PHASE" in
    switched)
      if front_switch "$OLD_PORT"; then
        log "front forwards to $OLD ($OLD_PORT) again"
      else
        log "CRITICAL: could not switch the front back to $OLD_PORT; check $CPA_FRONT_CONF_DIR and nginx"
      fi
      ;;
  esac
  case "$PHASE" in
    started | switched)
      # The new colour may hold requests the front sent it after the switch: stop it gracefully
      # (SIGTERM, drain, then bootout) and carry the bindings it made back to the old colour.
      job_stop "$NEW_LABEL" "$CPA_EXIT_TIMEOUT"
      launchctl disable "$DOMAIN/$NEW_LABEL"
      if [ "$PHASE" = switched ]; then
        kv_import_closed "$(colour_kv "$NEW")" "$OLD_PORT" "rollback-$RUN_ID-$NEW.db" || log "WARNING: KV merge back into $OLD failed"
      fi
      ;;
  esac
  case "$PHASE" in
    prepared | started | switched)
      if [ -n "$NEW_LINK_PREV" ]; then link_atomic "$NEW_LINK_PREV" "$NEW_LINK"; else rm -f "$NEW_LINK"; fi
      ;;
  esac
  if port_listening "$NEW_PORT"; then log "WARNING: something still listens on $NEW_PORT after the rollback"; fi
  log "ROLLED BACK: $OLD ($OLD_PORT) still active, front -> $(front_upstream)"
  finish
  exit 1
}
refuse() { log "REFUSED: $*"; finish; exit 1; }
on_signal() {
  case "$PHASE" in
    prepared | started | switched) rollback "interrupted by a signal" ;;
    committed) log "interrupted after the commit: $NEW is active; retire $OLD by hand (fork/context/deploy.md)"; finish; exit 3 ;;
    *) refuse "interrupted by a signal" ;;
  esac
}
trap on_signal INT TERM HUP

lock_take
setup_work || refuse "keys unavailable"

# --- preflight ------------------------------------------------------------------------------------
PHASE=preflight
OLD=$(read_active)
valid_colour "$OLD" || refuse "no active colour in $CPA_STATE_DIR/active (run migrate.sh first)"
[ ! -e "$CPA_STATE_DIR/front-bypassed" ] || refuse "the front is bypassed: $(cat "$CPA_STATE_DIR/front-bypassed")"
NEW=$(other_colour "$OLD")
OLD_PORT=$(colour_port "$OLD") NEW_PORT=$(colour_port "$NEW")
OLD_LABEL=$(colour_label "$OLD") NEW_LABEL=$(colour_label "$NEW")
OLD_CONFIG=$(colour_config "$OLD") NEW_CONFIG=$(colour_config "$NEW")
NEW_LINK=$(colour_link "$NEW")
log "deploy $RUN_ID: $OLD ($OLD_PORT) -> $NEW ($NEW_PORT), binary $SRC_BIN"

case "$SRC_BIN" in /*) ;; *) refuse "binary path must be absolute: $SRC_BIN" ;; esac
[ -f "$SRC_BIN" ] && [ -x "$SRC_BIN" ] || refuse "binary missing or not executable: $SRC_BIN"
grep -q 'Mach-O.*arm64' <<< "$(file "$SRC_BIN")" || refuse "not an arm64 Mach-O binary: $SRC_BIN"
[ -f "$OLD_CONFIG" ] || refuse "missing $OLD_CONFIG"
[ -f "$CPA_DEPLOY_DIR/colour.plist.template" ] || refuse "missing colour.plist.template next to deploy.sh"
OLD_PID=$(job_pid "$OLD_LABEL")
[ -n "$OLD_PID" ] || refuse "active job $OLD_LABEL is not running"
n=$(models_count "http://$CPA_HOST:$OLD_PORT" || true)
[ -n "$n" ] && [ "$n" -gt 0 ] || refuse "active colour $OLD on $OLD_PORT does not list models"
job_loaded "$NEW_LABEL" && refuse "idle job $NEW_LABEL is loaded (pid $(job_pid "$NEW_LABEL")); a previous deploy is still retiring it or failed"
port_listening "$NEW_PORT" && refuse "idle port $NEW_PORT is in use"
front_test 2> "$WORK/nginx-t.txt" || refuse "nginx -t fails on $CPA_FRONT_CONF_DIR/nginx.conf: $(tr '\n' ' ' < "$WORK/nginx-t.txt")"
[ "$(front_upstream)" = "$OLD_PORT" ] || refuse "front on $CPA_FRONT_PORT reports upstream '$(front_upstream)', expected $OLD_PORT"
if reason=$(oauth_pending "$OLD_PID" "$OLD_PORT" "$(colour_logs "$OLD")"); then
  refuse "an OAuth login looks pending on $OLD: $reason"
fi
log "preflight ok: $OLD pid $OLD_PID lists $n models; $NEW_PORT free; nginx -t clean; front -> $OLD_PORT; no OAuth login pending"

# Keep every binary in $CPA_BIN_DIR so the colour link never points into a temp dir.
mkdir -p "$CPA_BIN_DIR"
BIN=$CPA_BIN_DIR/$(basename "$SRC_BIN")
if [ "$(realdir "$(dirname "$SRC_BIN")")" != "$(realdir "$CPA_BIN_DIR")" ]; then
  if [ -e "$BIN" ] && ! cmp -s "$SRC_BIN" "$BIN"; then refuse "$BIN exists with different content"; fi
  [ -e "$BIN" ] || cp -p "$SRC_BIN" "$BIN" || refuse "copy to $BIN failed"
fi

# --- prepare the idle colour -----------------------------------------------------------------------
PHASE=prepared
NEW_LINK_PREV=$(readlink "$NEW_LINK" 2> /dev/null || true)
OLD_CONFIG_SHA=$(sha "$OLD_CONFIG")
mkdir -p "$(colour_logs "$NEW")" "$HANDOFF_DIR"
render_colour_config "$NEW" "$OLD_CONFIG" || rollback "rendering $NEW_CONFIG failed"
render_colour_plist "$NEW" || rollback "rendering the $NEW plist failed"
rm -f "$(colour_kv "$NEW")"
link_atomic "$BIN" "$NEW_LINK"
log "prepared: $NEW_LINK -> $BIN; stale $(colour_kv "$NEW") removed"
hook prepared

# --- start the new colour, hand KV over, check it ---------------------------------------------------
PHASE=started
job_start "$NEW_LABEL" "$(colour_plist "$NEW")" || rollback "launchctl bootstrap $NEW_LABEL failed"
log "bootstrapped $NEW_LABEL (pid $(job_pid "$NEW_LABEL"))"
wait_models "http://$CPA_HOST:$NEW_PORT" "$CPA_READY_TIMEOUT" || rollback "$NEW did not list models on $NEW_PORT"
NEW_PID=$(job_pid "$NEW_LABEL")
kv_handoff "$OLD_PORT" "$NEW_PORT" "deploy-$RUN_ID-1-$OLD.db" || rollback "first KV handoff failed"
hook before-readiness
readiness "http://$CPA_HOST:$NEW_PORT" || rollback "readiness failed on $NEW ($NEW_PORT)"
kv_handoff "$OLD_PORT" "$NEW_PORT" "deploy-$RUN_ID-2-$OLD.db" || rollback "second KV handoff failed"
if [ "$(sha "$OLD_CONFIG")" != "$OLD_CONFIG_SHA" ]; then
  log "$OLD_CONFIG changed during the overlap; re-rendering $NEW_CONFIG"
  render_colour_config "$NEW" "$OLD_CONFIG" || rollback "re-rendering $NEW_CONFIG failed"
  pause 2 # the new colour reloads its config on the file event
  wait_models "http://$CPA_HOST:$NEW_PORT" 15 || rollback "$NEW stopped listing models after the config reload"
fi
[ "$(job_pid "$NEW_LABEL")" = "$NEW_PID" ] || rollback "$NEW restarted during the checks (pid $NEW_PID -> $(job_pid "$NEW_LABEL"))"

# --- switch the front ------------------------------------------------------------------------------
hook before-switch
front_switch "$NEW_PORT" 2> "$WORK/switch.txt" || {
  log "switch-upstream: $(tr '\n' ' ' < "$WORK/switch.txt")"
  rollback "switching the front to $NEW_PORT failed"
}
PHASE=switched
log "front switched to $NEW ($NEW_PORT): $(tr '\n' ' ' < "$WORK/switch.txt")"
hook before-front-probe
FRONT=${FRONT_PROBE_URL:-$(front_url)}
[ "$(front_upstream)" = "$NEW_PORT" ] || rollback "front probe reports '$(front_upstream)', expected $NEW_PORT"
wait_models "$FRONT" 5 || rollback "no models through the front"
message_check "$FRONT" || rollback "a message through the front failed"

deadline=$(($(date +%s) + CPA_SOAK_SECONDS))
log "soaking ${CPA_SOAK_SECONDS}s"
while [ "$(date +%s)" -lt "$deadline" ]; do
  pause 5
  [ "$(job_pid "$NEW_LABEL")" = "$NEW_PID" ] || rollback "$NEW exited or restarted during the soak"
  n=$(models_count "$FRONT" || true)
  [ -n "$n" ] && [ "$n" -gt 0 ] || rollback "front stopped listing models during the soak"
  [ "$(front_upstream)" = "$NEW_PORT" ] || rollback "front upstream changed during the soak"
done

# --- commit ---------------------------------------------------------------------------------------
PHASE=committed
write_atomic "$CPA_STATE_DIR/active" "$NEW"
link_atomic "config-$NEW.yaml" "$CPA_CONFIG_DIR/config.yaml"
link_atomic "$BIN" "$CPA_MAIN_LINK"
log "COMMITTED: $NEW active; config.yaml -> config-$NEW.yaml; $CPA_MAIN_LINK -> $BIN"

# --- retire the old colour -------------------------------------------------------------------------
status=0
OLD_PID=$(job_pid "$OLD_LABEL")
log "retiring $OLD (pid ${OLD_PID:-none}): SIGTERM, drain up to ${CPA_SHUTDOWN_TIMEOUT}s"
t0=$(date +%s)
job_stop "$OLD_LABEL" "$CPA_EXIT_TIMEOUT"
launchctl disable "$DOMAIN/$OLD_LABEL"
log "$OLD exited after $(($(date +%s) - t0))s; $OLD_LABEL booted out and disabled"
port_listening "$OLD_PORT" && { log "WARNING: $OLD_PORT still has a listener"; status=3; }
kv_import_closed "$(colour_kv "$OLD")" "$NEW_PORT" "deploy-$RUN_ID-final-$OLD.db" || { log "WARNING: final KV merge from $OLD failed"; status=3; }
hook "done"
if [ "$status" = 0 ]; then log "DEPLOYED $BIN as $NEW"; else log "DEPLOYED $BIN as $NEW with warnings"; fi
finish
exit "$status"
