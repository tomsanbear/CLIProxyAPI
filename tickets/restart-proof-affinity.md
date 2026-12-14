---
id: restart-proof-affinity
title: Keep session bindings across restarts and config reloads
status: review
priority: p1
dependencies: []
related: [quota-aware-binding]
scopes: [routing/affinity]
shared_scopes: [project/tickets, fork/docs]
paths: []
tags: [cache-hit-rate, stickiness, zero-downtime]
claimed_from: todo
assignee: opus-affinity
lease_expires_at: 1797268225
---
## Goal

A proxy restart or a routing config edit leaves every active session on the account it was using.

## Gap

`SessionCache` is memory-only (`sdk/cliproxy/auth/session_cache.go:31`), so every deploy (`launchctl kickstart -k`) drops all bindings. `applyManagerConfig` rebuilds the selector on any routing change (`sdk/cliproxy/service_config.go:264`), which drops them too. Afterwards each live session goes through round-robin again and has a 6-in-7 chance of landing on a cold account.

## Work

Decided 2026-12-14 (zero-downtime plan): persist bindings in the KV store as a read-through behind the in-memory `SessionCache`, following `RememberClaudeThreadAuth` / `ClaudeThreadAuth` in `sdk/cliproxy/session/claude_thread.go`. The KV handoff (`kv-handoff`) then carries bindings from one blue/green instance to the next. Rendezvous hashing and a separate binding file are not needed.

- New file `sdk/cliproxy/auth/session_affinity_persist.go`, with small hooks in `selector.go`. KV key `affinity:v1:<hash(callerScope)>:<hash(sessionID)>` (use `kvstore.HashKeyPart`); value `{auth_id, provider, cache_key, cross_account, bound_at}` serialised with moego JSON; TTL equal to the selector's affinity TTL.
- Write after the cache set in `Pick`'s bind path, only when the cache accepted the binding (the epoch guard can refuse it). Refresh the TTL with `KVExpireBestEffort` where `s.cache.Touch` succeeds in `OnResult`; delete where `CompareAndDelete` runs and in `InvalidateSession`.
- On a cache miss in `explicitAffinityBinding` and the `latestParentAffinityAuth` call sites, look the binding up in KV, seed the cache through the existing alias setter, and retry the lookup. A restored binding must pass the same availability and foreign-owner guards as a fresh one; trace every epoch and alias path in `Pick` to confirm, and rebind normally if the account is unavailable.
- Keep an in-process `invalidatedAt[authID]` set by `InvalidateAuthCount`, `InvalidateAuthUnprotectedCount` and `ForgetAuth`; ignore KV records with an older `bound_at`.
- Because the rebuilt selector restores from KV, a routing config reload keeps bindings without changing `newRoutingSelectorWithExisting`.
- Best-effort throughout: a KV failure must never fail a request; it falls back to today's behaviour.
- Tests: a binding survives a new selector instance over the same KV; an invalidated account's stale record is ignored; a restored binding to an unavailable account rebinds; KV errors do not surface.

## Acceptance

A restart and a routing config edit both leave an active session on the same account; `measure-cache-hit-rate` shows no account change for it. Full `go test ./...` passes.

## Refs

- Live config: `session-affinity-ttl: 1h`, KV store at `<auth-dir>/kv.db`; set `server.kv-store.ttl-refresh-threshold: 0.5` to limit writes.
