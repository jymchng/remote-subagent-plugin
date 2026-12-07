"""Configuration: one JSON file per role under $RSAP_HOME (default ~/.rsap).

    ~/.rsap/local.json    machine A: the remote machines it may use, by name: where each
                          is, its token, its pinned certificate
    ~/.rsap/remote.json   machine B: where to listen, the token, cert/key, how to run claude

The setup scripts write these; nothing else needs editing.
"""

from __future__ import annotations

import json
import os
from typing import Any, Dict

LOCAL_DEFAULTS: Dict[str, Any] = {
    "wait": 600,               # seconds a foreground Agent call waits for a remote turn
    "remotes": {},             # name -> one machine B, see REMOTE_ENTRY
}

REMOTE_ENTRY: Dict[str, Any] = {
    "uds": "",                 # bridge A listens here for this machine; hooks dial it
    "host": "",
    "port": 8443,
    "server_name": "",         # name in B's certificate (defaults to host)
    "token": "",
    "cafile": "",              # B's certificate, pinned at setup
}

REMOTE_DEFAULTS: Dict[str, Any] = {
    "uds": "",                 # server B listens here; bridge B dials it
    "listen_host": "0.0.0.0",
    "listen_port": 8443,
    "token": "",
    "cert": "",
    "key": "",
    "root": "",                # working directory of remote sessions
    "model": "gpt-6-luna",
    "base_url": "http://localhost:4000",
    "auth_token": "dummy",     # ANTHROPIC_AUTH_TOKEN for the gateway
    "claude_bin": "claude",
    "permission_mode": "auto",  # remote sessions are backgrounded: nobody is there to approve
    "extra_args": [],          # appended to the remote `claude` command line
}


def home() -> str:
    return os.path.expanduser(os.environ.get("RSAP_HOME") or "~/.rsap")


def path(role: str) -> str:
    return os.path.join(home(), f"{role}.json")


def exists(role: str) -> bool:
    return os.path.isfile(path(role))


def load(role: str) -> Dict[str, Any]:
    defaults = LOCAL_DEFAULTS if role == "local" else REMOTE_DEFAULTS
    cfg = dict(defaults)
    with open(path(role)) as fh:
        cfg.update(json.load(fh))
    if role == "local":
        cfg["remotes"] = dict(cfg.get("remotes") or {})
        for name, entry in list(cfg["remotes"].items()):
            full = dict(REMOTE_ENTRY, **entry)
            full["name"] = name
            full["uds"] = full["uds"] or os.path.join(home(), f"local-{name}.sock")
            cfg["remotes"][name] = full
    else:
        cfg["uds"] = cfg["uds"] or os.path.join(home(), "remote.sock")
    cfg["root"] = cfg.get("root") or os.path.join(home(), "work")
    cfg["log"] = os.path.join(home(), f"{role}.log")
    cfg["pid"] = os.path.join(home(), f"{role}.pid")
    return cfg


def save(role: str, values: Dict[str, Any]) -> str:
    return save_json(path(role), values)


def save_json(target: str, values: Any) -> str:
    os.makedirs(os.path.dirname(target), mode=0o700, exist_ok=True)
    tmp = target + ".tmp"
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as fh:
        json.dump(values, fh, indent=2)
    os.replace(tmp, target)
    return target
