---
id: drain-timeout-uncapped
title: Let server.shutdown-timeout drain longer than 30 seconds
status: review
priority: p1
dependencies: []
related: []
scopes: [lifecycle]
shared_scopes: [project/tickets]
paths: []
tags: [zero-downtime]
claimed_from: todo
assignee: opus-drain
lease_expires_at: 1797268226
---
## Goal

After SIGTERM the proxy lets in-flight requests, including long streaming replies, finish for up to `server.shutdown-timeout` seconds, however long that is.

## Gap

`Service.Run` defers `Shutdown` with a fixed 30s context (`sdk/cliproxy/service_lifecycle.go`, the `defer func()` after `usage.StartDefault`), and `Shutdown` passes it to `s.server.Stop(ctx)`, which derives its drain context from it (`internal/api/server.go` `Stop`, `context.WithTimeout(ctx, drainTimeout)`). The drain is therefore capped at 30s whatever the config says. The live config also leaves `shutdown-timeout` at 0 (no drain), and today's `deploy.sh` uses `launchctl kickstart -k`, which SIGKILLs (launchd shows last exit status 9).

## Work

- In the `Run` defer, size the shutdown context as 30s plus `cfg.ShutdownTimeoutSeconds` (read the current config; 0 keeps today's behaviour). `Server.Stop` already bounds the drain itself.
- Keep the change to that one call site so it survives upstream rebases; no new config key.
- Test beside the existing shutdown tests that a drain longer than 30s is not cut at 30s, without wall-clock sleeps (inject the budget or scale it down; see AGENTS.md on timers).

## Acceptance

A streaming request still in flight 45s after SIGTERM completes when `shutdown-timeout` is 60. Full `go test ./...` passes.

## Refs

- Fork only; not proposed upstream (owner's decision, 2026-12-14).
- Order matters inside `Shutdown`: `runCancel()` and watcher/catalog stops run before `server.Stop`. Confirm in the test that cancelling the run context does not abort in-flight upstream requests; if it does, record it here, since the blue/green drain depends on it.
