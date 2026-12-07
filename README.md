# RSAP: Remote Subagent Proxy for Claude Code

[![Claude Code plugin](https://img.shields.io/badge/Claude%20Code-plugin-D97757)](https://code.claude.com/docs/en/plugins)
[![Python 3.8+](https://img.shields.io/badge/python-3.8%2B-3776AB?logo=python&logoColor=white)](https://www.python.org/)
[![Dependencies: none](https://img.shields.io/badge/dependencies-stdlib%20only-brightgreen)](rsap/)
[![Transport: UDS ⇄ TLS ⇄ UDS](https://img.shields.io/badge/transport-UDS%20%E2%87%84%20TLS%20%E2%87%84%20UDS-blue)](#how-it-works)
[![License: MIT](https://img.shields.io/badge/license-MIT-yellow)](LICENSE)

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

## 3. Use it

Start `claude` on A. A SessionStart hook lists the remote machines (CPU, free RAM,
free disk), and the model calls the Agent tool with `subagent_type: "RemoteClaudeSession"`:

| prompt | does |
|---|---|
| `on:gpu1 [model:<m>] [agent:<type>] <task>` | start a `[REMOTE]` background session on `gpu1` |
| `@[REMOTE]gpu1/<id> <message>` | send a follow-up (queued if it is still working) |
| `@[REMOTE]gpu1/<id>` | collect its output since the last read |
| `@[REMOTE]gpu1/<id> /kill` | stop it |
| `/machines` · `/list` | resources · sessions |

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

On each machine, check with `~/.rsap/plugin/bin/rsap status`; logs are in `~/.rsap/*.log`.
Changes are listed in [CHANGELOG.md](CHANGELOG.md).
