"""Machine B: backgrounded Claude sessions, a UDS server for them, a TLS front door.

    TLS/TCP :8443  --splice-->  UDS remote.sock  -->  server  -->  claude --bg

Each remote session is an ordinary Claude Code background session, so it shows up in
this machine's Agents Hub (`claude agents`) as "[REMOTE] <title>":

    new   claude --bg --permission-mode auto --name "[REMOTE] <title>"
                [--model M] [--agent A] ... "<prompt>"      (--bg refuses -p/--print)
    send  claude stop <id>; claude --bg --resume <session-uuid> "<message>"
    read  the session's transcript, ~/.claude/projects/<cwd>/<session-uuid>.jsonl
    kill  claude stop <id>

A running background session cannot take a resumed message (Claude Code would start a
copy), so a message is delivered only when the session is idle: it is stopped, then
resumed by its full id, which wakes the same session with its saved options. A message
sent while a turn is still working waits in a queue and goes in when that turn ends.

Requests (one per connection, all carry "token"):

    {"op": "ping"}                                        -> host, CPU, RAM, disk
    {"op": "new",  "prompt": P, "title": T, "model": M, "agent": A, "wait": S}
                                                          -> {"id": "ccd1ce17", "text": ...}
    {"op": "send", "id": I, "text": T, "wait": S}
    {"op": "read", "id": I, "wait": S}                    -> text since the last read
    {"op": "kill", "id": I}
    {"op": "list"}
"""

from __future__ import annotations

import glob
import hmac
import json
import os
import re
import shutil
import socket
import subprocess
import threading
import time
from typing import Any, Dict, List, Optional

from . import config, wire
from .wire import LOG

MAX_TEXT = 60000
PREFIX = "[REMOTE] "
ROLE = ("You are a backgrounded worker session on this machine, started by another Claude "
        "Code session on a different machine through the RSAP remote-subagent link. It "
        "cannot see your screen. It reaches you with SendMessage: its messages arrive as "
        "<cross-session-message from=\"uds:...\">. Do the work here yourself. To report "
        "back, or to ask it something, call SendMessage with that from address as `to`.")
REPLY_NOTE = ("[RSAP] The session that started you is reachable with SendMessage("
              "to=\"{addr}\"). Send it your results there when you finish, and use it for "
              "any question you have for it.\n\n")


# --- talking to the local `claude` -------------------------------------------

class Claude:
    def __init__(self, cfg: Dict[str, Any]) -> None:
        self.cfg = cfg
        self.bin = shutil.which(cfg["claude_bin"]) or cfg["claude_bin"]
        self.settings = os.path.join(config.home(), "claude-settings.json")
        env: Dict[str, str] = {}
        if cfg.get("base_url"):
            env["ANTHROPIC_BASE_URL"] = cfg["base_url"]
            env["ANTHROPIC_AUTH_TOKEN"] = os.environ.get("ANTHROPIC_AUTH_TOKEN") \
                or cfg["auth_token"]
        env["RSAP_DISABLE"] = "1"          # a remote session never proxies onward
        # Background sessions are run by Claude Code's background service, which may
        # have started without this environment, so it travels as a settings file.
        config.save_json(self.settings, {"env": env})
        self.env = dict(os.environ, **env)
        self._agents: Dict[str, Dict[str, Any]] = {}
        self._agents_at = 0.0
        self._agents_lock = threading.Lock()
        for name in ("CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID"):
            self.env.pop(name, None)

    def run(self, *args: str, timeout: float = 90) -> str:
        proc = subprocess.run([self.bin, *args], cwd=self.cfg["root"], env=self.env,
                              stdin=subprocess.DEVNULL, capture_output=True, text=True,
                              timeout=timeout)
        out = (proc.stdout or "") + (proc.stderr or "")
        if proc.returncode != 0:
            raise RuntimeError(f"`claude {args[0]}` failed: {out.strip()[-400:]}")
        return out

    def agents(self, max_age: float = 3.0) -> Dict[str, Dict[str, Any]]:
        """`claude agents --json --all` by id. It takes seconds on a busy machine, so
        one call is shared by every thread and reused for ``max_age`` seconds."""
        with self._agents_lock:
            if time.time() - self._agents_at <= max_age:
                return self._agents
            try:
                rows = json.loads(self.run("agents", "--json", "--all", timeout=60) or "[]")
            except (RuntimeError, ValueError, subprocess.TimeoutExpired) as exc:
                LOG.warning("claude agents failed: %s", exc)
                return self._agents
            self._agents = {r["id"]: r for r in rows if isinstance(r, dict) and r.get("id")}
            self._agents_at = time.time()
            return self._agents

    def forget(self) -> None:
        """Drop the cached list after this server changed a session's state."""
        with self._agents_lock:
            self._agents_at = 0.0


