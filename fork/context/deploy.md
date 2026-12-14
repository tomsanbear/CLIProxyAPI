# Blue/green deploys

Written 2026-12-14 (ticket `bluegreen-deploy`). The proxy runs as two launchd colours, blue and green, behind an nginx front that owns `127.0.0.1:8317`. A deploy starts the new build as the idle colour, hands the KV store over, switches nginx with a graceful reload, and lets the old colour drain. No connection is refused, streams finish on the colour that started them, and sessions keep their account because the affinity bindings travel in the KV handoff.

Scripts live in `fork/deploy/` and are installed with `fork/deploy/install.sh` into `~/.local/share/cliproxyapi/deploy/`, with wrappers `build.sh`, `deploy.sh` and `migrate.sh` at the top of that directory. Every path, port, label, key file and binary they use is an environment variable with the live value as its default (top of `fork/deploy/lib.sh`); the dry run sets them to spare ports and `.dry` labels.

## Layout

| What | Where |
| --- | --- |
| front | launchd `com.tsanterre.cliproxyapi.front`: nginx on 8317, config `~/.config/cliproxyapi/front/`, prefix `~/.local/share/cliproxyapi/front/` |
| colours | launchd `com.tsanterre.cliproxyapi.blue` (8318) and `.green` (8319), plists in `~/Library/LaunchAgents/`; `KeepAlive {SuccessfulExit: false}`, `ExitTimeOut 960`; the idle colour is `launchctl disable`d |
| binaries | `~/.local/share/cliproxyapi/bin/cli-proxy-api-<commit>`; the jobs run `~/.local/bin/cli-proxy-api-<colour>` (links); `~/.local/bin/cli-proxy-api` points at the active binary |
| configs | `~/.config/cliproxyapi/config-blue.yaml`, `config-green.yaml`; `config.yaml` links to the active one, which is the source of truth (panel and management edits land there) |
| state | `~/.local/share/cliproxyapi/state/`: `active` (colour name), `kv-<colour>.db`, `handoff/`, `deploy.lock`, `legacy/` (the pre-migration plist and config) |
| working dirs | `~/.local/share/cliproxyapi/run/<colour>/`, logs in `run/<colour>/logs/`; each colour's Logs page also reads the other colour's and the legacy `~/.local/share/cliproxyapi/logs/` (`observability.logs.extra-log-dirs`) |
| deploy log | `~/.local/share/cliproxyapi/logs/deploy.log`, one timestamped line per step |
| keys | `~/.config/cliproxyapi/client.key` and `management.key` (plaintext; the configs hold the client key and the bcrypt hash) |

A colour's config is the active file with only the instance keys changed: `server.port`, `server.kv-store.path` and `observability.logs.extra-log-dirs`. The shared drain settings, `server.shutdown-timeout: 900` and `server.kv-store.ttl-refresh-threshold: 0.5`, were added once by the migration and travel with the copy.

## Deploying

```sh
~/.local/share/cliproxyapi/scripts/slot-run.sh ~/.local/share/cliproxyapi/build.sh   # prints the binary path
~/.local/share/cliproxyapi/deploy.sh <binary>                                        # detaches; tail -f logs/deploy.log
```

The deploy holds `state/deploy.lock` and, with old = `state/active` and new = the other colour:

1. Preflight, refusing without changing anything: binary is an arm64 Mach-O; the old job runs and lists models; the new job is not loaded and its port is free; `nginx -t` passes and the front reports the old port; no OAuth login is pending on the old colour; the front is not bypassed.
2. Render the new colour's config from the old one, delete its stale KV file, point its link at the binary (copied into `bin/` if needed).
3. Bootstrap the new job, wait until `/v1/models` lists models, KV handoff old to new.
4. Readiness on the new port: one non-streaming and one streaming `/v1/messages` (`CPA_READY_MODEL`, default Haiku 4.5).
5. Second KV handoff. If the old config file changed during the overlap (a panel edit), re-render the new one; the new colour reloads it.
6. `nginx/switch-upstream.sh <new port>`: writes the include files, runs `nginx -t`, reloads, and waits until `/__front/upstream` reports the new port. Old nginx workers keep their in-flight streams on the old colour.
7. Probe through the front (models and one message), then soak for 30s, checking the new job and the front every 5s.
8. Commit: `state/active`, the `config.yaml` link, the `cli-proxy-api` link.
9. Retire the old colour: `launchctl kill SIGTERM`; its listener closes at once and in-flight requests drain for up to 900s; the drained exit is status 0, which `KeepAlive {SuccessfulExit: false}` does not respawn; then `launchctl bootout` and `launchctl disable`. Not `bootout` first: measured on this machine (macOS 27.3), `bootout` SIGKILLs the process 60s after its SIGTERM whatever `ExitTimeOut` says, which cut a 120s stream in an early dry run.
10. Merge the old colour's closed KV file into the new one, so bindings made during the drain survive.

The new colour cannot refresh OAuth tokens until the old one exits (`refresh-lease`); tokens refresh hours before expiry, so this is harmless.

### Rollback

