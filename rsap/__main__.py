"""rsap -- command line.

  rsap up local|remote       start the daemon for that role in the background
  rsap down local|remote     stop it
  rsap restart local|remote  stop, then start
  rsap status                which daemons run, and whether B answers
  rsap serve local|remote    run the daemon in the foreground
  rsap ping                  ask every remote machine through the link (machine A)
  rsap ask PROMPT            same as Agent(subagent_type="remote", prompt=PROMPT)
  rsap hook sessionstart|pretooluse    Claude Code hook entry point (reads stdin)
  rsap trust DIR...          mark folders trusted in ~/.claude.json
  rsap configure local|remote   merge JSON from stdin into that role's config
"""

from __future__ import annotations

import json
import os
import signal
import subprocess
import sys
import time

from . import config, local, remote, wire


def _pid(cfg) -> int:
    try:
        pid = int(open(cfg["pid"]).read().strip())
        os.kill(pid, 0)
        return pid
    except (OSError, ValueError):
        return 0


def _socks(cfg) -> list:
    if "remotes" in cfg:
        return [r["uds"] for r in cfg["remotes"].values()]
    return [cfg["uds"]]


def up(role: str) -> int:
    cfg = config.load(role)
    if _pid(cfg):
        print(f"rsap {role}: already running (pid {_pid(cfg)})")
        return 0
    pkg = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    env = dict(os.environ, PYTHONPATH=pkg, PYTHONSAFEPATH="1")
    log = open(cfg["log"], "ab")
    proc = subprocess.Popen([sys.executable, "-m", "rsap", "serve", role], env=env,
                            stdin=subprocess.DEVNULL, stdout=log, stderr=log,
                            start_new_session=True, cwd=config.home())
    with open(cfg["pid"], "w") as fh:
        fh.write(str(proc.pid))
    for _ in range(50):
        if all(os.path.exists(p) for p in _socks(cfg)) or proc.poll() is not None:
            break
        time.sleep(0.1)
    if proc.poll() is not None:
        print(f"rsap {role}: failed to start; see {cfg['log']}", file=sys.stderr)
        return 1
    print(f"rsap {role}: running (pid {proc.pid}, log {cfg['log']})")
    return 0


def down(role: str) -> int:
    cfg = config.load(role)
    pid = _pid(cfg)
    if not pid:
        print(f"rsap {role}: not running")
        return 0
    try:
        group = os.getpgid(pid)
        os.kill(pid, signal.SIGTERM)
        if group == pid:              # `up` starts the daemon as its own process group
            os.killpg(group, signal.SIGTERM)
    except ProcessLookupError:
        pass
    time.sleep(0.3)
    for p in [cfg["pid"], *_socks(cfg)]:
        try:
            os.unlink(p)
        except OSError:
            pass
    print(f"rsap {role}: stopped")
    return 0


def _read_json(path: str) -> dict:
    try:
        with open(path) as fh:
            return json.load(fh)
    except (OSError, ValueError):
        return {}


def _merge(base: dict, extra: dict) -> dict:
    out = dict(base)
    for key, value in extra.items():
        out[key] = _merge(out[key], value) if isinstance(value, dict) and isinstance(
            out.get(key), dict) else value
    return out


def trust(dirs) -> int:
    """Mark folders as trusted in ~/.claude.json, as accepting the trust dialog would.

    Claude Code asks once per folder whether to trust it. A remote session has nobody
    to answer, so setup records the answer for the folders it will run in.
    """
    path = os.path.join(os.path.expanduser("~"), ".claude.json")
    data = _read_json(path)
    projects = data.setdefault("projects", {})
    for d in dirs:
        d = os.path.realpath(os.path.expanduser(d))
        os.makedirs(d, exist_ok=True)
        projects.setdefault(d, {})["hasTrustDialogAccepted"] = True
        print(f"trusted: {d}")
    tmp = path + ".rsap.tmp"
    with open(tmp, "w") as fh:
        json.dump(data, fh, indent=2)
    if os.path.exists(path):
        os.chmod(tmp, os.stat(path).st_mode & 0o777)
    os.replace(tmp, path)
    return 0


def main(argv=None) -> int:
    argv = list(sys.argv[1:] if argv is None else argv)
    cmd, rest = (argv[0], argv[1:]) if argv else ("help", [])
    role = rest[0] if rest and rest[0] in ("local", "remote") else ""
    if cmd == "hook":
        try:
            payload = json.load(sys.stdin)
        except ValueError:
            payload = {}
        handler = {"sessionstart": local.hook_session_start,
                   "pretooluse": local.hook_pre_tool_use}.get(rest[0] if rest else "")
        out = handler(payload) if handler else ""
        if out:
            print(out)
        return 0
    if cmd == "trust":
        return trust(rest)
    if cmd == "configure" and role:
        merged = _merge(_read_json(config.path(role)), json.load(sys.stdin))
        print(config.save(role, merged))
        return 0
    if cmd in ("up", "down", "serve", "restart") and not role:
        print(f"usage: rsap {cmd} local|remote", file=sys.stderr)
        return 2
    if cmd == "up":
        return up(role)
    if cmd == "down":
        return down(role)
    if cmd == "restart":
        down(role)
        return up(role)
    if cmd == "serve":
        cfg = config.load(role)
        wire.setup_logging(level=os.environ.get("RSAP_LOG_LEVEL", "INFO"))
        signal.signal(signal.SIGTERM, lambda *_: os._exit(0))
        (remote.run if role == "remote" else local.run_bridge)(cfg)
        return 0
    if cmd == "status":
        for r in ("local", "remote"):
            if config.exists(r):
                cfg = config.load(r)
                pid = _pid(cfg)
                print(f"{r}: {'running pid ' + str(pid) if pid else 'stopped'}  ({config.path(r)})")
        if config.exists("local"):
            for row in local.machines(config.load("local")):
                print(local.machine_line(row))
        return 0
    if cmd in ("ping", "ask"):
        cfg = config.load("local")
        try:
            if cmd == "ping":
                rows = local.machines(cfg)
                print("\n".join(local.machine_line(r) for r in rows))
                return 0 if rows and all(r["up"] for r in rows) else 1
            else:
                print(local.dispatch(cfg, " ".join(rest), background=False))
        except local.Down as exc:
            print(f"rsap: {exc}", file=sys.stderr)
            return 1
        return 0
    print(__doc__)
    return 0 if cmd in ("help", "-h", "--help") else 2


if __name__ == "__main__":
    sys.exit(main())
