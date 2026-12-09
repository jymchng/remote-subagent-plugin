<div align="center">

<img src="https://raw.githubusercontent.com/jymchng/remote-subagent-plugin/main/assets/claude-remote-subagent-plugin-logo-transparent-bg.png" alt="RSAP logo" width="80%">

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

## v2 (Go mesh): pre-release

A rewrite in Go is replacing this Python version. It is a **mesh**: every machine runs the same
`rsap` daemon, any session can start a `LocalClaudeSession` or a `RemoteClaudeSession` on any machine,
and any session can `SendMessage` any other. It ships as one static binary
(Linux, amd64 and arm64) from [GitHub Releases](https://github.com/jymchng/remote-subagent-plugin/releases),
so it needs no Python.

> **Pre-release.** `v2.0.0-rc2` is published as a GitHub pre-release: signed, with an SBOM, and installed by
> the commands below. It has not been run against a real v1 install. Known limits: see [prds/WAVE2.md](prds/WAVE2.md) (three performance targets are not met) and
> [prds/PARITY.md](prds/PARITY.md).

First machine (it becomes the mesh's certificate authority):

```bash
curl -fsSL https://raw.githubusercontent.com/jymchng/remote-subagent-plugin/main/scripts/install.sh \
  | bash -s -- --yes --version v2.0.0-rc2 --name gpu1 --listen 0.0.0.0:7777 --host 203.0.113.7
```

`--version` is pinned because the installer's default, `latest`, follows GitHub's "latest release" link, which
skips pre-releases (checked: it answers 404 for this repository); pin it until a stable release exists.
With `cosign` installed the installer also checks the signature of `SHA256SUMS`.

It prints the exact command for the next machine, which carries a one-time join token. Mesh members
must reach each other on the mesh port (`7777`) and the first machine on the port above it (`7778`) to join.
Then, in Claude Code, `RemoteClaudeSession(...)` picks a machine, or you name one with `--machine`.
Every machine in a mesh can run code on every other: add only machines you trust equally.

Existing v1 users: `rsap migrate --dry-run` shows what it would do, `rsap migrate` moves a machine over, and
`rsap migrate --rollback` undoes it. The old `setup-*.sh` scripts still work and print a notice.

Update with `rsap upgrade --version 2.0.0-rc2` (checksum and signature checked, the daemon restarts, the mesh
identity is kept). Remove with `rsap uninstall` (`--purge` also deletes `~/.rsap`, including the mesh identity).

Useful commands: `rsap mesh ls`, `rsap ls`, `rsap spawn local|remote`, `rsap send`, `rsap stop`,
`rsap doctor` (`--wire`, `--fix`, `--hooks FILE`), `rsap status`.

## v1 (Python)

The rest of this file describes the Python version.

## Requirements

- Python 3.8 or later, `curl` and `openssl` on both machines.
- Claude Code (`claude`) installed and logged in (or pointed at your gateway) on both machines.
  Without it, the setup scripts stop and print install steps.
- B's TLS port (default `8443`) reachable from A.

### Supported operating systems

RSAP currently supports **Linux** on both the local machine (A) and the remote machine (B).

macOS and Windows are not officially supported at this time. The setup scripts and runtime depend on Unix-specific functionality, including Unix domain sockets, Bash, process management, and Linux/GNU command-line utilities.

Both machines must run a supported Linux distribution.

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

These screenshots come from a real run of the v2 pre-release on **two GitHub Codespaces** (two separate
machines, each with its own hostname), with Claude Code 2.1.339 and `gpt-6-luna`. Each machine runs the same
`rsap` daemon; they are joined with `rsap mesh init` and a one-time join token. (A Codespace cannot dial another
Codespace, so the test linked them through the author's machine with two tunnels; RSAP itself is unchanged.)
Each machine has an interactive foreground `claude`, and each started several `RemoteClaudeSession` sessions on
the other.

| | |
|---|---|
| 1. On **alpha**, one foreground `claude` starts three `RemoteClaudeSession` sessions on machine **beta** and gets `ONE TWO THREE` back | ![](evidences/01-alpha-spawns-three-remote-sessions-on-beta.png) |
| 2. On **beta**, its foreground `claude` starts three sessions on **alpha** | ![](evidences/02-beta-spawns-three-remote-sessions-on-alpha.png) |
| 3. alpha's own `claude agents`: only the `[REMOTE]` sessions beta started here; `rsap ls` shows every session on both machines | ![](evidences/03-alpha-claude-agents-and-rsap-ls.png) |
| 4. beta's `claude agents`, the other half | ![](evidences/04-beta-claude-agents-and-rsap-ls.png) |
| 5. `rsap mesh ls` from both machines, and a file written on beta by a remote session that alpha's foreground had asked, with `SendMessage`, to write it | ![](evidences/05-mesh-and-remote-file.png) |

Not in the screenshots, but observed in the same run: alpha's foreground sent `SendMessage` to its three sessions on
beta and got replies back across the mesh from all three (one at a time: the first round produced only one reply,
because the auto-mode safety check, which calls the same model, was refused by the test gateway with
`Unsupported parameters: stop_sequences` until the test shim stripped that field). beta's foreground did the same
with two sessions on alpha, and both replied.
