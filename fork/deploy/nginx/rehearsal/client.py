"""HTTP, SSE and WebSocket client for the front proxy rehearsal (stdlib only).

Subcommands (all write a capture JSON to --out, plus --out.body for HTTP bodies):
  fetch   METHOD URL [-H 'Name: value']... [--body FILE]
          one request; records status, headers, timing, body size and digest.
  stream  URL [-H ...] --body FILE [--progress FILE]
          a POST whose response is read as it arrives; records each SSE event's arrival time
          (seconds since the request was sent) and appends one line per event to --progress.
  ws      URL [-H ...] [--send JSON] [--until TYPE]
          a raw RFC 6455 client: handshake, optionally one text frame, then reads text frames
          until an event whose "type" equals --until (or the socket closes / 60s pass).
  compare A B
          compares two captures: status, headers (ignoring Date, Server and hop-by-hop headers;
          the per-request trace id must be present on both sides) and body, first raw and then with volatile ids and timestamps normalised. Exit 1 on a
          difference that survives normalisation.
"""

import argparse
import base64
import hashlib
import http.client
import json
import os
import re
import socket
import struct
import sys
import time
from urllib.parse import urlsplit

# Sec-WebSocket-Accept depends on the random client key; cmd_ws validates it instead.
IGNORED_HEADERS = {"date", "server", "connection", "keep-alive", "transfer-encoding", "sec-websocket-accept"}
# Present on both sides but unique per request (the proxy's per-request trace id).
VOLATILE_HEADERS = {"x-cpa-trace-id"}
VOLATILE = [
    (re.compile(r'"(id|response_id|item_id|call_id)":"[^"]*"'), r'"\1":"<id>"'),
    (re.compile(r'"(created|created_at|completed_at)":\d+'), r'"\1":0'),
    (re.compile(r"\b(msg|resp|chatcmpl|toolu|call|fc|rs)_[A-Za-z0-9_-]+"), r"\1_<id>"),
    (re.compile(r'"sequence_number":\d+'), '"sequence_number":0'),
]


def parse_headers(items):
    out = []
    for h in items or []:
        name, _, value = h.partition(":")
        out.append((name.strip(), value.strip()))
    return out


def connect(url):
    u = urlsplit(url)
    conn = http.client.HTTPConnection(u.hostname, u.port or 80, timeout=600)
    path = u.path + ("?" + u.query if u.query else "")
    return conn, path or "/"


def save(out, capture, body=None):
    if body is not None:
        with open(out + ".body", "wb") as fh:
            fh.write(body)
        capture["body_bytes"] = len(body)
        capture["body_sha256"] = hashlib.sha256(body).hexdigest()
    with open(out, "w", encoding="utf-8") as fh:
        json.dump(capture, fh, indent=2, sort_keys=True)


def send(conn, method, path, headers, body_file):
    body = None
    hdrs = dict(headers)
    if body_file:
        hdrs.setdefault("Content-Type", "application/json")
        hdrs["Content-Length"] = str(os.path.getsize(body_file))
        body = open(body_file, "rb")
    skip_host = any(k.lower() == "host" for k in hdrs)
    conn.putrequest(method, path, skip_host=skip_host, skip_accept_encoding=True)
    for k, v in hdrs.items():
        conn.putheader(k, v)
    conn.endheaders()
    if body:
        with body:
            while True:
                chunk = body.read(1 << 20)
                if not chunk:
                    break
                conn.send(chunk)
    return conn.getresponse()


def cmd_fetch(a):
    conn, path = connect(a.url)
    t0 = time.monotonic()
    resp = send(conn, a.method, path, parse_headers(a.H), a.body)
    t_head = time.monotonic() - t0
    body = resp.read()
    cap = {"kind": "fetch", "url": a.url, "status": resp.status, "headers": resp.getheaders(),
           "seconds_to_headers": round(t_head, 3), "seconds_total": round(time.monotonic() - t0, 3)}
    save(a.out, cap, body)
    print(f"{a.method} {a.url} -> {resp.status} {len(body)} bytes in {cap['seconds_total']}s")


