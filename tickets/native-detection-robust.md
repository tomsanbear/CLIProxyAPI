---
id: native-detection-robust
title: Make native Claude Code detection robust to client updates
status: todo
priority: p2
dependencies: []
related: []
scopes: [claude/helpers]
shared_scopes: [project/tickets]
paths: []
tags: [cache-hit-rate, invisibility]
---
## Goal

Every genuine Claude Code request is passed through natively, including future versions, and a failed detection is logged.

## Gap

A genuine request that fails detection is silently cloaked: system prompt layout, betas and cache breakpoints change, so the cache prefix changes and the request no longer matches what Claude Code sent.

- ~~The native user-agent pattern allows only an optional `agent-sdk/x.y.z` suffix.~~ Fixed upstream in v8.0.77: a parser (`helps/claude_code_user_agent.go:15-77`) accepts any well-formed `name/value` suffix (542a525f, 59304330).
- The version gate (`helps/claude_device_profile.go:218-222`) needs the same major.minor as the 2.1.321 baseline with patch 321 or later, so any 2.2.x fails and 2.1.320 and older are cloaked. Upstream tests (`claude_client_detection_test.go:96-101`, `:413`) assert 2.2.0 is rejected.
- The haiku-4-5 helper/probe path (`claude_client_detection.go:476` → `meetsClaudeDeviceProfileBaseline`, `claude_device_profile.go:270-280`) requires an exact 2.1.321/0.128.0/v26.12.1 match, contradicting its own comment, so newer clients' quota probes are cloaked.
- Detection also requires the `claude-code-20250219` beta, which the binary gates behind `CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS` (not traced; our env doesn't set it).
- Nothing logs a `claude-cli/` request that fails detection.

## Work

1. ~~Accept any well-formed set of user-agent suffixes.~~ Done upstream (542a525f, 59304330); add a test for a `client-app/` suffix.
2. Replace the major.minor pin with a lower bound, and make the helper/probe gate a lower bound too.
3. Log a rate-limited warning naming the failed check when a `claude-cli/` request is cloaked.
4. ~~Refresh the cloaking baseline profile: user agent, stainless package 0.128.0, runtime version.~~ Done upstream (b4e7dbd2): `claude-cli/2.1.321`, 0.128.0, v26.12.1.

## Acceptance

Tests pass detection for 2.1.321+ user agents with each suffix (including `client-app/`), for a 2.2.0 user agent, and for a newer-version haiku-4-5 probe. A failed detection produces one warning naming the check.

## Refs

- fork/context/docs-audit-2026-11-08.md (Claude Code binary findings)
