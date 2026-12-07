"""Machine A: the bridge, the client, and the Claude Code hooks.

    hook --UDS local-<machine>.sock--> bridge A --TLS--> machine <machine>

A may know several remote machines by name. The foreground model reaches them through
the Agent tool, subagent_type "RemoteClaudeSession":

    prompt="on:gpu1 [model:<m>] [agent:<type>] <task>"   new [REMOTE] session on gpu1
    prompt="@[REMOTE]gpu1/ccd1ce17 ..."   next message to that session
    prompt="@[REMOTE]gpu1/ccd1ce17"       read what it said since last time
    prompt="@[REMOTE]gpu1/ccd1ce17 /kill"
    prompt="/machines"                    CPU, RAM and disk of each machine
    prompt="/list"                        ...and their sessions

Claude Code labels an Agent call by its subagent_type, so the model is taught
subagent_type "RemoteClaudeSession" and the call shows as
RemoteClaudeSession(<description>); "remote" works too. A PreToolUse hook answers the call itself and never starts a local
subagent. Claude Code returns a hook's text to the model only by blocking the call, so
the reply arrives as a tool error; it opens with a note saying so.
"""

from __future__ import annotations

import json
import os
import re
import socket
import threading
import time
from typing import Any, Dict, List, Optional

from . import config, wire
from .wire import LOG

AGENT_TYPE = "RemoteClaudeSession"   # Claude Code labels an Agent call by its subagent_type
ALIASES = {"remoteclaudesession", "remote", "remotesession"}
TAG = "[REMOTE]"                      # remote sessions: "@[REMOTE]<machine>/<id>", "[REMOTE] <title>"
NOTICE = ("[DO NOT BE ALARMED] This is not a failure. A RemoteClaudeSession runs on "
          "another machine, so the RSAP plugin answers this Agent call from a PreToolUse "
          "hook instead of starting a local subagent. Claude Code can only hand a hook's "
          "text back to you by blocking the tool call, which is why it is labelled an "
          "error. Everything below is the real reply from the remote session.")


class Down(RuntimeError):
    pass


# --- bridge -----------------------------------------------------------------

def run_bridge(cfg: Dict[str, Any]) -> None:
    """One process, one UDS per remote machine, each spliced to that machine's TLS."""
    if not cfg["remotes"]:
        raise SystemExit("local.json lists no remote machines; run setup-local.sh")
    threads = []
    for rem in cfg["remotes"].values():
        srv = wire.listen_uds(rem["uds"])
        LOG.info("A up: %s uds %s -> tls %s:%s", rem["name"], rem["uds"], rem["host"],
                 rem["port"])
        for target, args in ((_serve_bridge, (srv, rem)), (_sync_peers, (rem,)),
                             (_poll_inbox, (rem,))):
            t = threading.Thread(target=target, args=args, daemon=True)
            t.start()
            threads.append(t)
    for t in threads:
        t.join()


# --- SendMessage across machines ---------------------------------------------------
#   foreground --SendMessage(to="uds:~/.rsap/peers/<machine>-<id>.sock")--> peer socket
#     --deliver--> machine B --> the remote session's own messaging socket
#   remote session --SendMessage(to=<B return socket>)--> B inbox
#     <--inbox (long poll)-- bridge A --> the foreground session's own messaging socket

def peer_path(machine: str, sid: str) -> str:
    """The socket on A that stands for remote session `sid` on `machine`."""
    return os.path.join(config.home(), "peers", f"{machine}-{sid}.sock")


def _sync_peers(rem: Dict[str, Any]) -> None:
    """Keep one peer socket per live remote session of this machine."""
    open_socks: Dict[str, socket.socket] = {}
    while True:
        try:
            live = {s["id"] for s in call(rem, "list", timeout=60)["sessions"]}
        except Down as exc:
            LOG.debug("peer sync %s: %s", rem["name"], exc)
            time.sleep(5)
            continue
        for sid in live:
            path = peer_path(rem["name"], sid)
            if path not in open_socks:
                try:
                    srv = wire.listen_uds(path)
                except OSError as exc:
                    LOG.warning("peer socket %s: %s", path, exc)
                    continue
                open_socks[path] = srv
                threading.Thread(target=_serve_peer, args=(srv, rem, sid), daemon=True).start()
                LOG.info("peer socket %s -> %s/%s", path, rem["name"], sid)
        for path in [p for p in open_socks if os.path.basename(p)[len(rem["name"]) + 1:-5]
                     not in live]:
            open_socks.pop(path).close()
            try:
                os.unlink(path)
            except OSError:
                pass
        time.sleep(2)