# --- one remote session ------------------------------------------------------

class Session:
    """A background session plus what this server knows about it (kept on disk)."""

    def __init__(self, server: "Server", rec: Dict[str, Any]) -> None:
        self.server = server
        self.sid: str = rec["id"]
        self.uuid: str = rec["uuid"]
        self.name: str = rec["name"]
        self.model: str = rec.get("model", "")       # as asked for at creation
        self.agent: str = rec.get("agent", "")
        self.sent: int = rec.get("sent", 1)
        self.cursor: int = rec.get("cursor", 0)
        self.queue: List[str] = rec.get("queue", [])
        self.started: float = rec.get("started", time.time())
        self.killed: bool = rec.get("killed", False)
        self.delivered_at: float = rec.get("delivered_at", time.time())

    def record(self) -> Dict[str, Any]:
        return {"id": self.sid, "uuid": self.uuid, "name": self.name, "model": self.model,
                "agent": self.agent, "sent": self.sent,
                "cursor": self.cursor, "queue": self.queue, "started": self.started,
                "killed": self.killed, "delivered_at": self.delivered_at}

    # transcript ------------------------------------------------------------------
    def transcript(self) -> List[Dict[str, Any]]:
        home = os.path.expanduser("~/.claude/projects")
        paths = glob.glob(os.path.join(home, "*", self.uuid + ".jsonl"))
        if not paths:
            return []
        out: List[Dict[str, Any]] = []
        with open(paths[0], errors="replace") as fh:
            for line in fh:
                try:
                    rec = json.loads(line)
                except ValueError:
                    continue
                if isinstance(rec, dict) and (rec.get("type") in ("user", "assistant", "system")
                                              or rec.get("agentSetting")):
                    out.append(rec)
        return out

    def status(self, records: Optional[List[Dict[str, Any]]] = None,
               agents: Optional[Dict[str, Dict[str, Any]]] = None) -> Dict[str, Any]:
        records = self.transcript() if records is None else records
        agents = self.server.claude.agents() if agents is None else agents
        row = agents.get(self.sid) or {}
        # A turn ends with a turn_duration record, or (when the API refused it, e.g. an
        # unknown model) with an API-error reply and no turn_duration.
        done, open_turn = 0, False
        for r in records:
            if r.get("type") == "user" and not r.get("isMeta"):
                open_turn = True
            elif r.get("type") == "system" and r.get("subtype") == "turn_duration":
                done, open_turn = done + 1, False
            elif r.get("type") == "assistant" and r.get("isApiErrorMessage") and open_turn:
                done, open_turn = done + 1, False
        alive = bool(row.get("pid")) and not self.killed
        busy = not self.killed and (done < self.sent or row.get("status") == "busy")
        if row.get("state") == "failed" and row.get("status") != "busy":
            busy = False                   # claude gave up on the turn (e.g. API error)
        if busy and not alive and time.time() - self.delivered_at > 30:
            busy = False                   # the process is gone without finishing its turn
        return {"alive": alive, "busy": busy, "turns": self.sent, "done": done,
                "queued": len(self.queue), "agent_state": row.get("state", "gone")}

    # driving ---------------------------------------------------------------------
    def deliver(self, text: str) -> None:
        """Wake the idle session with one message (stop, then resume by full id)."""
        claude = self.server.claude
        if self.status()["alive"]:
            claude.run("stop", self.sid, timeout=60)
            claude.forget()
            # `claude stop` returns before the process is gone; resuming before then
            # would start a copy instead of waking this session.
            deadline = time.time() + 30
            while (claude.agents(max_age=0).get(self.sid) or {}).get("pid") \
                    and time.time() < deadline:
                time.sleep(0.5)
        out = claude.run("--bg", "--resume", self.uuid, text, timeout=120)
        copy = re.search(r"started a copy[^0-9a-f]*([0-9a-f]{6,})", out)
        if copy:
            for verb in ("stop", "rm"):
                try:
                    claude.run(verb, copy.group(1), timeout=60)
                except RuntimeError:
                    pass
            raise RuntimeError(f"session {self.sid} could not be resumed (claude started "
                               f"a copy, now removed); try again in a moment")
        claude.forget()
        self.sent += 1
        self.delivered_at = time.time()
        LOG.info("session %s message %d delivered (%d chars)", self.sid, self.sent, len(text))

    def send(self, text: str) -> None:
        if self.killed:
            raise RuntimeError(f"remote session {self.sid} was killed")
        with self.server.lock:
            if self.status()["busy"] or self.queue:
                self.queue.append(text)
                LOG.info("session %s busy: message queued (%d)", self.sid, len(self.queue))
            else:
                self.deliver(text)
            self.server.save()

    def pump(self) -> None:
        """Deliver the next queued message once the current turn has ended."""
        if self.queue and not self.killed and not self.status()["busy"]:
            with self.server.lock:          # check again: another thread may have pumped
                if self.queue and not self.status()["busy"]:
                    self.deliver(self.queue.pop(0))
                    self.server.save()

    def read(self, wait: float) -> Dict[str, Any]:
        deadline = time.time() + max(0.0, wait)
        while True:
            records = self.transcript()
            st = self.status(records)
            if (not st["busy"] and not self.queue) or time.time() >= deadline:
                break
            time.sleep(2)
            self.pump()
        fresh, self.cursor = records[self.cursor:], len(records)
        self.server.save()
        return {"ok": True, "id": self.sid, "name": self.name, "text": render(fresh),
                **self.settings(records), **st}

    def settings(self, records: List[Dict[str, Any]]) -> Dict[str, Any]:
        """Model and agent type as asked for, and as the session's transcript records
        them (requestedModel, agentSetting): the second pair is the proof."""
        model, agent = "", ""
        for rec in records:
            model = rec.get("requestedModel") or model
            agent = rec.get("agentSetting") or agent
        return {"model": self.model, "agent": self.agent or "(default)",
                "model_seen": model, "agent_seen": agent or "(default)"}

    def kill(self) -> bool:
        try:
            self.server.claude.run("stop", self.sid, timeout=60)
        except RuntimeError as exc:
            LOG.info("stop %s: %s", self.sid, exc)
        self.killed, self.queue = True, []
        self.server.save()
        return True

    def socket(self, agents: Optional[Dict[str, Dict[str, Any]]] = None) -> str:
        """The live session's own messaging socket (Claude Code's messagingSocketPath)."""
        agents = self.server.claude.agents() if agents is None else agents
        pid = (agents.get(self.sid) or {}).get("pid")
        if not pid or self.killed:
            return ""
        try:
            with open(os.path.expanduser(f"~/.claude/sessions/{pid}.json")) as fh:
                path = json.load(fh).get("messagingSocketPath") or ""
        except (OSError, ValueError):
            return ""
        return path if path and os.path.exists(path) else ""

    def state(self, agents: Dict[str, Dict[str, Any]]) -> Dict[str, Any]:
        records = self.transcript()
        return {"id": self.sid, "name": self.name, **self.status(records, agents),
                "socket": self.socket(agents),
                "unread": max(0, len(records) - self.cursor),
                "age_s": int(time.time() - self.started)}


