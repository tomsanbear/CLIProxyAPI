#!/usr/bin/env bash
# Install the deploy scripts from this checkout into the proxy's data dir:
#   $CPA_HOME/deploy/                  lib.sh, deploy.sh, migrate.sh, build.sh, parked.sh,
#                                      colour.plist.template, nginx/ (render.sh, switch-upstream.sh, templates)
#   $CPA_HOME/{build,deploy,migrate}.sh  thin wrappers that exec the installed copies
# Existing top-level build.sh and deploy.sh that are not wrappers yet are kept once as
# <name>.pre-bluegreen. Nothing is started, stopped or reconfigured.
#
# Usage: install.sh
# Env: CPA_HOME (default ~/.local/share/cliproxyapi)
set -euo pipefail

SRC=$(cd "$(dirname "$0")" && pwd)
CPA_HOME=${CPA_HOME:-$HOME/.local/share/cliproxyapi}
DEST=$CPA_HOME/deploy
MARK="# blue/green deploy wrapper (fork/deploy/install.sh)"

LOCK_PID=$(cat "${CPA_STATE_DIR:-$CPA_HOME/state}/deploy.lock/pid" 2> /dev/null || true)
if [ -n "$LOCK_PID" ] && kill -0 "$LOCK_PID" 2> /dev/null; then
  echo "a deploy or migration is running (pid $LOCK_PID); install after it finishes" >&2
  exit 1
fi
mkdir -p "$CPA_HOME"
STAGE=$(mktemp -d "$CPA_HOME/.deploy-install.XXXXXX")
trap 'rm -rf "$STAGE"' EXIT
for f in lib.sh deploy.sh migrate.sh build.sh parked.sh colour.plist.template; do
  cp -p "$SRC/$f" "$STAGE/$f"
done
mkdir -p "$STAGE/nginx"
for f in render.sh switch-upstream.sh nginx.conf com.tsanterre.cliproxyapi.front.plist; do
  cp -p "$SRC/nginx/$f" "$STAGE/nginx/$f"
done
chmod 0755 "$STAGE"/*.sh "$STAGE"/nginx/*.sh
rm -rf "$DEST.old"
if [ -d "$DEST" ]; then mv "$DEST" "$DEST.old"; fi
mv "$STAGE" "$DEST"
rm -rf "$DEST.old"

for name in build deploy migrate; do
  target=$CPA_HOME/$name.sh
  if [ -f "$target" ] && ! grep -qF "$MARK" "$target" && [ ! -e "$target.pre-bluegreen" ]; then
    mv "$target" "$target.pre-bluegreen"
  fi
  tmp=$(mktemp "$target.XXXXXX")
  printf '#!/usr/bin/env bash\n%s\nexec "%s/%s.sh" "$@"\n' "$MARK" "$DEST" "$name" > "$tmp"
  chmod 0755 "$tmp"
  mv -f "$tmp" "$target"
done
echo "installed $DEST ($(git -C "$SRC" rev-parse --short=8 HEAD 2> /dev/null || echo unknown)); wrappers: $CPA_HOME/{build,deploy,migrate}.sh"