def cmd_stream(a):
    conn, path = connect(a.url)
    t0 = time.monotonic()
    resp = send(conn, "POST", path, parse_headers(a.H), a.body)
    t_head = time.monotonic() - t0
    buf, body, events = b"", [], []
    progress = open(a.progress, "a", encoding="utf-8") if a.progress else None
    while True:
        chunk = resp.read1(65536)
        if not chunk:
            break
        now = round(time.monotonic() - t0, 3)
        body.append(chunk)
        buf += chunk
        while b"\n\n" in buf:
            ev, buf = buf.split(b"\n\n", 1)
            if ev.strip():
                events.append(now)
                if progress:
                    progress.write(f"{now} {ev[:120].decode(errors='replace')!r}\n")
                    progress.flush()
    if progress:
        progress.close()
    gaps = [round(b - a_, 3) for a_, b in zip(events, events[1:])]
    cap = {"kind": "stream", "url": a.url, "status": resp.status, "headers": resp.getheaders(),
           "seconds_to_headers": round(t_head, 3), "seconds_total": round(time.monotonic() - t0, 3),
           "events": len(events), "event_arrivals": events,
           "first_event_s": events[0] if events else None, "max_gap_s": max(gaps) if gaps else None}
    data = b"".join(body)
    save(a.out, cap, data)
    print(f"stream {a.url} -> {resp.status} {cap['events']} events, first {cap['first_event_s']}s, "
          f"max gap {cap['max_gap_s']}s, total {cap['seconds_total']}s, {len(data)} bytes")


def ws_frame(opcode, payload):
    head = bytes([0x80 | opcode])
    n = len(payload)
    if n < 126:
        head += bytes([0x80 | n])
    elif n < 65536:
        head += bytes([0x80 | 126]) + struct.pack("!H", n)
    else:
        head += bytes([0x80 | 127]) + struct.pack("!Q", n)
    mask = os.urandom(4)
    return head + mask + bytes(b ^ mask[i % 4] for i, b in enumerate(payload))


def recv_exact(sock, n):
    data = b""
    while len(data) < n:
        chunk = sock.recv(n - len(data))
        if not chunk:
            raise ConnectionError("socket closed")
        data += chunk
    return data


def ws_read(sock):
    b1, b2 = recv_exact(sock, 2)
    opcode, n = b1 & 0x0F, b2 & 0x7F
    if n == 126:
        n = struct.unpack("!H", recv_exact(sock, 2))[0]
    elif n == 127:
        n = struct.unpack("!Q", recv_exact(sock, 8))[0]
    mask = recv_exact(sock, 4) if b2 & 0x80 else None
    payload = recv_exact(sock, n)
    if mask:
        payload = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
    return opcode, payload