def render(records: List[Dict[str, Any]]) -> str:
    """Transcript records -> what the foreground model reads."""
    out: List[str] = []
    for rec in records:
        if rec.get("isSidechain") or rec.get("type") != "assistant":
            if rec.get("type") == "system" and rec.get("subtype") == "api_error":
                out.append(f"  [remote API error] {rec.get('content') or ''}".rstrip())
            continue
        for block in (rec.get("message") or {}).get("content") or []:
            if not isinstance(block, dict):
                continue
            if block.get("type") == "text" and block.get("text", "").strip():
                out.append(block["text"].strip())
            elif block.get("type") == "tool_use":
                args = json.dumps(block.get("input") or {})
                out.append(f"  [remote tool] {block.get('name')} "
                           f"{args[:200]}{'...' if len(args) > 200 else ''}")
    text = "\n".join(out)
    if len(text) > MAX_TEXT:
        text = "[...earlier output trimmed...]\n" + text[-MAX_TEXT:]
    return text


def resources(root: str) -> Dict[str, Any]:
    """What the foreground model weighs when it picks a machine: CPU, RAM, disk."""
    mem: Dict[str, int] = {}
    try:
        with open("/proc/meminfo") as fh:
            for line in fh:
                key, _, rest = line.partition(":")
                mem[key] = int(rest.split()[0]) * 1024
    except (OSError, ValueError, IndexError):
        pass
    if not mem:
        try:
            page = os.sysconf("SC_PAGE_SIZE")
            mem["MemTotal"] = page * os.sysconf("SC_PHYS_PAGES")
            mem["MemAvailable"] = page * os.sysconf("SC_AVPHYS_PAGES")
        except (OSError, ValueError):
            pass
    os.makedirs(root, exist_ok=True)
    disk = shutil.disk_usage(root)
    gib = float(1 << 30)
    return {"cpus": os.cpu_count() or 0,
            "load1": round(os.getloadavg()[0], 2) if hasattr(os, "getloadavg") else None,
            "ram_total_gib": round(mem.get("MemTotal", 0) / gib, 1),
            "ram_free_gib": round(mem.get("MemAvailable", mem.get("MemFree", 0)) / gib, 1),
            "disk_total_gib": round(disk.total / gib, 1),
            "disk_free_gib": round(disk.free / gib, 1)}