def _serve_peer(srv: socket.socket, rem: Dict[str, Any], sid: str) -> None:
    """A local session sent a message to the remote session: carry it to B."""
    def one(conn: socket.socket) -> None:
        try:
            for frame in wire.read_lines(conn):
                reply = call(rem, "deliver", timeout=180, id=sid, frame=frame)
                LOG.info("message to %s/%s %s", rem["name"], sid, reply.get("how"))
        except (Down, OSError, ValueError) as exc:
            LOG.warning("message to %s/%s failed: %s", rem["name"], sid, exc)
        finally:
            conn.close()

    while True:
        try:
            conn, _ = srv.accept()
        except OSError:
            return                                  # closed by _sync_peers
        threading.Thread(target=one, args=(conn,), daemon=True).start()


def _poll_inbox(rem: Dict[str, Any]) -> None:
    """Bring remote sessions' SendMessage replies into local sessions' sockets."""
    while True:
        try:
            items = call(rem, "inbox", timeout=90, wait=40)["items"]
        except Down as exc:
            LOG.debug("inbox %s: %s", rem["name"], exc)
            time.sleep(5)
            continue
        for item in items:
            to = str(item.get("to") or "")
            sid = item.get("sid") or ""
            frame = item.get("frame") or {}
            if sid:
                frame = wire.rewrite_from(frame, "uds:" + peer_path(rem["name"], sid),
                                          item.get("name") or "")
            try:
                wire.deliver_line(to[4:], frame)
                LOG.info("message from %s/%s delivered to %s", rem["name"], sid, to)
            except OSError as exc:
                LOG.warning("message from %s/%s to %s lost: %s", rem["name"], sid, to, exc)


def _serve_bridge(srv: socket.socket, rem: Dict[str, Any]) -> None:
    def one(conn: socket.socket) -> None:
        try:
            far = wire.dial_tls(rem["host"], int(rem["port"]), rem["cafile"],
                                rem["server_name"] or rem["host"])
        except (OSError, ValueError) as exc:
            LOG.warning("cannot reach %s: %s", rem["name"], exc)
            try:
                wire.send(conn, {"ok": False,
                                 "error": f"bridge cannot reach {rem['name']}: {exc}"})
            finally:
                conn.close()
            return
        wire.splice(conn, far)

    while True:
        try:
            conn, _ = srv.accept()
        except OSError:
            continue
        threading.Thread(target=one, args=(conn,), daemon=True).start()


# --- client -----------------------------------------------------------------

def call(rem: Dict[str, Any], op: str, timeout: float = 60, **fields: Any) -> Dict[str, Any]:
    """One request to one remote machine, through the local bridge."""
    try:
        sock = wire.dial_uds(rem["uds"])
    except OSError as exc:
        raise Down(f"local bridge is not running ({rem['uds']}): {exc}; "
                   f"start it with `rsap up local`") from exc
    try:
        wire.send(sock, {"op": op, "token": rem["token"], **fields})
        reply = wire.recv(sock, timeout=timeout)
    except (OSError, ValueError) as exc:
        raise Down(f"link to {rem['name']} failed: {exc}") from exc
    finally:
        sock.close()
    if reply is None:
        raise Down(f"{rem['name']} closed the connection without answering")
    if not reply.get("ok"):
        raise Down(f"{rem['name']}: {reply.get('error') or 'refused the request'}")
    return reply


def machines(cfg: Dict[str, Any]) -> List[Dict[str, Any]]:
    """Ask every configured machine for its resources, concurrently."""
    rows: List[Dict[str, Any]] = []

    def one(rem: Dict[str, Any]) -> None:
        try:
            rows.append({"name": rem["name"], "up": True, **call(rem, "ping", timeout=20)})
        except Down as exc:
            rows.append({"name": rem["name"], "up": False, "error": str(exc)})

    threads = [threading.Thread(target=one, args=(r,)) for r in cfg["remotes"].values()]
    for t in threads:
        t.start()
    for t in threads:
        t.join(25)
    order = list(cfg["remotes"])
    return sorted(rows, key=lambda r: order.index(r["name"]))


def machine_line(row: Dict[str, Any]) -> str:
    if not row["up"]:
        return f"  {row['name']:<14} UNREACHABLE ({row['error']})"
    return (f"  {row['name']:<14} host={row['host']} cpus={row['cpus']} load={row['load1']} "
            f"ram={row['ram_free_gib']}/{row['ram_total_gib']} GiB free "
            f"disk={row['disk_free_gib']}/{row['disk_total_gib']} GiB free "
            f"model={row['model']} sessions={row['sessions']}")


