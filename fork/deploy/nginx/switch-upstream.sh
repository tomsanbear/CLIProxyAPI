#!/usr/bin/env bash
# Point the front proxy at a proxy colour's port: atomically write the generated include files,
# check the config with `nginx -t`, and gracefully reload nginx. In-flight requests (long SSE
# streams included) finish on the old upstream inside the old worker; new requests go to the new one.
#
# Usage: switch-upstream.sh <port>
# Env:
#   FRONT_CONF_DIR  directory with nginx.conf and the include files (default ~/.config/cliproxyapi/front)
#   FRONT_PREFIX    nginx prefix for pid and logs (default ~/.local/share/cliproxyapi/front)
#   FRONT_LISTEN    address nginx listens on, used to confirm the switch (default 127.0.0.1:8317)
#   NGINX           nginx binary (default /opt/homebrew/bin/nginx)
#
# If `nginx -t` fails, the previous include files are restored and nginx is not signalled.
# If nginx is not running, the files are written and tested but nothing is reloaded (first install).
# If nginx is running, the script waits up to 10s until the previous worker generation has stopped
# accepting and /__front/upstream reports the new port; when that does not happen, the previous
# files are restored and nginx reloaded again.
# Exit 0 on success, 1 on failure (with the reason on stderr).
set -euo pipefail

CONF_DIR=${FRONT_CONF_DIR:-$HOME/.config/cliproxyapi/front}
PREFIX=${FRONT_PREFIX:-$HOME/.local/share/cliproxyapi/front}
LISTEN=${FRONT_LISTEN:-127.0.0.1:8317}
NGINX=${NGINX:-/opt/homebrew/bin/nginx}
export -n NGINX # nginx reads $NGINX itself (sockets inherited on a binary upgrade) and warns on a path
CONF=$CONF_DIR/nginx.conf
PIDFILE=$PREFIX/nginx.pid
FILES="active-upstream.conf active-port.conf"

log() { echo "$(date -u +%FT%TZ) switch-upstream: $*" >&2; }

PORT=${1:-}
case "$PORT" in
  '' | *[!0-9]*) log "usage: switch-upstream.sh <port>"; exit 1 ;;
esac
if [ "$PORT" -lt 1 ] || [ "$PORT" -gt 65535 ]; then log "port out of range: $PORT"; exit 1; fi
[ -f "$CONF" ] || { log "missing $CONF (run render.sh first)"; exit 1; }

# One switch at a time: re-exec under an exclusive lock on the conf dir.
if [ -z "${FRONT_SWITCH_LOCKED:-}" ]; then
  FRONT_SWITCH_LOCKED=1 exec lockf -k -t 30 "$CONF_DIR/.switch.lock" "$0" "$@"
fi

nginx_cmd() { "$NGINX" -c "$CONF" -p "$PREFIX" -e "$PREFIX/logs/error.log" "$@"; }

running_pid() {
  local pid
  [ -s "$PIDFILE" ] || return 1
  pid=$(cat "$PIDFILE")
  kill -0 "$pid" 2>/dev/null || return 1
  echo "$pid"
}

# Keep the current files as *.prev so a failed check can put them back.
for f in $FILES; do
  rm -f "$CONF_DIR/$f.prev"
  if [ -f "$CONF_DIR/$f" ]; then cp -p "$CONF_DIR/$f" "$CONF_DIR/$f.prev"; fi
done

restore() {
  local f
  for f in $FILES; do
    if [ -f "$CONF_DIR/$f.prev" ]; then
      mv -f "$CONF_DIR/$f.prev" "$CONF_DIR/$f"
    else
      rm -f "$CONF_DIR/$f"
    fi
  done
}

write_atomic() { # <file> <content>
  local tmp
  tmp=$(mktemp "$CONF_DIR/.$1.XXXXXX")
  printf '%s\n' "$2" > "$tmp"
  chmod 0644 "$tmp"
  mv -f "$tmp" "$CONF_DIR/$1"
}

write_atomic active-upstream.conf "upstream cliproxy { server 127.0.0.1:$PORT; keepalive 16; }"
write_atomic active-port.conf "return 200 \"$PORT\\n\";"

if ! out=$(nginx_cmd -t 2>&1); then
  restore
  log "nginx -t failed for port $PORT; include files restored"
  echo "$out" >&2
  exit 1
fi

if ! pid=$(running_pid); then
  log "nginx is not running; include files now point at $PORT (no reload)"
  exit 0
fi

probe() { curl -s --max-time 2 "http://$LISTEN/__front/upstream" 2>/dev/null | tr -d '[:space:]'; }

# Until the master signals them, the previous generation's workers still accept new connections
# beside the new ones. An old worker that took the signal is gone (idle) or renamed itself
# "worker process is shutting down" in the same step that closed its listening socket.
old_workers_accepting() {
  local w cmd
  for w in $OLD_WORKERS; do
    cmd=$(ps -o command= -p "$w" 2>/dev/null || true)
    case "$cmd" in *'worker process'*) ;; *) continue ;; esac
    case "$cmd" in *'shutting down'*) ;; *) return 0 ;; esac
  done
  return 1
}

confirm() { # <port>: wait up to 10s until only new workers accept and they report that port
  local _
  for _ in $(seq 1 50); do
    if ! old_workers_accepting && [ "$(probe)" = "$1" ]; then return 0; fi
    sleep 0.2
  done
  return 1
}

OLD_WORKERS=$(pgrep -P "$pid" || true)
nginx_cmd -s reload
if confirm "$PORT"; then
  log "nginx (pid $pid) now forwards to 127.0.0.1:$PORT"
  exit 0
fi

log "probe did not report $PORT after reload (got '$(probe)'); restoring previous upstream"
restore
if [ -f "$CONF_DIR/active-upstream.conf" ] && nginx_cmd -t >/dev/null 2>&1; then
  OLD_WORKERS=$(pgrep -P "$pid" || true)
  nginx_cmd -s reload
fi
exit 1