# --- the server --------------------------------------------------------------

_BACKGROUNDED = re.compile(r"backgrounded\s*·\s*([0-9a-f]{6,})")


class Server:
    def __init__(self, cfg: Dict[str, Any]) -> None:
        self.cfg = cfg
        self.claude = Claude(cfg)
        self.lock = threading.RLock()
        self.state_file = os.path.join(config.home(), "sessions.json")
        self.sessions: Dict[str, Session] = {}
        self.returns: Dict[str, str] = {}          # A address -> return socket here
        self.inbox: List[Dict[str, Any]] = []      # messages for A, collected by `inbox`
        self.inbox_cv = threading.Condition()
        try:
            with open(self.state_file) as fh:
                for rec in json.load(fh):
                    self.sessions[rec["id"]] = Session(self, rec)
        except (OSError, ValueError, KeyError):
            pass

    def save(self) -> None:
        with self.lock:
            config.save_json(self.state_file, [s.record() for s in self.sessions.values()])

    def get(self, sid: str) -> Session:
        one = self.sessions.get(sid or "")
        if one is None:
            raise KeyError(f"no remote session {sid!r}; known: "
                           f"{', '.join(self.sessions) or 'none'}")
        return one

    def new(self, prompt: str, title: str, model: str = "", agent: str = "") -> Session:
        title = re.sub(r"\s+", " ", title or prompt).strip()[:60] or "session"
        name = PREFIX + title
        argv = ["--bg", "--permission-mode", self.cfg["permission_mode"],
                "--model", model or self.cfg["model"], "--name", name,
                *(["--agent", agent] if agent else []),
                "--settings", self.claude.settings, "--append-system-prompt", ROLE,
                *[str(a) for a in self.cfg.get("extra_args") or []], prompt]
        out = self.claude.run(*argv, timeout=120)
        m = _BACKGROUNDED.search(out)
        if not m:
            raise RuntimeError(f"claude --bg did not report a session: {out.strip()[-400:]}")
        sid = m.group(1)
        uuid = ""
        for _ in range(30):
            uuid = (self.claude.agents(max_age=0).get(sid) or {}).get("sessionId", "")
            if uuid:
                break
            time.sleep(1)
        if not uuid:
            raise RuntimeError(f"background session {sid} did not appear in `claude agents`")
        one = Session(self, {"id": sid, "uuid": uuid, "name": name, "sent": 1,
                             "model": model or self.cfg["model"], "agent": agent})
        with self.lock:
            self.sessions[sid] = one
            self.save()
        LOG.info("session %s (%s) started: %s", sid, uuid, name)
        return one

    # --- cross-session messages ---------------------------------------------------
    def return_socket(self, a_addr: str) -> str:
        """A socket here that stands for session `a_addr` on machine A.

        A remote session that replies to it reaches the inbox, which A collects and
        delivers into that session's own messaging socket.
        """
        if not a_addr.startswith("uds:"):
            raise RuntimeError(f"not a uds: address: {a_addr!r}")
        with self.lock:
            path = self.returns.get(a_addr)
            if path and os.path.exists(path):
                return "uds:" + path
            digest = __import__("hashlib").sha1(a_addr.encode()).hexdigest()[:12]
            path = os.path.join(config.home(), "peers", f"a-{digest}.sock")
            srv = wire.listen_uds(path)
            self.returns[a_addr] = path
        threading.Thread(target=_accept_loop, args=(srv, lambda c: self._returned(c, a_addr)),
                         daemon=True).start()
        LOG.info("return socket %s -> %s", path, a_addr)
        return "uds:" + path

    def _returned(self, conn: socket.socket, a_addr: str) -> None:
        """A remote session sent a message to A: queue it for A's bridge."""
        try:
            for frame in wire.read_lines(conn):
                sender = self.by_socket(str(frame.get("from", ""))[4:])
                with self.inbox_cv:
                    self.inbox.append({"to": a_addr, "sid": sender.sid if sender else "",
                                       "name": sender.name if sender else "",
                                       "frame": frame})
                    self.inbox_cv.notify_all()
                LOG.info("message from %s queued for %s",
                         sender.sid if sender else "?", a_addr)
        except (OSError, ValueError) as exc:
            LOG.info("return socket read ended: %s", exc)
        finally:
            conn.close()

    def by_socket(self, path: str) -> Optional[Session]:
        agents = self.claude.agents()
        for one in self.sessions.values():
            if path and one.socket(agents) == path:
                return one
        return None

    def deliver(self, one: Session, frame: Dict[str, Any]) -> str:
        """Put a SendMessage line from A into the remote session's own messaging socket."""
        a_addr = str(frame.get("from") or "")
        if a_addr:
            frame = wire.rewrite_from(frame, self.return_socket(a_addr))
        path = one.socket()
        if path:
            wire.deliver_line(path, frame)
            return "delivered"
        # Stopped: wake it with the same text, by resuming it.
        one.send(wire.frame_text(frame) or json.dumps(frame))
        return "woken"

    def take_inbox(self, wait: float) -> List[Dict[str, Any]]:
        deadline = time.time() + max(0.0, wait)
        with self.inbox_cv:
            while not self.inbox and time.time() < deadline:
                self.inbox_cv.wait(max(0.0, deadline - time.time()))
            items, self.inbox = self.inbox, []
        return items

    def handle(self, req: Dict[str, Any]) -> Dict[str, Any]:
        op = req.get("op")
        wait = float(req.get("wait") or 0)
        if op == "ping":                  # must stay fast: no `claude agents` call here
            live = sum(1 for s in self.sessions.values() if not s.killed)
            return {"ok": True, "host": socket.gethostname(), "root": self.cfg["root"],
                    "model": self.cfg["model"], **resources(self.cfg["root"]),
                    "sessions": live}
        if op == "list":
            agents = self.claude.agents()
            return {"ok": True, "sessions": [s.state(agents) for s in self.sessions.values()
                                             if not s.killed]}
        if op == "new":
            if not (req.get("prompt") or "").strip():
                raise RuntimeError("a new remote session needs a prompt")
            model, agent = str(req.get("model") or ""), str(req.get("agent") or "")
            for label, value in (("model", model), ("agent", agent)):
                if value and not re.fullmatch(r"[A-Za-z0-9_.:/\[\]@-]{1,100}", value):
                    raise RuntimeError(f"invalid {label} {value!r}")
            prompt, title = req["prompt"], req.get("title") or req["prompt"]
            if req.get("reply_to"):
                prompt = REPLY_NOTE.format(addr=self.return_socket(req["reply_to"])) + prompt
            return self.new(prompt, title, model, agent).read(wait)
        if op == "inbox":
            return {"ok": True, "items": self.take_inbox(min(wait, 50.0))}
        one = self.get(req.get("id", ""))
        if op == "deliver":
            return {"ok": True, "id": one.sid, "how": self.deliver(one, req.get("frame") or {})}
        if op == "send":
            text = req.get("text") or ""
            if req.get("reply_to"):
                text = REPLY_NOTE.format(addr=self.return_socket(req["reply_to"])) + text
            one.send(text)
            return one.read(wait)
        if op == "read":
            return one.read(wait)
        if op == "kill":
            return {"ok": True, "id": one.sid, "killed": one.kill()}
        return {"ok": False, "error": f"unknown op {op!r}"}

    def pump_forever(self) -> None:
        """Deliver queued messages even when nobody on A is waiting for them."""
        while True:
            time.sleep(3)
            for one in list(self.sessions.values()):
                if one.queue:
                    try:
                        one.pump()
                    except (RuntimeError, OSError, subprocess.TimeoutExpired) as exc:
                        LOG.warning("session %s: queued message not delivered: %s",
                                    one.sid, exc)

    def serve_conn(self, conn: socket.socket) -> None:
        try:
            req = wire.recv(conn, timeout=30)
            if req is None:
                return
            if not hmac.compare_digest(str(req.get("token", "")), self.cfg["token"]):
                LOG.warning("refused a request with a bad token")
                wire.send(conn, {"ok": False, "error": "bad token"})
                return
            try:
                reply = self.handle(req)
            except (KeyError, RuntimeError, OSError, subprocess.TimeoutExpired) as exc:
                reply = {"ok": False, "error": str(exc).strip("'\"")}
            conn.settimeout(30)
            wire.send(conn, reply)
        except (OSError, ValueError) as exc:
            LOG.debug("connection ended: %s", exc)
        finally:
            conn.close()