def cmd_ws(a):
    u = urlsplit(a.url)
    key = base64.b64encode(os.urandom(16)).decode()
    sock = socket.create_connection((u.hostname, u.port or 80), timeout=60)
    lines = [f"GET {u.path or '/'} HTTP/1.1", f"Host: {u.netloc}", "Upgrade: websocket",
             "Connection: Upgrade", f"Sec-WebSocket-Key: {key}", "Sec-WebSocket-Version: 13"]
    lines += [f"{k}: {v}" for k, v in parse_headers(a.H)]
    sock.sendall(("\r\n".join(lines) + "\r\n\r\n").encode())
    raw = b""
    while b"\r\n\r\n" not in raw:
        chunk = sock.recv(4096)
        if not chunk:
            break
        raw += chunk
    head, _, rest = raw.partition(b"\r\n\r\n")
    status_line, *hdr_lines = head.decode(errors="replace").split("\r\n")
    headers = [tuple(x.strip() for x in h.split(":", 1)) for h in hdr_lines if ":" in h]
    expected = base64.b64encode(hashlib.sha1((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest()).decode()
    accept = next((v for k, v in headers if k.lower() == "sec-websocket-accept"), None)
    cap = {"kind": "ws", "url": a.url, "status_line": status_line, "status": int(status_line.split()[1]),
           "headers": headers, "accept_valid": accept == expected, "messages": [], "types": []}
    if cap["status"] == 101 and rest:
        cap["note"] = "bytes after handshake ignored"
    if cap["status"] == 101 and a.send:
        sock.sendall(ws_frame(0x1, a.send.encode()))
        deadline = time.monotonic() + 60
        try:
            while time.monotonic() < deadline:
                opcode, payload = ws_read(sock)
                if opcode == 0x9:
                    sock.sendall(ws_frame(0xA, payload))
                    continue
                if opcode == 0x8:
                    cap["close"] = payload[:2].hex() + " " + payload[2:].decode(errors="replace")
                    break
                if opcode != 0x1:
                    continue
                text = payload.decode(errors="replace")
                cap["messages"].append(text)
                try:
                    typ = json.loads(text).get("type")
                except ValueError:
                    typ = None
                cap["types"].append(typ)
                if a.until and typ in (a.until, "error", "response.failed"):
                    break
        except (ConnectionError, socket.timeout) as exc:
            cap["read_error"] = str(exc)
        try:
            sock.sendall(ws_frame(0x8, struct.pack("!H", 1000)))
        except OSError:
            pass
    sock.close()
    save(a.out, cap)
    print(f"ws {a.url} -> {status_line}; accept valid: {cap['accept_valid']}; "
          f"{len(cap['messages'])} messages; types: {sorted(set(t for t in cap['types'] if t))}")


def norm_headers(cap):
    return sorted((k.lower(), "<per-request>" if k.lower() in VOLATILE_HEADERS else v)
                  for k, v in cap["headers"] if k.lower() not in IGNORED_HEADERS)


def norm_body(text):
    for pat, repl in VOLATILE:
        text = pat.sub(repl, text)
    return text


def body_of(path, cap):
    if cap["kind"] == "ws":
        return "\n".join(cap["messages"]).encode()
    with open(path + ".body", "rb") as fh:
        return fh.read()


def cmd_compare(a):
    ca, cb = (json.load(open(p, encoding="utf-8")) for p in (a.a, a.b))
    problems, notes = [], []
    if ca["status"] != cb["status"]:
        problems.append(f"status {ca['status']} != {cb['status']}")
    ha, hb = norm_headers(ca), norm_headers(cb)
    if ha != hb:
        problems.append(f"headers differ: only A {sorted(set(ha) - set(hb))}, only B {sorted(set(hb) - set(ha))}")
    dropped = sorted({k for k, _ in ca["headers"] + cb["headers"] if k.lower() in IGNORED_HEADERS})
    if dropped:
        notes.append("ignored headers: " + ",".join(dropped))
    volatile = sorted({k for k, _ in ca["headers"] + cb["headers"] if k.lower() in VOLATILE_HEADERS})
    if volatile:
        notes.append("per-request values not compared: " + ",".join(volatile))
    ba, bb = body_of(a.a, ca), body_of(a.b, cb)
    if ba == bb:
        notes.append(f"body identical ({len(ba)} bytes)")
    elif norm_body(ba.decode(errors="replace")) == norm_body(bb.decode(errors="replace")):
        notes.append(f"body identical after normalising ids/timestamps ({len(ba)} vs {len(bb)} bytes)")
    else:
        problems.append(f"body differs ({len(ba)} vs {len(bb)} bytes)")
    if ca["kind"] == "ws":
        if ca.get("types") != cb.get("types"):
            problems.append("ws event types differ")
        if not (ca.get("accept_valid") and cb.get("accept_valid")):
            problems.append("ws accept key invalid")
    verdict = "SAME" if not problems else "DIFF"
    print(f"{verdict} {os.path.basename(a.a)} vs {os.path.basename(a.b)}: " + "; ".join(problems + notes))
    sys.exit(0 if not problems else 1)


def main():
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="cmd", required=True)
    f = sub.add_parser("fetch")
    f.add_argument("method")
    f.add_argument("url")
    f.add_argument("-H", action="append")
    f.add_argument("--body")
    f.add_argument("--out", required=True)
    s = sub.add_parser("stream")
    s.add_argument("url")
    s.add_argument("-H", action="append")
    s.add_argument("--body", required=True)
    s.add_argument("--progress")
    s.add_argument("--out", required=True)
    w = sub.add_parser("ws")
    w.add_argument("url")
    w.add_argument("-H", action="append")
    w.add_argument("--send")
    w.add_argument("--until")
    w.add_argument("--out", required=True)
    c = sub.add_parser("compare")
    c.add_argument("a")
    c.add_argument("b")
    a = p.parse_args()
    {"fetch": cmd_fetch, "stream": cmd_stream, "ws": cmd_ws, "compare": cmd_compare}[a.cmd](a)


if __name__ == "__main__":
    main()
