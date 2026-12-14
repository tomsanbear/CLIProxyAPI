---
id: bluegreen-front-proxy
title: nginx front proxy on 127.0.0.1:8317
status: in-progress
priority: p1
dependencies: []
related: []
scopes: [fork/deploy]
shared_scopes: [project/tickets]
paths: []
tags: [zero-downtime]
claimed_from: todo
assignee: opus-front
lease_expires_at: 1797268227
---
## Goal

nginx owns `127.0.0.1:8317` and forwards to whichever proxy colour is active, passing streaming replies, WebSockets, large bodies and the management panel through unchanged, and switching colour with a graceful `nginx -s reload`.

## Work

- `fork/deploy/nginx/nginx.conf` (templated paths), installed to `~/.config/cliproxyapi/front/`, prefix `~/.local/share/cliproxyapi/front/` for pid and logs. Settings: `worker_processes 1`; `worker_shutdown_timeout` just above the proxy drain; `proxy_http_version 1.1`; `proxy_buffering off`; `proxy_request_buffering off`; `client_max_body_size 0`; `underscores_in_headers on`; `ignore_invalid_headers off`; WebSocket `Upgrade`/`Connection` mapping; `proxy_set_header Host $http_host`; long read/send timeouts; `proxy_next_upstream off` (never replay a request); `access_log off`; no `X-Forwarded-*` headers (the proxy must stay invisible upstream and the management localhost check must keep seeing 127.0.0.1).
- Generated include files, written atomically: `active-upstream.conf` (`upstream cliproxy { server 127.0.0.1:<port>; keepalive 16; }`) and `active-port.conf` for a `location = /__front/upstream` probe returning the active port.
- launchd plist `com.tsanterre.cliproxyapi.front` running `/opt/homebrew/bin/nginx -c <conf> -p <prefix> -g 'daemon off;'` with KeepAlive and RunAtLoad.
- Rehearsal on port 8320 against a proxy copy on a spare port (config copy, EMPTY auth dir, dummy access key): models, non-streaming and streaming messages, a long slow SSE stream, a WebSocket upgrade, a 100 MB body, the panel at `/management.html` and the management API.

## Acceptance

The rehearsal passes with no difference in responses versus hitting the proxy directly (other than nginx's `Server` header). Nothing live changes in this ticket.
