"""Client load for the blue/green dry run (stdlib only).

Subcommands:
  loop    URL --key K --sessions N --interval S --stop-file F --out FILE.jsonl
          sends a non-streaming /v1/messages every S seconds until F exists, cycling through N session
          ids (X-Claude-Code-Session-Id: dry-session-<i>). Each request opens a new connection. A
          refused connect (nothing listening yet) is retried every 20 ms, and a connection reset
          before any response byte is retried on a new connection, as Claude Code's API client
          retries connection errors; both kinds of retry are counted and listed. Any other
          transport error, or a status other than 200, counts as a failure. One JSON line per
          request.
  stream  URL --key K --session ID --seconds N --out FILE.json
          one streaming /v1/messages whose upstream reply takes N seconds (the fake provider's
          "slow:N"); records event arrivals, whether message_stop arrived, and the serving key.
  summary FILE.jsonl [--since T] [--until T]
          counts, failures, refused retries, and the set of upstream keys per session.
"""

import argparse
import http.client
import json
import os
import re
import sys
import time

KEY_RE = re.compile(r"upstream_key=([A-Za-z0-9._-]+)")


def headers(key, session):
    return {
        "x-api-key": key,
        "anthropic-version": "2023-06-01",
        "Content-Type": "application/json",
        "X-Claude-Code-Session-Id": session,
        "Connection": "close",
    }


RESETS = (ConnectionResetError, BrokenPipeError, http.client.RemoteDisconnected)


def post(url, body, hdrs, timeout):
    """Send one POST on a new connection, retrying the way an API client retries a connection error.

    A refused connect (nothing listening) is retried every 20 ms. A connection reset before any
    response byte (a connection still in the old listener's accept queue when it closed) is retried
    on a new connection. Returns (conn, response, refused_retries, reset_retries).
    """
    host, _, port = url.split("//", 1)[1].partition(":")
    refused = resets = 0
    while True:
        conn = http.client.HTTPConnection(host, int(port.split("/")[0]), timeout=timeout)
        try:
            conn.connect()
        except ConnectionRefusedError:
            refused += 1
            if refused > 250:
                raise
            time.sleep(0.02)
            continue
        try:
            conn.request("POST", "/v1/messages", body=body, headers=hdrs)
            return conn, conn.getresponse(), refused, resets
        except RESETS:
            conn.close()
            resets += 1
            if resets > 5:
                raise
            time.sleep(0.02)


def cmd_loop(a):
    seq = 0
    with open(a.out, "a", encoding="utf-8") as out:
        while not os.path.exists(a.stop_file):
            started = time.time()
            session = f"dry-session-{seq % a.sessions}"
            body = json.dumps({"model": a.model, "max_tokens": 16,
                               "messages": [{"role": "user", "content": f"session:{session} n:{seq}"}]})
            rec = {"t": round(started, 3), "seq": seq, "session": session}
            try:
                conn, resp, refused, resets = post(a.url, body, headers(a.key, session), 30)
                data = resp.read()
                conn.close()
                rec.update(status=resp.status, refused_retries=refused, reset_retries=resets)
                m = KEY_RE.search(data.decode(errors="replace"))
                rec["key"] = m.group(1) if m else None
                if resp.status != 200:
                    rec["error"] = data[:200].decode(errors="replace")
            except Exception as exc:  # any transport failure counts
                rec.update(status=0, error=f"{type(exc).__name__}: {exc}")
            rec["ms"] = round((time.time() - started) * 1000)
            out.write(json.dumps(rec) + "\n")
            out.flush()
            seq += 1
            time.sleep(max(0.0, a.interval - (time.time() - started)))


