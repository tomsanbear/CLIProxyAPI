"""Fake OpenAI-compatible upstream for the front proxy rehearsal (stdlib only).

Usage: python3 -I fake_provider.py <port> <request-log.jsonl>

- GET  /v1/models            one model, "fake-model".
- POST /v1/chat/completions  reads the whole body (any size, Content-Length or chunked) and answers
  deterministically. When the last user message contains "slow:<n>", a stream sends n content
  chunks one second apart; otherwise 5 chunks 50 ms apart. The reply text reports the request
  body size, the length of the longest message and the API key that served it
  ("upstream_key=<key>"), so a large-body test can see what arrived and a session test can see
  which of several configured keys the proxy picked.
- ANY  /echo                 returns the request line and headers as JSON (used to check what nginx
  forwards when it points straight at this server).

Every request is appended to the JSONL log with its arrival time, path, body size, the API key it
carried and the start of its last message (chat requests).
"""

import hashlib
import json
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

FIXED_ID = "chatcmpl-fake"
FIXED_CREATED = 1700000000
LOG_LOCK = threading.Lock()


def log_event(path, event):
    with LOG_LOCK, open(path, "a", encoding="utf-8") as fh:
        fh.write(json.dumps(event, sort_keys=True) + "\n")


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "fake-provider"
    sys_version = ""

    def log_message(self, fmt, *args):
        return

    def read_body(self):
        if self.headers.get("Transfer-Encoding", "").lower() == "chunked":
            parts = []
            while True:
                size = int(self.rfile.readline().split(b";")[0].strip(), 16)
                if size == 0:
                    while self.rfile.readline() not in (b"\r\n", b"\n", b""):
                        pass
                    break
                parts.append(self.rfile.read(size))
                self.rfile.readline()
            return b"".join(parts)
        length = int(self.headers.get("Content-Length") or 0)
        chunks, left = [], length
        while left > 0:
            chunk = self.rfile.read(min(left, 1 << 20))
            if not chunk:
                break
            chunks.append(chunk)
            left -= len(chunk)
        return b"".join(chunks)

    def send_json(self, status, obj):
        data = json.dumps(obj, separators=(",", ":")).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def write_chunk(self, data):
        self.wfile.write(b"%x\r\n%s\r\n" % (len(data), data))
        self.wfile.flush()

    def echo(self, body):
        self.send_json(200, {
            "method": self.command,
            "path": self.path,
            "request_version": self.request_version,
            "headers": [[k, v] for k, v in self.headers.items()],
            "body_bytes": len(body),
        })

    def do_GET(self):
        self.route(b"")

    def do_POST(self):
        self.route(self.read_body())

    def api_key(self):
        auth = self.headers.get("Authorization", "")
        return auth[7:] if auth.lower().startswith("bearer ") else ""

    def route(self, body):
        event = {
            "t": round(time.time(), 3),
            "method": self.command,
            "path": self.path,
            "body_bytes": len(body),
            "client_port": self.client_address[1],
            "key": self.api_key(),
        }
        if self.path.endswith("/chat/completions") and len(body) < 1 << 20:
            try:
                msgs = json.loads(body).get("messages") or []
                last = msgs[-1].get("content") if msgs else ""
                if isinstance(last, list):
                    last = "".join(p.get("text", "") for p in last if isinstance(p, dict))
                event["text"] = (last or "")[:120]
            except (ValueError, AttributeError):
                pass
        log_event(self.server.log_path, event)
        if self.path.startswith("/echo"):
            self.echo(body)
        elif self.command == "GET" and self.path.rstrip("/").endswith("/models"):
            self.send_json(200, {"object": "list", "data": [
                {"id": "fake-model", "object": "model", "created": FIXED_CREATED, "owned_by": "fake"}]})
        elif self.command == "POST" and self.path.endswith("/chat/completions"):
            self.chat(body)
        else:
            self.send_json(404, {"error": {"message": "not found: " + self.path}})

    def chat(self, body):
        try:
            req = json.loads(body)
        except ValueError:
            self.send_json(400, {"error": {"message": "invalid json"}})
            return
        messages = req.get("messages") or []
        texts = []
        for m in messages:
            c = m.get("content")
            if isinstance(c, list):
                c = "".join(p.get("text", "") for p in c if isinstance(p, dict))
            texts.append(c or "")
        last = texts[-1] if texts else ""
        longest = max((len(t) for t in texts), default=0)
        digest = hashlib.sha256("".join(texts).encode()).hexdigest()[:16]
        summary = (f"body_bytes={len(body)} longest_message_chars={longest} text_sha256={digest} "
                   f"upstream_key={self.api_key()}")
        slow = 0
        if "slow:" in last:
            try:
                slow = int(last.split("slow:", 1)[1].split()[0])
            except ValueError:
                slow = 0
        usage = {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
        if not req.get("stream"):
            self.send_json(200, {
                "id": FIXED_ID, "object": "chat.completion", "created": FIXED_CREATED,
                "model": req.get("model", "fake-model"),
                "choices": [{"index": 0, "finish_reason": "stop",
                             "message": {"role": "assistant", "content": summary}}],
                "usage": usage,
            })
            return
        n, gap = (slow, 1.0) if slow > 0 else (5, 0.05)
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.send_header("Transfer-Encoding", "chunked")
        self.end_headers()

        def event(delta, finish=None, with_usage=False):
            obj = {"id": FIXED_ID, "object": "chat.completion.chunk", "created": FIXED_CREATED,
                   "model": req.get("model", "fake-model"),
                   "choices": [{"index": 0, "delta": delta, "finish_reason": finish}]}
            if with_usage:
                obj["usage"] = usage
            return b"data: " + json.dumps(obj, separators=(",", ":")).encode() + b"\n\n"

        try:
            self.write_chunk(event({"role": "assistant", "content": ""}))
            for i in range(1, n + 1):
                time.sleep(gap)
                self.write_chunk(event({"content": f"tick {i}/{n} "}))
            self.write_chunk(event({"content": summary}))
            self.write_chunk(event({}, finish="stop", with_usage=True))
            self.write_chunk(b"data: [DONE]\n\n")
            self.wfile.write(b"0\r\n\r\n")
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError):
            log_event(self.server.log_path, {"t": round(time.time(), 3), "stream_aborted": True})


def main():
    port, log_path = int(sys.argv[1]), sys.argv[2]
    server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    server.daemon_threads = True
    server.log_path = log_path
    server.serve_forever()


if __name__ == "__main__":
    main()
