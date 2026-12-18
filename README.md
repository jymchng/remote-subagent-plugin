<div align="center">

<img src="https://raw.githubusercontent.com/jymchng/remote-subagent-plugin/main/assets/claude-remote-subagent-plugin-logo-transparent-bg.png" alt="RSAP logo" width="60%">

# RSAP: Remote Subagent Proxy for Claude Code

[![Claude Code plugin](https://img.shields.io/badge/Claude%20Code-plugin-D97757)](https://code.claude.com/docs/en/plugins)
[![One static Go binary](https://img.shields.io/badge/one%20static-Go%20binary-00ADD8?logo=go&logoColor=white)](https://github.com/jymchng/remote-subagent-plugin/releases)
[![Signed releases](https://img.shields.io/badge/releases-cosign%20signed-blue)](https://github.com/jymchng/remote-subagent-plugin/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-yellow)](LICENSE)

</div>

Machines running Claude Code form a **mesh**. From any session, Claude can start a background session on this
machine (`LocalClaudeSession`) or on any other machine (`RemoteClaudeSession`), and any session can message any
other with Claude Code's own `SendMessage`.

> **Linux, amd64 and arm64.** Every machine in a mesh can run code on every other: add only machines you trust equally.

## Install

You need Linux, `curl`, and [Claude Code](https://docs.claude.com/en/docs/claude-code/setup) (`claude`) on each machine.

**Machine 1** (creates the mesh):

```bash
curl -fsSL https://raw.githubusercontent.com/jymchng/remote-subagent-plugin/main/scripts/install.sh \
  | bash -s -- --yes --name box1 --host <ADDRESS-OTHERS-USE-TO-REACH-THIS-MACHINE>
```

It downloads the binary, checks its SHA-256 (and the cosign signature if `cosign` is installed), installs the
Claude Code plugin, starts the daemon, and **prints the exact command for the next machine**.

**Every other machine**: paste that printed command. It carries a one-time join token and looks like:

```bash
curl -fsSL https://raw.githubusercontent.com/jymchng/remote-subagent-plugin/main/scripts/install.sh \
  | bash -s -- --yes --name box2 --token <TOKEN>
```

Machines must reach each other on TCP ports `7777` (mesh) and, to join, `7778` on machine 1.
To pin a release instead of taking the latest, add `--version vX.Y.Z`.

## Use

Start `claude` on any machine. The plugin tells the model what exists; ask for what you want:

> *"Start a RemoteClaudeSession on box2 that builds the URL shortener, then tell me when it replies."*

Replies name the session's address (`uds:…`); the model messages it with `SendMessage`, and the session replies
the same way. The tool result begins with `[DO NOT BE ALARMED]`: a hook can only return text by blocking the
call, so Claude Code labels it an error. No local subagent runs.

| command | does |
|---|---|
| `rsap mesh ls` · `rsap ls` | machines · every session in the mesh |
| `rsap spawn local\|remote "<prompt>"` | start a session (`--machine NAME\|auto`, `--model`, `--name`, …) |
| `rsap send <address> "<text>"` · `rsap stop <address>` | message · stop a session |
| `rsap status` · `rsap doctor` | health · self-checks (`--wire`, `--fix`) |
| `rsap upgrade` | update to the latest release (checksum and signature checked; the daemon restarts) |
| `rsap uninstall` | remove binary, service, plugin (`--purge` also deletes `~/.rsap`, the mesh identity) |

Plugin only, from a checkout: `claude --plugin-dir /path/to/remote-subagent-plugin` (needs `rsap` installed).

## Evidence

Run on **two GitHub Codespaces** (separate hostnames, linked through tunnels because Codespaces cannot reach each
other), Claude Code 2.1.339, model `gpt-6-luna`. Each machine's foreground `claude` started three
`RemoteClaudeSession` sessions on the other.

| | |
|---|---|
| alpha starts three sessions on beta | ![](evidences/01-alpha-spawns-three-remote-sessions-on-beta.png) |
| beta starts three sessions on alpha | ![](evidences/02-beta-spawns-three-remote-sessions-on-alpha.png) |
| alpha's `claude agents` and `rsap ls` | ![](evidences/03-alpha-claude-agents-and-rsap-ls.png) |
| beta's `claude agents` and `rsap ls` | ![](evidences/04-beta-claude-agents-and-rsap-ls.png) |
| `rsap mesh ls` on both machines; a file a remote session wrote on beta | ![](evidences/05-mesh-and-remote-file.png) |

> **Messaging between sessions was tested but not recorded.** `SendMessage` in both directions, replies across the
> mesh, and a remote session writing a file at a foreground session's request were all exercised in that run and
> read from terminal captures; only the spawning, the session lists and the mesh state were saved as screenshots.
> Recorded runs of the messaging are planned for a later release. Caveats of that run: the gateway rejected fields Claude Code
> sends, so a small shim (`tools/stripproxy.py`) sat in front of it, and a reply sometimes needed several attempts (up
> to five) because Claude Code's auto-mode safety check, which calls the same model, failed until the shim stripped
> `stop_sequences`. Details: [prds/PARITY.md](prds/PARITY.md).

## How it works

```
claude ─hook─▶ rsap daemon ══ mTLS, one link per machine pair ══ rsap daemon ─▶ claude --bg
```

Every machine runs the same `rsap` daemon. A `SendMessage` to `uds:…/<machine>-<id>.sock` goes to a socket the
local daemon keeps for each session, over the mesh to the machine that owns the session, and into that session's
own messaging socket. Delivery is ordered and survives restarts of either side.

## Known limits

- Linux only (amd64, arm64); not tested on macOS or Windows.
- Every machine links to every other, which suits a handful of machines. Messages, registry updates and spawn/stop
  calls can go through up to two other machines when there is no direct link. Any mesh member is trusted.
- Performance, measured on a 4-vCPU Codespace: delivery between two machines is one message at a time, so
  aggregate throughput is about 1,600 msg/s across 5 machines (target 100,000) and p99 latency reaches about
  0.8 s under load (target 10 ms over RTT); an idle daemon with 5,000 local sessions uses 12% CPU. A 50-machine
  mesh has not been shown. Spool, link, lookup, spawn and convergence targets are met. Details:
  [docs/PERFORMANCE.md](docs/PERFORMANCE.md).
- Machine certificates last 90 days. Version 2.0.0 does not renew them, so a mesh made with it stops linking after 90
  days; later versions renew after 60 while the founder (the machine that made the mesh) is reachable.
- Claude Code drops cross-session messages sent faster than about one per second, so a sender must pace itself.
- No independent security review yet; the threat review in [prds/WAVE4-security.md](prds/WAVE4-security.md) was done
  by the project's own agents.

## Trust model

Membership of the mesh is the only gate. Machines authenticate each other with mutual TLS under the mesh's own CA,
and a machine joins with a short-lived, single-use token. **Every machine in a mesh can make every other machine run
`claude` with an arbitrary prompt in auto permission mode**: remote code execution by design. Add only machines you
trust equally, and keep `~/.rsap` private (it holds the machine's key, and on machine 1 the CA key).
Every spawn, stop, join, revocation and alias change is recorded in `~/.rsap/audit.log`.
`rsap uninstall --purge` removes a machine's identity. Design: [prds/04-mesh-pki-and-join.md](prds/04-mesh-pki-and-join.md),
[prds/22-security-model.md](prds/22-security-model.md).

Changes: [CHANGELOG.md](CHANGELOG.md).