def cmd_stream(a):
    body = json.dumps({"model": a.model, "max_tokens": 64, "stream": True,
                       "messages": [{"role": "user", "content": f"session:{a.session} slow:{a.seconds}"}]})
    t0 = time.time()
    rec = {"t": round(t0, 3), "session": a.session, "url": a.url}
    try:
        conn, resp, refused, resets = post(a.url, body, headers(a.key, a.session), 1200)
        rec.update(status=resp.status, refused_retries=refused, reset_retries=resets)
        buf, text, arrivals = b"", [], []
        while True:
            chunk = resp.read1(65536)
            if not chunk:
                break
            buf += chunk
            while b"\n\n" in buf:
                ev, buf = buf.split(b"\n\n", 1)
                if ev.strip():
                    arrivals.append(round(time.time() - t0, 3))
                    text.append(ev.decode(errors="replace"))
        conn.close()
        joined = "\n".join(text)
        gaps = [b - a_ for a_, b in zip(arrivals, arrivals[1:])]
        m = KEY_RE.search(joined.replace('\\"', '"'))
        rec.update(events=len(arrivals), message_stop="event: message_stop" in joined,
                   first_event_s=arrivals[0] if arrivals else None,
                   max_gap_s=round(max(gaps), 3) if gaps else None,
                   key=m.group(1) if m else None)
    except Exception as exc:
        rec.update(status=rec.get("status", 0), error=f"{type(exc).__name__}: {exc}")
    rec["seconds"] = round(time.time() - t0, 3)
    rec["ended"] = round(time.time(), 3)
    with open(a.out, "w", encoding="utf-8") as fh:
        json.dump(rec, fh, indent=1)
    print(json.dumps({k: v for k, v in rec.items() if k != "url"}))


def cmd_summary(a):
    rows = [json.loads(line) for line in open(a.file, encoding="utf-8") if line.strip()]
    rows = [r for r in rows if (a.since is None or r["t"] >= a.since) and (a.until is None or r["t"] < a.until)]
    failed = [r for r in rows if r.get("status") != 200]
    keys = {}
    for r in rows:
        if r.get("status") == 200:
            keys.setdefault(r["session"], set()).add(r.get("key"))
    moved = {s: sorted(k, key=str) for s, k in keys.items() if len(k) != 1}
    out = {
        "requests": len(rows),
        "ok": len(rows) - len(failed),
        "failed": len(failed),
        "refused_retries": sum(r.get("refused_retries", 0) for r in rows),
        "requests_with_refused_retries": sum(1 for r in rows if r.get("refused_retries", 0)),
        "reset_retries": sum(r.get("reset_retries", 0) for r in rows),
        "retried_requests": [{k: r.get(k) for k in ("t", "seq", "session", "refused_retries", "reset_retries", "ms")}
                             for r in rows if r.get("refused_retries", 0) or r.get("reset_retries", 0)][:10],
        "max_ms": max((r["ms"] for r in rows), default=0),
        "session_keys": {s: sorted(k, key=str)[0] for s, k in sorted(keys.items()) if len(k) == 1},
        "sessions_that_moved": moved,
        "keys_used": sorted({k for ks in keys.values() for k in ks}, key=str),
        "first_failures": failed[:5],
    }
    print(json.dumps(out, indent=1))
    sys.exit(0 if not failed and not moved else 1)


def main():
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="cmd", required=True)
    lp = sub.add_parser("loop")
    lp.add_argument("url")
    lp.add_argument("--key", required=True)
    lp.add_argument("--model", default="fake-model")
    lp.add_argument("--sessions", type=int, default=6)
    lp.add_argument("--interval", type=float, default=0.1)
    lp.add_argument("--stop-file", required=True)
    lp.add_argument("--out", required=True)
    sp = sub.add_parser("stream")
    sp.add_argument("url")
    sp.add_argument("--key", required=True)
    sp.add_argument("--model", default="fake-model")
    sp.add_argument("--session", required=True)
    sp.add_argument("--seconds", type=int, default=120)
    sp.add_argument("--out", required=True)
    sm = sub.add_parser("summary")
    sm.add_argument("file")
    sm.add_argument("--since", type=float)
    sm.add_argument("--until", type=float)
    a = p.parse_args()
    {"loop": cmd_loop, "stream": cmd_stream, "summary": cmd_summary}[a.cmd](a)


if __name__ == "__main__":
    main()
