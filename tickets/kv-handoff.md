---
id: kv-handoff
title: Hand the KV store from one proxy process to another
status: review
priority: p1
dependencies: [restart-proof-affinity]
related: []
scopes: [kvstore, management/handoff, routing/affinity]
shared_scopes: [project/tickets]
paths: []
tags: [zero-downtime]
claimed_from: todo
assignee: opus-handoff
lease_expires_at: 1797269731
---
## Goal

During a blue/green deploy the new instance starts with the old instance's KV state (Claude Thread owners, cloaked session pins, and the persisted affinity bindings from `restart-proof-affinity`), so a deploy does not scatter sessions or break threads.

## Gap

Each instance needs its own bbolt file: a second opener of `kv.db` waits 5s (`defaultBoltOpenTimeout`, `internal/kvstore/bolt_store.go`), then `kvstore.ConfigureLocal` records `localErr`, `CurrentKVClient` errors, and Claude Thread requests fail with 503 `thread_auth_unavailable` (`sdk/cliproxy/auth/conductor_claude_thread.go`). There is no in-memory fallback in that state.

## Work

- `internal/kvstore/handoff.go`: `ExportTo(path)` writes a consistent hot snapshot with `Tx.WriteTo` to a temp file and renames it; `MergeFrom(path)` opens the other file read-only and copies each key's raw envelope when the key is absent or expired locally, or the source expiry is later. Never copy expired entries.
- Management endpoints under `/v8/management` (not `/v0`, which is deprecated): `POST /v8/management/kv/handoff/export` and `POST /v8/management/kv/handoff/import`, each taking a file name confined to one handoff directory (reject path separators and `..`). New handler file `internal/api/handlers/management/kv_handoff.go`; two route lines in `internal/api/server_management_v8.go`. Management auth as for every v8 route.
- Tests: export/merge round trip with TTL precedence; expired keys skipped; path confinement; merging into a store in use does not block readers for long.

## Acceptance

Exporting from one running store and importing into another makes every unexpired key readable in the second with its remaining TTL. Full `go test ./...` passes.

## Refs

- Because affinity bindings are read through from KV (`restart-proof-affinity`), a merge is visible to the selector at once.
