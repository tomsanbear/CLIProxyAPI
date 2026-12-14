#!/usr/bin/env bash
# Build cli-proxy-api from a CLIProxyAPI checkout with the Go release that upstream pins in go.mod
# (the toolchain its CI and releases use).
#
# Why this exists: go.mod's `go` line is only a minimum. A newer local Go (Homebrew 1.27.x) builds
# with itself and fails upstream tests, and the stale /usr/local/go is amd64, so its auto-downloaded
# toolchain builds for Rosetta.
#
# Usage: build.sh [repo-dir] [output-dir]
#   repo-dir    default ~/workspace/github.com/router-for-me/CLIProxyAPI
#   output-dir  default /tmp/cpa-build
# Env: GO  native arm64 Go used only to fetch and run the pinned toolchain (default /opt/homebrew/bin/go)
# Prints the path of the built binary (<output-dir>/cli-proxy-api-<commit>) on success.
# Does not install, deploy or restart anything. Run it through the slot runner
# (~/.local/share/cliproxyapi/scripts/slot-run.sh) when other builds may be running.
set -euo pipefail

REPO=${1:-$HOME/workspace/github.com/router-for-me/CLIProxyAPI}
OUT=${2:-/tmp/cpa-build}
GO=${GO:-/opt/homebrew/bin/go}

PINNED=$(awk '$1 == "go" { print $2; exit }' "$REPO/go.mod")
[ -n "$PINNED" ] || { echo "no go directive in $REPO/go.mod" >&2; exit 1; }
export GOTOOLCHAIN="go$PINNED"

COMMIT=$(git -C "$REPO" rev-parse --short=8 HEAD)
VERSION=$(git -C "$REPO" describe --tags --abbrev=0 HEAD)
BIN="$OUT/cli-proxy-api-$COMMIT"
mkdir -p "$OUT"

(cd "$REPO" && "$GO" build -buildvcs=false \
  -ldflags="-s -w -X main.Version=$VERSION -X main.Commit=$COMMIT -X main.BuildDate=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -o "$BIN" ./cmd/server)

# Refuse a binary that did not come from the pinned toolchain or is not native.
BUILT_GO=$("$GO" version "$BIN" | awk '{ print $2 }')
[ "$BUILT_GO" = "go$PINNED" ] || { echo "built with $BUILT_GO, expected go$PINNED" >&2; exit 1; }
grep -q 'arm64' <<< "$(file "$BIN")" || { echo "not an arm64 binary: $BIN" >&2; exit 1; }

echo "$BIN"
