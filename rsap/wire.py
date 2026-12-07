"""Transport pieces shared by both machines.

    hook (A) --UDS--> bridge A --TLS/TCP--> bridge B --UDS--> server B

Every exchange is one connection carrying one request line and one reply line
(newline-delimited JSON). The bridges never parse frames: they splice bytes.
"""

from __future__ import annotations

import json
import logging
import os
import re
import select
import socket
import ssl
from typing import Any, Dict, Optional

LOG = logging.getLogger("rsap")
MAX_LINE = 64 << 20


def setup_logging(path: str = "", level: str = "INFO") -> None:
    handler: logging.Handler = logging.FileHandler(path) if path else logging.StreamHandler()
    handler.setFormatter(logging.Formatter("%(asctime)s %(levelname)s %(message)s"))
    LOG.addHandler(handler)
    LOG.setLevel(level.upper())


# --- frames -----------------------------------------------------------------

def send(sock: socket.socket, frame: Dict[str, Any]) -> None:
    sock.sendall(json.dumps(frame).encode() + b"\n")


def recv(sock: socket.socket, timeout: Optional[float] = None) -> Optional[Dict[str, Any]]:
    """Read one line; None on EOF before a full line."""
    sock.settimeout(timeout)
    buf = bytearray()
    while b"\n" not in buf:
        chunk = sock.recv(65536)
        if not chunk:
            return None
        buf += chunk
        if len(buf) > MAX_LINE:
            raise ValueError("frame too large")
    line = bytes(buf[: buf.index(b"\n")])
    value = json.loads(line)
    if not isinstance(value, dict):
        raise ValueError("frame is not an object")
    return value


# --- sockets ----------------------------------------------------------------

def listen_uds(path: str) -> socket.socket:
    os.makedirs(os.path.dirname(path) or ".", mode=0o700, exist_ok=True)
    if os.path.exists(path):
        probe = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            probe.connect(path)
            raise OSError(f"{path} is already served by another process")
        except (ConnectionRefusedError, FileNotFoundError):
            os.unlink(path)
        finally:
            probe.close()
    srv = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    old = os.umask(0o177)          # socket is 0600: only this user can talk to it
    try:
        srv.bind(path)
    finally:
        os.umask(old)
    srv.listen(64)
    return srv


def dial_uds(path: str, timeout: float = 10.0) -> socket.socket:
    sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        sock.settimeout(timeout)
        sock.connect(path)
    except OSError:
        sock.close()
        raise
    sock.settimeout(None)
    return sock


def _keepalive(sock: socket.socket) -> None:
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_KEEPALIVE, 1)
    for name, value in (("TCP_KEEPIDLE", 30), ("TCP_KEEPINTVL", 10), ("TCP_KEEPCNT", 6)):
        if hasattr(socket, name):
            sock.setsockopt(socket.IPPROTO_TCP, getattr(socket, name), value)


def listen_tls(host: str, port: int, cert: str, key: str):
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    ctx.load_cert_chain(cert, key)
    family = socket.AF_INET6 if ":" in host else socket.AF_INET
    srv = socket.socket(family, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind((host, port))
    srv.listen(64)
    return srv, ctx


def dial_tls(host: str, port: int, cafile: str, server_name: str,
             timeout: float = 15.0) -> ssl.SSLSocket:
    """Dial B and verify its certificate against the pinned copy from setup."""
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    ctx.load_verify_locations(cafile)
    raw = socket.create_connection((host, port), timeout=timeout)
    _keepalive(raw)
    tls = ctx.wrap_socket(raw, server_hostname=server_name or host)
    tls.settimeout(None)
    return tls


def splice(a: socket.socket, b: socket.socket) -> None:
    """Copy bytes both ways until either side closes, then close both."""
    socks = [a, b]
    try:
        while True:
            ready = [s for s in socks if isinstance(s, ssl.SSLSocket) and s.pending()]
            if not ready:
                ready, _, _ = select.select(socks, [], [])
            for src in ready:
                dst = b if src is a else a
                try:
                    data = src.recv(65536)
                except ssl.SSLWantReadError:
                    continue
                if not data:
                    return
                dst.sendall(data)
    except (OSError, ValueError) as exc:
        LOG.debug("splice ended: %s", exc)
    finally:
        for s in socks:
            try:
                s.close()
            except OSError:
                pass


# --- Claude Code cross-session messages -----------------------------------------
# A session's messaging socket takes NDJSON lines like
#   {"msgV":1,"msg_id":"…","type":"user","priority":"next","from":"uds:/tmp/cc-socks-1000/42.sock",
#    "message":{"role":"user","content":"<cross-session-message from=\"uds:…\" from-name=\"…\">…"}}
# The receiver replies to `from`. Crossing machines, `from` must name a socket that
# exists on the receiver's machine, so each hop rewrites it to its own proxy socket.

_FROM_ATTR = re.compile(r'(<cross-session-message\b[^>]*?\bfrom=")([^"]*)(")')
_NAME_ATTR = re.compile(r'(<cross-session-message\b[^>]*?\bfrom-name=")([^"]*)(")')


def rewrite_from(frame: Dict[str, Any], new_from: str, new_name: str = "") -> Dict[str, Any]:
    out = dict(frame)
    out["from"] = new_from

    def fix(text: str) -> str:
        text = _FROM_ATTR.sub(lambda m: m.group(1) + new_from + m.group(3), text, count=1)
        if new_name:
            text = _NAME_ATTR.sub(lambda m: m.group(1) + new_name + m.group(3), text, count=1)
        return text

    msg = dict(out.get("message") or {})
    content = msg.get("content")
    if isinstance(content, str):
        msg["content"] = fix(content)
    elif isinstance(content, list):
        msg["content"] = [dict(b, text=fix(b["text"])) if isinstance(b, dict)
                          and isinstance(b.get("text"), str) else b for b in content]
    out["message"] = msg
    return out


def frame_text(frame: Dict[str, Any]) -> str:
    content = (frame.get("message") or {}).get("content")
    if isinstance(content, list):
        content = "\n".join(b.get("text", "") for b in content if isinstance(b, dict))
    return content if isinstance(content, str) else ""


def deliver_line(path: str, frame: Dict[str, Any], timeout: float = 10.0) -> None:
    """Write one message line into a Claude session's messaging socket."""
    sock = dial_uds(path, timeout)
    try:
        sock.sendall(json.dumps(frame).encode() + b"\n")
    finally:
        sock.close()


def read_lines(conn: socket.socket, timeout: float = 30.0):
    """Yield the JSON lines a connecting Claude session writes, until it closes."""
    conn.settimeout(timeout)
    buf = b""
    while True:
        chunk = conn.recv(65536)
        if not chunk:
            break
        buf += chunk
        while b"\n" in buf:
            line, buf = buf.split(b"\n", 1)
            value = _json_obj(line)
            if value is not None:
                yield value
    value = _json_obj(buf)
    if value is not None:
        yield value


def _json_obj(raw: bytes):
    if not raw.strip():
        return None
    try:
        value = json.loads(raw)
    except ValueError:
        return None
    return value if isinstance(value, dict) else None

