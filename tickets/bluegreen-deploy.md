---
id: bluegreen-deploy
title: "Blue/green deploy: two proxy colours behind nginx"
status: in-progress
priority: p1
dependencies: [drain-timeout-uncapped, refresh-lease, restart-proof-affinity, kv-handoff, bluegreen-front-proxy, bluegreen-merged-logs]
related: []
scopes: [fork/deploy, fork/docs]
shared_scopes: [project/tickets]
paths: []
tags: [zero-downtime]
claimed_from: todo
assignee: opus-deploy
lease_expires_at: 1797270664
---
## Goal

A deploy upgrades the proxy with no refused connections beyond a client retry, no streaming reply cut off, and every session staying on its account.

## Work

- Move `~/.local/share/cliproxyapi/build.sh` and a new `deploy.sh` into `fork/deploy/` (installed to `~/.local/share/cliproxyapi/`).
- Config: `~/.config/cliproxyapi/config-blue.yaml` and `config-green.yaml` in the existing directory (so the panel's `static/` is shared); the active colour's file is the source of truth and `config.yaml` is a symlink to it. A deploy copies the active file and sets only the instance keys with `yq`: `server.port` (8318 / 8319), `server.kv-store.path` (`~/.local/share/cliproxyapi/state/kv-<colour>.db`), and the extra log directory from `bluegreen-merged-logs`. Shared settings added once: `server.shutdown-timeout: 900`, `server.kv-store.ttl-refresh-threshold: 0.5`. Re-render the idle file just before the switch if the active file changed during the overlap.
- launchd: `com.tsanterre.cliproxyapi.blue` / `.green`, running `~/.local/bin/cli-proxy-api-<colour>` (symlink to the binary) with WorkingDirectory `~/.local/share/cliproxyapi/run/<colour>`, `KeepAlive = {SuccessfulExit: false}`, `ExitTimeOut 960`; the idle colour is `launchctl disable`d. Verify `bootout`/`ExitTimeOut` behaviour on dry-run labels first.
- `deploy.sh` (run detached, lock dir, `state/active`), each step rolling back on failure: preflight (idle port free, idle job not loaded, `nginx -t` clean, no pending OAuth login, binary executable); render idle config, delete stale idle KV, point the colour symlink; bootstrap the new colour; KV export from old and import into new; readiness on the new port (`/v1/models` lists models, one non-streaming and one streaming `/v1/messages`); second KV handoff; switch nginx upstream, `nginx -t`, reload, confirm `/__front/upstream` and a real request through 8317; 30s soak; commit state and the `config.yaml` symlink; SIGTERM the old colour, wait for exit up to 960s, bootout and disable; merge the old colour's closed KV file.
- Dry run end to end on ports 8327 / 8328 / 8329 with `.dry` labels, an EMPTY auth dir and a local slow-SSE OpenAI-compatible provider: a 120s stream survives a deploy; a request every 100ms sees no failure across the switch; a session stays on the same key across a deploy and a routing config edit; every rollback row fires when its failure is injected.
- Migration from the single launchd job: start blue on 8318 beside the live proxy and hand KV over; rehearse nginx on 8320; SIGTERM the legacy job (its listener closes at once while its streams drain), switch nginx to listen on 8317 and retry the reload until it binds; bootout and remove the legacy plist. Fallback if nginx will not serve: render blue on 8317 and restart it.
- Update `FORK.md` / `fork/context/` and `~/.local/share/cliproxyapi/build.txt` with the new layout and procedure.

## Acceptance

The dry run passes, the migration completes on the live machine, and a real deploy through the new script shows no failed request and no session moving account in the logs.
