"""Transport pieces shared by both machines.

    hook (A) --UDS--> bridge A --TLS/TCP--> bridge B --UDS--> server B

Every exchange is one connection carrying one request line and one reply line
(newline-delimited JSON). The bridges never parse frames: they splice bytes.
"""

from __future__ import annotations

import json
import logging
import os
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