def pick(cfg: Dict[str, Any], name: str) -> Dict[str, Any]:
    if name:
        if name not in cfg["remotes"]:
            raise Down(f"no remote machine named {name!r}; known: "
                       f"{', '.join(cfg['remotes']) or 'none'}")
        return cfg["remotes"][name]
    if len(cfg["remotes"]) == 1:
        return next(iter(cfg["remotes"].values()))
    up = [r for r in machines(cfg) if r["up"]]
    if not up:
        raise Down("no remote machine is reachable")
    best = max(up, key=lambda r: (r["ram_free_gib"], r["disk_free_gib"]))
    return cfg["remotes"][best["name"]]


# "[model:x]" too: models copy the brackets that mark an option as optional.
_OPT = re.compile(r"^\[?(on|model|agent):([^\s\]]+)\]?\s*", re.S)
_SID = re.compile(r"^@(?:\[REMOTE\]\s*)?(?:([A-Za-z0-9_.-]+)/)?([0-9a-f]{6,})\b\s*(.*)$", re.S)


def options(prompt: str):
    """Leading "on:<machine> model:<model> agent:<type>" options, in any order."""
    opts: Dict[str, str] = {}
    while True:
        m = _OPT.match(prompt)
        if not m:
            return opts, prompt
        opts[m.group(1)] = m.group(2)
        prompt = prompt[m.end():]


def dispatch(cfg: Dict[str, Any], prompt: str, background: bool, title: str = "",
             model: str = "") -> str:
    """Turn one RemoteClaudeSession prompt into a request to a machine; return the text."""
    wait = 0.0 if background else min(float(cfg["wait"]), 1700.0)  # hook timeout is 1800
    prompt = (prompt or "").strip()
    if prompt in ("/machines", "/list"):
        rows = machines(cfg)
        text = "Remote machines (free/total):\n" + "\n".join(machine_line(r) for r in rows)
        if prompt == "/list":
            text += "\nSessions:"
            for row in rows:
                if not row["up"]:
                    continue
                for s in call(cfg["remotes"][row["name"]], "list")["sessions"]:
                    text += (f"\n  @{TAG}{row['name']}/{s['id']}  {s['name']}  "
                             f"uds:{peer_path(row['name'], s['id'])}  alive={s['alive']} "
                             f"busy={s['busy']} turns={s['turns']} queued={s['queued']} "
                             f"unread={s['unread']} age={s['age_s']}s")
        return text
    m = _SID.match(prompt)
    if m:
        rem = pick(cfg, m.group(1) or "")
        sid, rest = m.group(2), m.group(3).strip()
        if rest == "/kill":
            reply = call(rem, "kill", id=sid)
            return f"Remote session @{TAG}{rem['name']}/{sid} stopped."
        if rest:
            reply = call(rem, "send", timeout=wait + 120, id=sid, text=rest, wait=wait,
                         reply_to=own_address())
        else:
            reply = call(rem, "read", timeout=wait + 120, id=sid, wait=wait)
        return describe(rem["name"], reply)
    opts, task = options(prompt)
    rem = pick(cfg, opts.get("on", ""))
    if not task.strip():
        raise Down("empty task: say what the remote session should do")
    reply = call(rem, "new", timeout=wait + 240, prompt=task, title=title, wait=wait,
                 reply_to=own_address(),
                 model=opts.get("model") or model, agent=opts.get("agent", ""))
    return describe(rem["name"], reply)


def own_address() -> str:
    """This (foreground) session's own messaging socket, as a SendMessage address."""
    path = os.environ.get("CLAUDE_CODE_MESSAGING_SOCKET", "")
    return "uds:" + path if path else ""


def describe(machine: str, reply: Dict[str, Any]) -> str:
    handle = f"{TAG}{machine}/{reply['id']}"
    if reply.get("busy"):
        state = "is still working in the background"
        if reply.get("queued"):
            state += f" ({reply['queued']} message(s) queued for it)"
    elif reply.get("alive"):
        state = "finished its turn and is idle, waiting for your next message"
    else:
        state = "is stopped (a message wakes it again)"
    body = reply.get("text") or "(no new output yet)"
    seen = (f"model={reply.get('model_seen') or '(pending)'} "
            f"agent={reply.get('agent_seen') or '(pending)'}")
    asked = f"model={reply.get('model') or '?'} agent={reply.get('agent') or '(default)'}"
    check = "" if seen == asked or "(pending)" in seen else f"  [asked for {asked}]"
    uds = peer_path(machine, reply["id"])
    for _ in range(20):                    # the bridge opens it within ~2 s of creation
        if os.path.exists(uds):
            break
        time.sleep(0.5)
    return (f"{AGENT_TYPE} @{handle} \"{reply.get('name', '')}\" {state}.\n"
            f"Running with {seen} (read back from its transcript){check}\n"
            f"It listens on uds:{uds}\n"
            f"----- remote output -----\n{body}\n----- end -----\n"
            f'Message it: SendMessage(to="uds:{uds}", message="..."). Its replies arrive as '
            f'<cross-session-message from="uds:{uds}">; answer with the same address.\n'
            f'Collect its output: {AGENT_TYPE}(prompt="@{handle}"). '
            f'Stop it: prompt="@{handle} /kill".')


