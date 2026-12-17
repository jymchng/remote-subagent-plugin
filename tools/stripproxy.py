#!/usr/bin/env python3
"""Forward Anthropic Messages requests to a gateway that rejects some of the fields Claude Code sends.

    STRIP_UPSTREAM=https://openai-agt.wasmer.app python3 tools/stripproxy.py 4000
    ANTHROPIC_BASE_URL=http://127.0.0.1:4000 ANTHROPIC_API_KEY=... claude --model gpt-6-luna

STRIP_API_KEY=<key> makes the proxy send that key upstream whatever the client sent, so the key stays out of
every client's settings.

The test gateway answers 400 "Unsupported parameters: context_management, output_config, thinking, stop_sequences" to
what Claude Code sends, and "Message role must be user or assistant" to the system-role messages it puts
inside `messages`. This proxy deletes those top-level fields, folds system-role messages into the top-level
`system` field, and streams everything else (including server-sent events) through unchanged. Standard library only.
It is test tooling, not part of RSAP.
"""
import http.client
import http.server
import json
import os
import ssl
import sys
import urllib.parse

UPSTREAM = urllib.parse.urlparse(os.environ.get("STRIP_UPSTREAM", "https://openai-agt.wasmer.app"))
STRIP = set(os.environ.get("STRIP_FIELDS", "context_management,output_config,thinking,stop_sequences").split(","))
HOP = {"connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailers",
       "transfer-encoding", "upgrade", "host", "content-length", "accept-encoding"}


def fold_system_messages(d):
    """The gateway accepts only user/assistant roles in messages. Claude Code puts system-role
    messages mid-conversation; move their text into the top-level system field."""
    msgs = d.get("messages")
    if not isinstance(msgs, list) or not any(isinstance(m, dict) and m.get("role") == "system" for m in msgs):
        return
    extra, keep = [], []
    for m in msgs:
        if isinstance(m, dict) and m.get("role") == "system":
            c = m.get("content")
            if isinstance(c, str):
                extra.append({"type": "text", "text": c})
            elif isinstance(c, list):
                extra.extend(b for b in c if isinstance(b, dict) and b.get("type") == "text")
        else:
            keep.append(m)
    d["messages"] = keep
    sysf = d.get("system")
    if isinstance(sysf, str):
        sysf = [{"type": "text", "text": sysf}]
    d["system"] = (sysf or []) + extra


class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *a):
        pass

    def _do(self):
        n = int(self.headers.get("content-length") or 0)
        body = self.rfile.read(n) if n else b""
        if self.command == "POST" and self.path.split("?")[0].endswith("/messages") and body:
            try:
                d = json.loads(body)
                for k in STRIP:
                    d.pop(k, None)
                fold_system_messages(d)
                if os.environ.get("STRIP_DUMP"):
                    with open(os.environ["STRIP_DUMP"], "a") as f:
                        f.write(json.dumps({"keys": sorted(d), "roles": [m.get("role") for m in d.get("messages", [])],
                                            "system_type": type(d.get("system")).__name__,
                                            "first": json.dumps(d.get("messages", [None])[0])[:300]}) + "\n")
                body = json.dumps(d).encode()
            except ValueError:
                pass
        hdr = {k: v for k, v in self.headers.items() if k.lower() not in HOP}
        hdr["Host"] = UPSTREAM.netloc
        # Claude Code sends ANTHROPIC_AUTH_TOKEN as "Authorization: Bearer"; this gateway wants x-api-key.
        # (A background session will not use an ANTHROPIC_API_KEY it has not been told to approve, but it
        # always uses an auth token.)
        lower = {k.lower(): k for k in hdr}
        if "x-api-key" not in lower and "authorization" in lower:
            tok = hdr[lower["authorization"]]
            if tok.lower().startswith("bearer "):
                hdr["x-api-key"] = tok[7:].strip()
        if os.environ.get("STRIP_API_KEY"):  # the real key lives only in this process, not in any client config
            for k in [k for k in hdr if k.lower() in ("x-api-key", "authorization")]:
                del hdr[k]
            hdr["x-api-key"] = os.environ["STRIP_API_KEY"]
        hdr["Content-Length"] = str(len(body))
        cls = http.client.HTTPSConnection if UPSTREAM.scheme == "https" else http.client.HTTPConnection
        kw = {"context": ssl.create_default_context()} if UPSTREAM.scheme == "https" else {}
        c = cls(UPSTREAM.netloc, timeout=600, **kw)
        try:
            c.request(self.command, self.path, body=body, headers=hdr)
            r = c.getresponse()
            if r.status >= 400 and os.environ.get("STRIP_ERRLOG"):
                errbody = r.read()
                with open(os.environ["STRIP_ERRLOG"], "a") as f:
                    f.write("%s %s -> %s %s\n   request keys: %s\n" % (self.command, self.path, r.status, errbody[:300],
                                                                   sorted(json.loads(body)) if body[:1] == b"{" else "-"))
                self.send_response(r.status)
                for k, v in r.getheaders():
                    if k.lower() not in HOP:
                        self.send_header(k, v)
                self.send_header("Content-Length", str(len(errbody)))
                self.send_header("Connection", "close")
                self.end_headers()
                self.wfile.write(errbody)
                return
            self.send_response(r.status)
            for k, v in r.getheaders():
                if k.lower() not in HOP:
                    self.send_header(k, v)
            self.send_header("Connection", "close")
            self.end_headers()
            while True:
                chunk = r.read1(65536) if hasattr(r, "read1") else r.read(65536)
                if not chunk:
                    break
                self.wfile.write(chunk)
                self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError):
            pass
        except Exception as e:  # upstream unreachable
            msg = json.dumps({"type": "error", "error": {"type": "api_error", "message": "stripproxy: %s" % e}}).encode()
            try:
                self.send_response(502)
                self.send_header("content-type", "application/json")
                self.send_header("content-length", str(len(msg)))
                self.end_headers()
                self.wfile.write(msg)
            except OSError:
                pass
        finally:
            c.close()
            self.close_connection = True

    do_GET = do_POST = do_PUT = do_DELETE = do_HEAD = _do


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 4000
    s = http.server.ThreadingHTTPServer(("127.0.0.1", port), H)
    s.serve_forever()
