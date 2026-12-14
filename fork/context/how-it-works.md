# How the proxy works

Written 2026-11-08 against commit `511ede8b` (upstream v8.0.53); refreshed 2026-11-18 against upstream v8.0.77 (`a5e8f69e`). Covers the path our Claude Code traffic takes: `POST /v1/messages` to Claude OAuth accounts.

## Request path

1. Gin routes `/v1/messages` and `/v1/messages/count_tokens` through the access-key middleware (`internal/api/server_middleware.go:504`) to `ClaudeMessages` (`sdk/api/handlers/claude/code_handlers.go:74`). The body is passed on as received.
2. The base handler builds the executor request and forwards the client's headers in `opts.Headers` (`sdk/api/handlers/handlers_execution.go:40`).
3. The conductor loop (`sdk/cliproxy/auth/conductor_execution.go:902`, streaming `:1349`) asks the selector for an account, refreshes its token if needed, and calls the executor. On a credential failure it moves to the next untried account in the same round.
4. The Claude executor (`internal/runtime/executor/claude_executor_execute.go`, `claude_executor_stream.go`) prepares the body and headers and sends them to `https://api.anthropic.com/v1/messages?beta=true` over a uTLS client. The default transport keeps no idle connections (`helps/utls_client.go:385`), so every OAuth request dials a new connection; TLS session tickets are still cached, and `connection-pool` applies only to API keys. Claude-to-Claude has no translation step.
5. Streaming events are relayed as received, with aliased tool names mapped back (`code_handlers.go:225-559`). Upstream response headers are dropped unless `passthrough-headers` is on. If the stream ends without `message_stop` or an error event, the proxy writes a 502 error event.

## Session affinity

- Session identity comes from `X-Claude-Code-Session-Id`, or `metadata.user_id.session_id`. Subagents are identified by `X-Claude-Code-Agent-Id` and `X-Claude-Code-Parent-Agent-Id` (`sdk/cliproxy/session/info.go:174`).
- `SessionAffinitySelector.Pick` (`sdk/cliproxy/auth/selector.go:1625`) keys bindings as `provider::session::model`. A bound, available account is reused. Otherwise the round-robin selector picks one and the session is bound to it.
- Subagents with no binding of their own inherit the parent's account when `session-affinity-subagents` is true.
- Bindings live in memory (`sdk/cliproxy/auth/session_cache.go`): at most 65,536 entries, with a 1h TTL that resets on each use. Each explicit-session binding is also written to the local bbolt KV store (`server.kv-store`, default `<auth-dir>/kv.db`) under `affinity:v1:` (`sdk/cliproxy/auth/session_affinity_persist.go`), so after a restart, or after a change to the routing strategy or any `session-affinity*` key rebuilds the selector, a cache miss restores the binding from KV and the normal availability checks apply to it. A binding released by a failure, by `InvalidateAuth` or by session invalidation is not restored. LCP (prefix-matched) bindings are still memory-only. The KV store also holds Claude Thread owners and cloaked session date pins.
- `session-affinity-rebind-on` decides what a failure does to a binding. `any` (our current setting, the default) moves the session to the failover account. `quota` fails over for that request only on transient errors and keeps the binding; it moves the binding only on 429, 401-403, 404 or invalid_grant. `never` never fails over a bound session: the request and its retry rounds stay on the bound account, and the client gets 503 `session_auth_retry` while that account is transiently unavailable (transport errors included), or 429 `session_auth_unavailable` (or the upstream error) when quota or auth blocks it (`sdk/cliproxy/auth/conductor_execution.go:208-246`).
- Claude Thread continuations (a body with `thread.previous_message_id`) are pinned to the account that produced that message, ahead of normal selection (`sdk/cliproxy/auth/conductor_claude_thread.go:20`). Owners are kept for 24h in memory and in the KV store, so they survive a restart (`sdk/cliproxy/session/claude_thread.go`). If the owner is in cooldown or blocked by quota or auth, the proxy returns 404 `thread_not_found` so the client replays with a new thread; transient errors pass through unchanged.
- Explicit session ids win over the prefix-matching (LCP) matcher, so the LCP code is not used for Claude Code traffic.

## Native passthrough versus cloaking