def _accept_loop(srv: socket.socket, fn) -> None:
    while True:
        try:
            conn, _ = srv.accept()
        except OSError:
            continue
        threading.Thread(target=fn, args=(conn,), daemon=True).start()


def run(cfg: Dict[str, Any]) -> None:
    """Serve forever: the UDS server and the TLS bridge in one process."""
    if not cfg["token"]:
        raise SystemExit("remote.json has no token; run setup-remote.sh")
    server = Server(cfg)
    uds = wire.listen_uds(cfg["uds"])
    tcp, ctx = wire.listen_tls(cfg["listen_host"], int(cfg["listen_port"]),
                               cfg["cert"], cfg["key"])
    LOG.info("B up: tls %s:%s -> uds %s (root=%s model=%s)", cfg["listen_host"],
             cfg["listen_port"], cfg["uds"], cfg["root"], cfg["model"])

    def bridge(raw: socket.socket) -> None:
        try:
            raw.settimeout(15)
            tls = ctx.wrap_socket(raw, server_side=True)
            tls.settimeout(None)
            back = wire.dial_uds(cfg["uds"])
        except (OSError, ValueError) as exc:
            LOG.info("dropped a TLS peer: %s", exc)
            raw.close()
            return
        wire.splice(tls, back)

    threading.Thread(target=_accept_loop, args=(uds, server.serve_conn), daemon=True).start()
    threading.Thread(target=server.pump_forever, daemon=True).start()
    _accept_loop(tcp, bridge)