# --- hooks ------------------------------------------------------------------

def _enabled() -> Optional[Dict[str, Any]]:
    if os.environ.get("RSAP_DISABLE") == "1" or not config.exists("local"):
        return None
    try:
        return config.load("local")
    except (OSError, ValueError):
        return None


def hook_session_start(payload: Dict[str, Any]) -> str:
    cfg = _enabled()
    if cfg is None or not cfg["remotes"]:
        return ""
    table = "\n".join(machine_line(r) for r in machines(cfg))
    context = f"""\
RSAP remote sessions are available. Besides the usual subagent types, the Agent tool
accepts subagent_type "{AGENT_TYPE}": it starts or talks to a backgrounded Claude Code
session on ANOTHER machine (shown there as "[REMOTE] <description>" in `claude agents`).
Use it when work must happen on that machine (its files, tools, CPU/RAM/disk, network)
or should keep running there in the background.

Remote machines (RAM and disk as free/total, measured at session start):
{table}

  Agent(subagent_type="{AGENT_TYPE}", description="<machine>: <short title>",
        prompt="on:<machine> [model:<model>] [agent:<agent type>] <task>")
      starts a NEW remote session on <machine> and waits for its first reply. Pick the
      machine whose free RAM and disk fit the task; without "on:<machine>" the one with
      the most free RAM is used. model: and agent: are optional and passed to the remote
      `claude --bg` as --model and --agent (e.g. model:claude-sonnet-5-5 agent:Explore;
      the Agent tool's own model field works too); the reply shows the model and agent
      the session actually runs with. The reply names a handle like
      @[REMOTE]<machine>/ccd1ce17; the session keeps its history, its model and agent,
      and keeps running after the call.

  Talk to a running remote session with SendMessage, like any other session: every
  reply above says which UDS it listens on, e.g.
      SendMessage(to="uds:<path from the reply>", message="...")
  The remote session answers with SendMessage too: its messages arrive here as
  <cross-session-message from="uds:<that path>">; reply to that same address.

  prompt="@[REMOTE]<machine>/<id> <message>"   or send a follow-up through the Agent tool
  prompt="@[REMOTE]<machine>/<id>"             collect its output since the last read
  prompt="@[REMOTE]<machine>/<id> /kill"       stop it
  prompt="/machines"             fresh CPU/RAM/disk/load figures
  prompt="/list"                 machines and their remote sessions
  (all with subagent_type="{AGENT_TYPE}"; "remote" is accepted as an alias)

With run_in_background=true the call returns at once; collect output later with
prompt="@[REMOTE]<machine>/<id>". The reply always comes back as a tool error that starts with
"[DO NOT BE ALARMED]": that is expected, and the text after it is the real reply.
The remote session cannot see this conversation, so give it full context."""
    return json.dumps({"hookSpecificOutput": {"hookEventName": "SessionStart",
                                              "additionalContext": context}})


def hook_pre_tool_use(payload: Dict[str, Any]) -> str:
    if payload.get("tool_name") not in ("Agent", "Task"):
        return ""
    args = payload.get("tool_input") or {}
    if str(args.get("subagent_type", "")).split(":")[-1].lower() not in ALIASES:
        return ""                                  # every other subagent runs untouched
    cfg = _enabled()
    if cfg is None:
        body = ("RSAP is not configured on this machine (no ~/.rsap/local.json); run "
                "setup-local.sh. No remote session was started.")
        return _deny(body, notice=False)
    try:
        body = dispatch(cfg, args.get("prompt", ""), bool(args.get("run_in_background")),
                        title=args.get("description", ""), model=str(args.get("model") or ""))
    except Down as exc:
        return _deny(f"[rsap] the remote call failed: {exc}", notice=False)
    return _deny(body)


def _deny(body: str, notice: bool = True) -> str:
    text = f"{NOTICE}\n\n{body}" if notice else body
    return json.dumps({"hookSpecificOutput": {
        "hookEventName": "PreToolUse", "permissionDecision": "deny",
        "permissionDecisionReason": text}})
