#!/usr/bin/env bash
# Render the front proxy's nginx.conf and launchd plist from the templates next to this script.
#
# Usage: render.sh [conf-dir] [prefix] [listen]
#   conf-dir  where nginx.conf, the generated include files and the rendered plist live
#             (default ~/.config/cliproxyapi/front)
#   prefix    nginx prefix for pid, logs and temp files (default ~/.local/share/cliproxyapi/front)
#   listen    nginx listen address (default 127.0.0.1:8317)
#
# Env: FRONT_LABEL  launchd label (default com.tsanterre.cliproxyapi.front)
#      NGINX        nginx binary the plist runs (default /opt/homebrew/bin/nginx)
#
# Writes <conf-dir>/nginx.conf and <conf-dir>/<label>.plist (each through a
# temp file and rename) and creates <prefix>/logs and <prefix>/temp. It does not write the active
# upstream (switch-upstream.sh does), install the plist into ~/Library/LaunchAgents, load it, or
# signal nginx. Prints the rendered nginx.conf path.
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
CONF_DIR=${1:-$HOME/.config/cliproxyapi/front}
PREFIX=${2:-$HOME/.local/share/cliproxyapi/front}
LISTEN=${3:-127.0.0.1:8317}
TEMPLATE_LABEL=com.tsanterre.cliproxyapi.front
LABEL=${FRONT_LABEL:-$TEMPLATE_LABEL}
NGINX=${NGINX:-/opt/homebrew/bin/nginx}

case "$CONF_DIR$PREFIX$LISTEN$LABEL$NGINX" in
  *'|'* | *'&'* | *'\'*) echo "render: paths and listen address must not contain | & or \\" >&2; exit 1 ;;
esac
case "$CONF_DIR:$PREFIX" in
  /*:/*) ;;
  *) echo "render: conf-dir and prefix must be absolute" >&2; exit 1 ;;
esac

mkdir -p "$CONF_DIR" "$PREFIX/logs" "$PREFIX/temp"

render() { # <template> <destination>
  local tmp
  tmp=$(mktemp "$2.XXXXXX")
  sed -e "s|@CONF_DIR@|$CONF_DIR|g" -e "s|@PREFIX@|$PREFIX|g" -e "s|@LISTEN@|$LISTEN|g" \
    -e "s|@LABEL@|$LABEL|g" -e "s|@NGINX@|$NGINX|g" "$1" > "$tmp"
  if grep -q '@[A-Z_]*@' "$tmp"; then
    rm -f "$tmp"
    echo "render: unreplaced placeholder in $1" >&2
    exit 1
  fi
  chmod 0644 "$tmp"
  mv -f "$tmp" "$2"
}

render "$HERE/nginx.conf" "$CONF_DIR/nginx.conf"
render "$HERE/$TEMPLATE_LABEL.plist" "$CONF_DIR/$LABEL.plist"
plutil -lint -s "$CONF_DIR/$LABEL.plist"

echo "$CONF_DIR/nginx.conf"
