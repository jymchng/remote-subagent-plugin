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
curl -fsSL https://rsap.cc-plugins.uvwx.ai/install.sh | sh
```

It asks for a name and for the address the other machines use. To answer up front instead:

```bash
curl -fsSL https://rsap.cc-plugins.uvwx.ai/install.sh | sh -s -- \
  --yes --name box1 --host <ADDRESS-OTHERS-USE-TO-REACH-THIS-MACHINE>
```

It downloads the binary, checks its SHA-256 (and the cosign signature if `cosign` is installed), installs the
Claude Code plugin, starts the daemon, and **prints the exact command for the next machine**.

**Every other machine**: paste that printed command. It carries a one-time join token and looks like:

```bash
curl -fsSL https://rsap.cc-plugins.uvwx.ai/install.sh | sh -s -- --token <TOKEN>
```

Machines reach each other on TCP ports `7777` (mesh) and, to join, `7778` on machine 1. A machine that accepts no
connections (a laptop behind NAT, a container) joins with `--no-listen` and dials the others. Where only SSH is open,
add `--join-via ssh://<user>@<host>`: the link then runs inside your own `ssh`.

**A machine you only reach by SSH** needs no install: `rsap ssh add gpu1 user@gpu1` on one machine of the mesh, and every
machine can start sessions there (`--machine gpu1`). It needs `sshd` and a logged-in Claude Code.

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
| `rsap spawn local\|remote "<prompt>"` | start a session (`--machine NAME\|auto`, `--model`, `--name`, …; `--allow-spawn N` lets it start sessions itself, N levels deep) |
| `rsap send <address> "<text>"` · `rsap stop\|resume <address>` | message · stop or restart a session (`stop --tree`: and all below it) |
| `rsap result <address>` · `rsap wait <address>...` · `rsap send --wait SECONDS …` | a session's last answer · wait until sessions are done · ask and print the answer |
| `rsap fetch <address>` · `rsap cp <address>:<path> <local>` · `rsap peek <address>` | bring its work into your repository as a branch · copy files · see what it is doing |
| `rsap log <address>` · `rsap log -f <address>` | the transcript of a session on any machine, as text · follow it |
| `rsap attach <address>` | open a background session of this machine in your terminal, to answer a question for permission |
| `rsap move <address> <machine>` | move an idle session to another machine, with its files and its conversation |
| `rsap machines --detail` · `rsap tail [<address>]` | each machine's resources · messages as they happen |
| `rsap alias set\|rm\|ls` · `rsap resolve` · `rsap spool ls\|purge` | rename · look up an address · queued messages |
| `rsap msg <msg_id>` · `rsap msg --from <address>` | what became of a message: queued, written, seen, dropped |
| `rsap config show\|check\|reload` · `rsap completion bash\|zsh\|fish` | settings (`~/.rsap/config.toml`), their source, reload · shell completion |
| `rsap status` · `rsap doctor` | health · self-checks (`--wire`, `--fix`) |
| `rsap ssh add\|ls\|test\|attach\|promote\|rm` | hosts without RSAP: register, check, make a member, remove (`--purge`) |
| `rsap upgrade` | update to the latest release (checksum and signature checked; the daemon restarts) |
| `rsap uninstall` | remove binary, service, plugin (`--purge` also deletes `~/.rsap`, the mesh identity) |

**Sessions that start sessions.** A started session cannot start others unless you allow it: `--allow-spawn 1` makes it a
coordinator with workers of its own, within limits on depth and number.

**Work you do not wait for.** Claude is told when a session it started is done, with the answer. `--worktree main` gives a
session its own Git worktree and branch, so several can change one repository.

**Your code on another machine.** `--repo .` gives a session a copy of your repository, uncommitted changes included, on any
machine; `rsap fetch` brings its work back as a branch and leaves your own branch and files alone.

