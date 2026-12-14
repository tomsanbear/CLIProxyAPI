---
id: bluegreen-merged-logs
title: Logs view reads both blue and green instances' log folders
status: review
priority: p2
dependencies: []
related: []
scopes: [management/logs, config]
shared_scopes: [project/tickets]
paths: []
tags: [zero-downtime]
claimed_from: todo
assignee: opus-logs
lease_expires_at: 1797268226
---
## Goal

The panel's Logs page shows the proxy's log lines across deploys, even though blue and green each write their own log folder (two processes cannot share one `main.log` and its rotation).

## Gap

`GET /v8/management/observability/logs` (`internal/api/handlers/management/logs.go`, `GetLogs`) reads only `h.logDirectory()`. Logs land in `<working dir>/logs`, which will be `~/.local/share/cliproxyapi/run/<colour>/logs`.

## Work

- Add an optional config list of extra, read-only log directories (for example `observability.logs.extra-log-dirs`), set by the deploy script to the other colour's folder.
- `GetLogs` merges lines from the own and extra directories in timestamp order and keeps the existing cursor/limit semantics working across both (design the cursor so it stays stable when one directory rotates). Deleting logs (`DeleteLogs`) and the error/request log endpoints keep acting on the own directory only.
- Keep the change additive and small so it survives upstream rebases.
- Tests in `logs_test.go`: interleaved lines from two directories come back in order; paging with the cursor neither skips nor repeats lines; a missing extra directory is ignored.

## Acceptance

After a blue/green deploy the Logs page shows lines from before and after the switch in order. Full `go test ./...` passes.
