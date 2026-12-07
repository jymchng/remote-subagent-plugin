<div align="center">

# RSAP: Remote Subagent Proxy for Claude Code

[![Claude Code plugin](https://img.shields.io/badge/Claude%20Code-plugin-D97757)](https://code.claude.com/docs/en/plugins)
[![Python 3.8+](https://img.shields.io/badge/python-3.8%2B-3776AB?logo=python&logoColor=white)](https://www.python.org/)
[![Dependencies: none](https://img.shields.io/badge/dependencies-stdlib%20only-brightgreen)](rsap/)
[![Transport: UDS ⇄ TLS ⇄ UDS](https://img.shields.io/badge/transport-UDS%20%E2%87%84%20TLS%20%E2%87%84%20UDS-blue)](#how-it-works)
[![License: MIT](https://img.shields.io/badge/license-MIT-yellow)](LICENSE)

</div>

With RSAP, a Claude Code session on your machine (**A**) can start backgrounded
Claude Code sessions on other machines (**B**) and keep a conversation going with
them. The model chooses a machine by its free RAM and disk, then calls
`RemoteClaudeSession(...)`.

## Requirements

- Python 3.8 or later, `curl` and `openssl` on both machines.
- Claude Code (`claude`) installed and logged in (or pointed at your gateway) on both machines.
  Without it, the setup scripts stop and print install steps.
- B's TLS port (default `8443`) reachable from A.

## 1. Remote machine (B)

```bash
curl -fsSL https://raw.githubusercontent.com/jymchng/remote-subagent-plugin/main/scripts/setup-remote.sh | bash
```

The script asks for each value and offers a default. Add `-s -- --yes` to skip the
questions and accept every default:

```bash
curl -fsSL https://raw.githubusercontent.com/jymchng/remote-subagent-plugin/main/scripts/setup-remote.sh \
  | bash -s -- --yes --name gpu1 --host 203.0.113.7
```

When it finishes, it prints the **name, host, port, token and cert-b64**, plus the
full command to run on A.

## 2. Local machine (A)

Paste the command that B printed. Run it once for each remote machine:

```bash
curl -fsSL https://raw.githubusercontent.com/jymchng/remote-subagent-plugin/main/scripts/setup-local.sh \
  | bash -s -- --name gpu1 --host 203.0.113.7 --port 8443 --token <TOKEN> --cert-b64 <CERT_B64>
```

Run it with no flags and it asks for each value. `--yes` asks nothing. The script
installs the plugin into Claude Code and marks your project folders as trusted
(`--project DIR`).

## 3. Install the plugin in Claude Code (A)

`setup-local.sh` already does this step. Do it yourself if you ran the script with
`--no-install`, or to install for another user.

Only machine A needs the plugin. B runs plain `claude --bg` sessions.

**Inside Claude Code**, type:

```text
/plugin marketplace add jymchng/remote-subagent-plugin
/plugin install rsap@rsap
```

Then restart Claude Code so the plugin's hooks load.

**From a shell**:

```bash
claude plugin marketplace add jymchng/remote-subagent-plugin
claude plugin install rsap@rsap
claude plugin list                # shows rsap@rsap, enabled
```

| task | command |
|---|---|
| update | `claude plugin marketplace update rsap && claude plugin update rsap@rsap` |
| turn off / on | `claude plugin disable rsap@rsap` · `claude plugin enable rsap@rsap` |
| remove | `claude plugin uninstall rsap@rsap` |
| try a checkout without installing | `claude --plugin-dir /path/to/remote-subagent-plugin` |

The plugin's hooks call the bridge that `setup-local.sh` starts. Run that script
(section 2) before using the plugin. Check the bridge with
`~/.rsap/plugin/bin/rsap status`.

## 4. Use it

Start `claude` on A. A SessionStart hook lists the remote machines (CPU, free RAM,
free disk), and the model calls the Agent tool with `subagent_type: "RemoteClaudeSession"`:

| prompt | does |
|---|---|
| `on:gpu1 [model:<m>] [agent:<type>] <task>` | start a `[REMOTE]` background session on `gpu1` |
| `@[REMOTE]gpu1/<id> <message>` | send a follow-up (queued if it is still working) |
| `@[REMOTE]gpu1/<id>` | collect its output since the last read |
| `@[REMOTE]gpu1/<id> /kill` | stop it |
| `/machines` · `/list` | resources · sessions |

**SendMessage works both ways.** Every reply names the UDS the remote session listens
on, for example `uds:~/.rsap/peers/gpu1-9a3be5a7.sock`. The foreground model calls
`SendMessage(to="uds:…/gpu1-9a3be5a7.sock", message="…")` as with any other session. The
remote session answers with `SendMessage` too, and its message arrives on A as
`<cross-session-message from="uds:…/gpu1-9a3be5a7.sock">`. RSAP carries each message
across, UDS ⇄ TLS ⇄ UDS, into the receiving session's own messaging socket. No setting
needs changing.

`model:` and `agent:` (for example `model:claude-sonnet-5-5 agent:Explore`) become
`--model` and `--agent` on the remote `claude --bg`. Every reply states the model and
agent that the session's transcript shows it running with.

Each reply comes back as a tool error that begins with `[DO NOT BE ALARMED]`. This
is expected: the only way a PreToolUse hook can hand text back is by blocking the
tool call. No local subagent runs. On B, the sessions show up in `claude agents` as
`[REMOTE] <title>`.

## How it works

```
claude (A) ─hook─▶ UDS ─▶ bridge A ══TLS/TCP══▶ bridge B ─▶ UDS ─▶ server B ─▶ claude --bg (auto mode)
```

A SendMessage takes the same link: A's peer socket `~/.rsap/peers/<machine>-<id>.sock`
⇒ B ⇒ the remote session's messaging socket. The remote session replies to a return
socket on B, which A's bridge drains into the foreground session's messaging socket.

On each machine, check with `~/.rsap/plugin/bin/rsap status`; logs are in `~/.rsap/*.log`.
Changes are listed in [CHANGELOG.md](CHANGELOG.md).

## Evidence

These screenshots come from a real run. The "machines" are separate HOME directories
on one host, linked over TLS on localhost, with Claude Code 2.1.337 and `gpt-6-luna`.

| | |
|---|---|
| Installing the plugin in Claude Code | ![](evidences/01-install-plugin-in-claude-code.png) |
| Setting up B | ![](evidences/02-setup-remote-machine-B.png) |
| Setting up A with what B printed | ![](evidences/03-setup-local-machine-A.png) |
| The foreground calls `RemoteClaudeSession(...)` to build a FastAPI URL shortener | ![](evidences/04-foreground-calls-RemoteClaudeSession.png) |
| B's Agents Hub shows the `[REMOTE]` background session | ![](evidences/05-agents-hub-on-B-shows-REMOTE-session.png) |
| The reply on A (4 tests passed, 98% coverage), then a follow-up to the same `@[REMOTE]` session | ![](evidences/07-follow-up-to-the-same-REMOTE-session.png) |
| A simple subagent (40+2) still runs locally | ![](evidences/08-ordinary-subagent-still-runs-locally.png) |
| `SendMessage` to the remote session's UDS, and its `SendMessage` replies, on A | ![](evidences/09-sendmessage-both-ways-A.png) |
| The same exchange seen from the `[REMOTE]` session on B | ![](evidences/10-sendmessage-both-ways-B.png) |
| An independent `pytest` of the built app on B | ![](evidences/11-independent-pytest-on-B.png) |
| B's Agents Hub after the session completed | ![](evidences/12-agents-hub-on-B-completed.png) |
| FastAPI round trip by `SendMessage`, in A's TUI: the remote session sends its results (3 passed, 95%), A answers asking for `GET /stats/{code}`, and the remote session sends back 4 passed, 97% | ![](evidences/13-sendmessage-fastapi-round-trip-A.png) |
| The same round trip seen from the FastAPI `[REMOTE]` session on B | ![](evidences/14-sendmessage-fastapi-round-trip-B.png) |