**Other coding agents.** A session can be one of Codex, fdx, onlybash or OpenCode: `rsap spawn remote --machine box2 --with codex "<prompt>"`, or
ask Claude for "a Codex session on box2". They take and send messages like the others. See
[Other coding agents](docs/USAGE.md#other-coding-agents) for what each can do.

**[docs/USAGE.md](docs/USAGE.md)** has the rest: every option of a spawn, results and waiting, worktrees, repositories on other machines, moving sessions, the MCP tools, nesting and its limits, SSH hosts, all settings.

Plugin only, from a checkout: `claude --plugin-dir /path/to/remote-subagent-plugin` (needs `rsap` installed).

## Evidence

Run on **two GitHub Codespaces** (separate machines; their mesh ports linked through tunnels, because Codespaces
cannot reach each other), Claude Code 2.1.352, model `gpt-6-luna` through a gateway, auto mode. Both machines were
installed with the commands above (release 2.2.0); rows 9 to 11 ran with the fix that tells a started session how to
answer messages (2.3.0).

| | |
|---|---|
| alpha: the one-line install creates the mesh and prints the next machine's command | ![](evidences/01-alpha-one-line-install-creates-the-mesh.png) |
| beta: that command joins the mesh | ![](evidences/02-beta-joins-with-the-printed-command.png) |
| alpha starts three sessions on beta; each replies with beta's hostname | ![](evidences/03-alpha-starts-three-remote-sessions-on-beta.png) |
| beta starts three sessions on alpha | ![](evidences/04-beta-starts-three-remote-sessions-on-alpha.png) |
| alpha's `claude agents`: the sessions beta started there | ![](evidences/05-alpha-claude-agents.png) |
| beta's `claude agents`: the sessions alpha started there | ![](evidences/06-beta-claude-agents.png) |
| `rsap ls`: every session of both machines | ![](evidences/07-rsap-ls-every-session-in-the-mesh.png) |
| `SendMessage` from alpha to a session on beta, which writes a file there and replies | ![](evidences/08-sendmessage-round-trip-alpha-to-beta.png) |
| a session started with a plain task answers a later message | ![](evidences/09-plain-remote-session-answers-a-message.png) |
| a session on beta builds the FastAPI URL shortener and reports by message | ![](evidences/10-remote-session-builds-the-url-shortener.png) |
| on beta, `pytest --cov` run by the tester, not the model: 3 passed, 95% | ![](evidences/11-beta-pytest-coverage-and-mesh.png) |

A second run, 2.10.2 on two hosts linked by SSH alone (played as recordings on [the website](https://rsap.cc-plugins.uvwx.ai/#recordings)):

| what | terminal |
|---|---|
| a fifth machine's view of the mesh, after joining over SSH | ![](evidences/12-a-fifth-machine-joins-over-ssh.png) |
| one prompt starts sessions on three machines | ![](evidences/13-one-prompt-three-machines.png) |
| Claude asks two sessions with `SendMessage` and gets both answers | ![](evidences/14-ask-two-sessions-get-two-answers.png) |
| a session moves to another machine and still knows the code word | ![](evidences/15-a-session-moves-and-remembers.png) |
| eight machines on four computers, and the way to each | ![](evidences/16-eight-machines-on-four-computers.png) |
| one prompt starts sessions on a cloud VM and two Codespaces | ![](evidences/17-one-prompt-three-computers.png) |
| a session on each of the eight writes to the other seven: 56 of 56 arrive | ![](evidences/18-everyone-hears-everyone.png) |

> Before the 2.3.0 fix, a session's reply to a message was sometimes refused by Claude Code's auto-mode check (the
> request was carried out, the answer never sent); rows 9 to 11 show the fixed behaviour.
> The install, a second run and `rsap uninstall` are also checked on clean Linux and macOS machines after every
> release (`install-smoke.yml`).

## How it works

```
claude ─hook─▶ rsap daemon ══ mTLS, one link per machine pair ══ rsap daemon ─▶ claude --bg
```

Every machine runs the same `rsap` daemon. A `SendMessage` to `uds:…/<machine>-<id>.sock` goes to a socket the
local daemon keeps for each session, over the mesh to the machine that owns the session, and into that session's
own messaging socket. Delivery is ordered and survives restarts of either side.

## Known limits

- Sessions of fdx and onlybash were tested with the real programs and a real model, on one Linux machine and between two. Those of Codex and
  OpenCode only between two daemons on one machine and with canned model answers.
- Linux (amd64, arm64). On macOS the install, daemon and uninstall are tested in CI, sessions across machines
  are not; Windows is not supported.
- Every machine links to every other, which suits a handful of machines. Messages, registry updates and spawn/stop
  calls can go through up to two other machines when there is no direct link, messages between hosts reached by SSH through up to three. Any mesh member is trusted.
- Performance, measured on a 4-vCPU Codespace: about 10,000 msg/s across 5 machines (target 100,000), p99 latency 41 ms at
  light load (target 10 ms over RTT), and 2.9% CPU for an idle daemon with 10,000 sessions (target 1%). 25 machines have
  been shown, not 50. Details: [docs/PERFORMANCE.md](docs/PERFORMANCE.md).
- Machine certificates last 90 days. Version 2.0.0 does not renew them, so a mesh made with it stops linking after 90
  days; later versions renew after 60 while the founder (the machine that made the mesh) is reachable.
- Claude Code drops cross-session messages sent faster than about one per second, so RSAP writes to a session at most
  every 1.2 s and merges what arrives in between into one message (`delivery.interval`).
- Tested with Claude Code 2.1.332 to 2.1.358; `rsap doctor` warns outside that range. Nested spawning across two machines has
  been tested only with a stand-in for Claude Code.
- No independent security review yet; the threat review in [prds/WAVE4-security.md](prds/WAVE4-security.md) was done
  by the project's own agents.

## Trust model

Membership of the mesh is the only gate. Machines authenticate each other with mutual TLS under the mesh's own CA,
and a machine joins with a short-lived, single-use token. **Every machine in a mesh can make every other machine run
`claude` with an arbitrary prompt in auto permission mode**: remote code execution by design. Add only machines you
trust equally, and keep `~/.rsap` private (it holds the machine's key, and on machine 1 the CA key).
A host added with `rsap ssh add` gets no certificate, but any machine of the mesh can start sessions on it.
Every spawn, stop, join, revocation and alias change is recorded in `~/.rsap/audit.log`.
`rsap uninstall --purge` removes a machine's identity. Design: [prds/04-mesh-pki-and-join.md](prds/04-mesh-pki-and-join.md),
[prds/22-security-model.md](prds/22-security-model.md).

Changes: [CHANGELOG.md](CHANGELOG.md).
