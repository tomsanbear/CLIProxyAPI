---
id: refresh-lease
title: Only one proxy process refreshes credentials at a time
status: review
priority: p1
dependencies: []
related: []
scopes: [refresh-lease, routing/conductor, claude/executor, claude/helpers]
shared_scopes: [project/tickets]
paths: []
tags: [zero-downtime]
claimed_from: todo
assignee: opus-lease
lease_expires_at: 1797268227
---
## Goal

Two proxy processes sharing one auth directory (blue/green overlap) never both exchange the same refresh token. Claude OAuth refresh tokens are single-use: a second exchange returns invalid_grant and the account needs a manual reconnect.

## Gap

Every refresh (auto-refresh loop, on-demand after a 401, management force-refresh) goes through `Manager.refreshAuthForRequestAtVersion` (`sdk/cliproxy/auth/conductor_refresh.go`). Its only lock is in-process (`lockRefreshContext`). Upstream guards the cross-process case for Codex alone (`codex.WithFileLock`, plus re-reading the file in `CodexExecutor.refreshLocked`).

## Work

- New package `internal/refreshlease`: `TryAcquire(authDir string)` takes a non-blocking `flock` on `<auth-dir>/.refresh-lease.lock` and holds it until the process exits (the kernel drops it on exit or crash). Idempotent within a process. Not a `.json` name, so the auth watcher ignores it.
- Hook the lease at the manager chokepoint (`refreshAuthForRequestAtVersion`), so it covers every provider: if the lease is held by another process, return an error wrapping `baseauth.ErrRefreshDeferred` (`internal/auth/refresh_deferral.go`), which the manager already retries in 5s without marking the credential failed (`conductor_refresh.go`, `isRefreshDeferred`). Keep the hook to a few lines.
- Never release the lease explicitly: the refreshed token is persisted by the manager after the executor returns, so an early release could let the other process exchange a consumed token.
- In `ClaudeExecutor.Refresh` (`internal/runtime/executor/claude_executor_auth.go`), before exchanging, re-read the credential file; if its `refresh_token` differs from the in-memory one, adopt the token fields from disk and return without an exchange (mirrors Codex `diskRotatedOuter`). Find how to resolve the credential's file path from the existing executor helpers.
- Tests: two lease handles in one test (flock is per open file description) show the second deferring; an injected refresher shows the disk re-read skips the exchange; a deferred refresh leaves the credential's status untouched.

## Acceptance

With two processes on one auth dir, only the lease holder ever calls the token endpoint; the other defers and picks up rotated tokens from disk. With one process, behaviour is unchanged. Full `go test ./...` passes.

## Refs

- Consequence: a new instance cannot refresh until the old one exits (at most the drain time). Tokens refresh about 4h before expiry, so this is harmless.
- Must be deployed (single-instance) before the first blue/green deploy, so both colours hold the lease.