`helps.DetectClaudeCodeRequest` (`internal/runtime/executor/helps/claude_client_detection.go:168`) confirms a native Claude Code request when all of these hold:
- `X-App: cli` or `cli-bg`;
- a `claude-cli/2.1.x (external, <entrypoint>[, name/version…])` user agent whose entrypoint is `cli`, `sdk-cli`, `sdk-ts` or `claude-vscode`, with a patch at or above the fingerprint baseline (2.1.321 by default, overridable with `upstream.claude.header-defaults.user-agent`), so 2.1.320 and older are cloaked;
- the `claude-code-20250219` beta;
- a valid `metadata.user_id`.

What the proxy does with a confirmed native request:
- It keeps the client's headers, betas, system prompt and cache breakpoints.
- It replaces the identity. `metadata.user_id` becomes `{device_id, account_uuid, session_id}`, where the device id is random per account and stored in the account's auth file, and the OAuth bearer token replaces the client's key.

Any other request is cloaked, to look like Claude Code:
- the Claude Code system prompt is injected and the caller's system prompt moves into the first user message;
- tools are renamed to `mcp__…` aliases;
- fixed user agent and stainless headers are used, with a synthesised beta list;
- the proxy places its own cache breakpoints with a 1h TTL;
- `context_management` and `diagnostics` are added to the body.

Most of this lives in `claude_executor_cloaking.go` and `claude_executor_request.go:1190-1676`.

## What the proxy changes on native requests

All of these are deterministic, so they don't break the cache prefix from one turn to the next on their own. Two exceptions are tracked in ticket `stable-thinking-config`.

- Sets `model` to the upstream name and normalises `tool_choice` and thinking config.
- Sanitises history (`claude_executor.go:91`): drops thinking blocks with empty or foreign signatures, strips non-Anthropic fields from `tool_use`, and rewrites non-portable tool ids.
- Drops `web_search_result_location` citations when a `web_search_tool_result` arrives with empty content (`helps/claude_web_search_results.go:118`). The per-session refill of empty results runs only when `client.codex.web-search-result-cache` is on and the source format is OpenAI Responses (`claude_executor.go:501`), so it never touches native Claude Code traffic.
- Caps `cache_control` at 4 breakpoints; Claude Code sends no more than 4, so this does nothing for native traffic.
- Adds `thinking.block_binding.prefix_mismatch_behavior: drop_block` once the history holds a signed thinking block (`claude_executor_request.go:434`), for Opus 5.5, Sonnet 5.5, Haiku 5.5, Fable 5.1 and Fable 5.2.
- Fills the `cch` hash in the billing block and signs the body (`claude_signing.go:314`). Real Claude Code sends the same block, and Anthropic strips it before caching.
- Appends the `oauth` and `extended-cache-ttl` betas.
- When a tool's `input_schema` has a property name outside `^[a-zA-Z0-9_.-]{1,64}$`, replaces that schema with an open object and embeds the original in the tool description (`helps/claude_tool_property_names.go:121`); Anthropic would otherwise reject the request.
- For bodies that carry `thread`, reuses the Anthropic-Beta set of the thread's earlier successful turn (`claude_executor.go:402`).
- Applies configured `payload` rules last, after every built-in edit; we configure none.

## Errors and failover

- Upstream errors are classified in `claude_executor_request.go:889` and `sdk/cliproxy/auth/conductor_cooldown.go:1552`.
  - An account-wide 429 (unified 5h or 7d window rejected) cools every model on the account until the reset.
  - 5xx errors cool the model for `retry-after`, or 1 minute without it.
  - 401-403 cool the account for 30 minutes.
- Transport errors such as DNS failures or refused connections are classed as transient and cool nothing. Within one request the conductor still skips accounts it has already tried, which is how a local network outage walks a session across accounts under `any` (and walks the request, but not the binding, under `quota`) (ticket `failover-keeps-session-binding`). Under `never` the request stays on the bound account and the client gets 503 `session_auth_retry`.
- `request-retry: 3` allows up to three more rounds. A round restarts only for 403, 408, 429, 500, 502, 503, 504 or a transient transport error (`sdk/cliproxy/auth/conductor_selection.go:1951-1971`), and only if an account is available at once or recovers within `max-retry-interval`. Under `never`, retry rounds only retry the bound account.
- OAuth tokens refresh up to 4h before they expire. Refresh tokens are single-use.