| Failure in | What happens |
| --- | --- |
| preflight | refused, nothing changed |
| render, bootstrap, model listing, KV handoff, readiness, config re-render | new job stopped (SIGTERM, exit, bootout) and disabled, its link restored; the old colour never stopped serving |
| `nginx -t` or the reload confirmation in the switch | `switch-upstream.sh` restores the include files (and reloads back if it had reloaded); then as above |
| probe through the front or the soak | front switched back to the old port; the new colour stopped gracefully (drain); its KV file merged back into the old colour |
| after the commit | not rolled back: deploy the previous binary (it is still in `bin/`) |

A deploy interrupted by a signal before the commit rolls back the same way. If a deploy dies without its trap (machine reboot), `deploy.lock` is taken over once its pid is gone; check `launchctl list | grep cliproxyapi` and boot out a stray new colour by hand.

### Pending OAuth logins

Login sessions live in the process that started them and cannot be listed. A deploy refuses when the old colour listens on a port besides its own (the panel's callback forwarder: Claude 54545, Codex 1455, Antigravity 51121, Google Ultra 8787) or when its log shows a `/v8/management/oauth/` request in the last 300s (`CPA_OAUTH_QUIET_SECONDS`), which also covers device-code logins. Finish or cancel the login, wait five minutes, deploy.

## Migration from the single job

`migrate.sh [binary]` (detached; defaults to the binary the legacy job runs) replaces `com.tsanterre.cliproxyapi`:

1. Preflight, then set the legacy process's `server.shutdown-timeout` to 900 through its management API and wait for its reload (it was 0, which closes streams at once on SIGTERM).
2. Render `config-blue.yaml` (adds the shared drain settings) and `config-green.yaml`, both plists, the front config pointing at 8318; disable green.
3. Start blue on 8318 beside the legacy job, KV handoff (the legacy snapshot is copied from `auth/handoff/` to `state/handoff/`), readiness on blue.
4. Rehearse: nginx from the same template on 8320 in front of blue (models, message, stream), then quit it. Second KV handoff, re-render if `config.yaml` changed.
5. Cutover: point `~/.local/bin/cli-proxy-api` (the legacy job's program) at `parked.sh`, bootstrap the front job, and once nginx has logged its first failed bind of 8317 (nginx retries the bind every 500ms, five times) SIGTERM the legacy process 150ms before nginx's next try, timed from the error log's modification time. The legacy listener closes at once while its streams keep draining, and nginx binds on that try, so 8317 refuses connections for roughly the 150ms lead (500ms more if the listener closes late); the launchd spawn and nginx start-up happen while the legacy proxy still serves. A connection still in the legacy listener's accept queue when it closes is reset; API clients retry both. The window is logged (`cutover: ... refused window <= Nms`).
6. Commit `state/active = blue`; wait for the legacy process to exit, boot the legacy job out (the respawned `parked.sh` only sleeps; `bootout` would have SIGKILLed the drain after the legacy `ExitTimeOut` of 30s, and `launchctl disable` does not stop a loaded `KeepAlive` job from respawning), move its plist and `config.yaml` to `state/legacy/`, make `config.yaml` a link to `config-blue.yaml`, and merge the legacy `auth/kv.db` into blue.

Rollback before the SIGTERM undoes everything (blue stopped, rendered files and plists removed, the front job booted out, the legacy program link and drain setting restored) while the legacy job keeps serving; that includes a front that cannot start. If the front does not serve, or a request through it fails, within 15s after the SIGTERM, the fallback rewrites `config-blue.yaml` to listen on 8317, restarts blue, writes `state/front-bypassed` and exits 2; `deploy.sh` refuses until the front is fixed. To leave the fallback without an outage, repeat the cutover with green: fix the front config; render `config-green.yaml` from `config-blue.yaml` with port 8319 (`yq`); `launchctl enable` and bootstrap green; `FRONT_CONF_DIR=... nginx/switch-upstream.sh 8319` (nginx is not running, so it only writes and tests the include files); `launchctl kill SIGTERM` blue (its 8317 listener closes, its streams drain); bootstrap the front plist; write `green` to `state/active`, point `config.yaml` at `config-green.yaml`, delete `state/front-bypassed`; once blue has exited, set its port back to 8318, boot it out and disable it. To return to the legacy job instead: boot out blue and the front, move `state/legacy/config.yaml` and the plist back, point `~/.local/bin/cli-proxy-api` at the binary, `launchctl bootstrap` the plist, delete `state/active`.

## Dry run

`fork/deploy/dryrun/dryrun.sh` runs all of the above on 8327 (front), 8328/8329 (colours) and 8330 (a fake OpenAI-compatible provider with two dummy keys) under `com.tsanterre.cliproxyapi.dry.*` labels, with an empty auth dir and dummy keys, and checks: the migration and a deploy with a 120s stream and a request every 100ms (no failures, sessions on the same key), a routing edit through the management API, and each rollback row above. Results land in `~/.local/share/cliproxyapi/dry/bluegreen-*/results/summary.txt`.

## build.txt

After the migration, `~/.local/share/cliproxyapi/build.txt` should record, besides source, commit and toolchain: the active colour and its binary (`state/active`, `bin/cli-proxy-api-<commit>`) and the previous colour's binary for a redeploy back; that deploys run `deploy.sh <binary>` (blue/green, log `logs/deploy.log`) and builds `build.sh` (installed from `fork/deploy/` by `install.sh`, with the installed commit); the layout pointer to this file; and the date and run id of the migration. Drop the lines about the old `deploy.sh` (`kickstart -k`, single job).
