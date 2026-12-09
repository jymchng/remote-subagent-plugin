# AGENTS.md

Guidance for coding agents working on RSAP, the Remote Subagent Proxy plugin for
Claude Code. `REQUIREMENTS.md` lists every requirement it must meet; read it first.

## Two implementations (v2 is a pre-release)

| | v1 (Python) | v2 (Go mesh) |
|---|---|---|
| code | `rsap/` | `cmd/rsap`, `internal/` |
| shape | machine A talks to machines B through bridges | every machine runs the same daemon; any session can spawn on, and `SendMessage`, any other |
| install | `scripts/setup-{local,remote}.sh` (now deprecation shims that forward to `install.sh`) | `scripts/install.sh`: downloads a signed GitHub release binary |
| tests | `tests/test_transport.py`, `tests/e2e.sh` | `go test -race ./...`, `tests/install_test.sh`, `tests/launcher_test.sh`, `tests/w1_*.sh`, `tests/w2_*.sh` |

`bin/rsap` is the switch: it runs the Go binary when `$RSAP_HOME/pki/machine.crt` exists and the
binary is installed (`~/.local/bin/rsap`, then PATH), and the Python package otherwise. So a v1
machine stays v1 until `rsap migrate` or `rsap mesh init|join` runs. `prds/` holds the design
(PRDs, `DECISIONS.md`, `WAVES.md`, `PARITY.md` with the build list for retiring v1).

### v2 layout (`internal/`)

| package | role |
|---|---|
| `entity`, `registry` | session identity (`machine/id`, alias) and the in-memory table with Watch |
| `wire` | Claude Code cross-session message lines (parse, rewrite `from`) |
| `router`, `peers` | sharded delivery; one silent UDS per session under `~/.rsap/peers/` (`Peers.Ensure` makes a socket exist before a reply names it) |
| `discover`, `inventory`, `spawn` | find sessions, report CPU/RAM/disk, start `claude --bg` (resource guard: 512 MiB RAM and disk) |
| `hook` | PreToolUse (http or command) and SessionStart (command only); `control.go` is `/machines`, `/list`, `@x /kill` |
| `pki`, `link`, `meshproto`, `spool`, `rpc`, `mesh` | mesh CA and one-time join tokens, mTLS multiplexed priority link, durable pebble queue with receiver dedup, spawn/stop RPC, ordered at-least-once delivery |
| `daemon` | wires everything; the admin socket opens last, so `rsap up` means ready |
| `migrate` | v1 to v2 and back (`rsap migrate [--dry-run|--rollback]`) |
| `cli` | every `rsap` command, including `upgrade` and `uninstall`; `MachineName()` is `RSAP_MACHINE`, else the mesh identity's name, else the hostname |

### v2 rules

- Go stdlib plus pebble and `golang.org/x/*` only; static binaries (`CGO_ENABLED=0`).
- Releases: push tag `vX.Y.Z` equal to `.claude-plugin/plugin.json`'s version. `release.yml` builds
  four targets on runners (never cross-compile locally), builds twice and compares
  (`-buildvcs=false` is what keeps that stable), signs `SHA256SUMS` with cosign keyless, attaches an
  SBOM. A tag with a suffix (`-rc1`) is a pre-release, which GitHub's `releases/latest` skips, so
  `install.sh` and `rsap upgrade` need `--version` until a stable release exists.
- CI actions are pinned to commit SHAs. `go.mod` pins a `toolchain` that govulncheck accepts: raise it
  when govulncheck names a newer fixed version.
- A fix for a bug gets a test that fails when the fix is reverted (mutation check).
- Tests run the real binary and need free disk (the spawn guard refuses under 512 MiB); `internal/cli`
  tests skip on a nearly full temp dir.
- Peer sockets never write a reply line (Claude's SendMessage would report a timeout).
- Claude Code drops cross-session messages sent faster than about 1/s (`prds/WAVE2.md`).

## v1 (Python) notes: the rest of this file

## What it is

A foreground Claude Code session on machine A uses the Agent tool with
`subagent_type: "RemoteClaudeSession"` (`"remote"` also works) to start and talk to
backgrounded Claude Code sessions on remote machines B:

```
hook (A) ─UDS local-<machine>.sock─▶ bridge A ══TLS/TCP══▶ bridge B ─UDS remote.sock─▶ server B ─▶ claude --bg
```

- `hooks/hooks.json` has a SessionStart hook, which describes the machines and how to
  call them, and a PreToolUse hook on `Agent|Task`.
- The PreToolUse hook **answers the call itself and always denies it**. No local
  subagent ever runs. The reply text goes in `permissionDecisionReason` and starts
  with `[DO NOT BE ALARMED]`. This is deliberate (see REQUIREMENTS.md 6–7).
- Claude Code labels an Agent call by its `subagent_type`. That is the only way the
  call shows as `RemoteClaudeSession(...)`: a hook cannot rename a tool, and a deny's
  `updatedInput` is not rendered.

## Layout

| path | role |
|---|---|
| `rsap/wire.py` | NDJSON frames, UDS/TLS sockets, byte splice (bridges never parse frames), and Claude Code cross-session message lines. |
| `rsap/config.py` | `~/.rsap/local.json` (named remotes) and `~/.rsap/remote.json`. `RSAP_HOME` overrides `~/.rsap`. |
| `rsap/remote.py` | Machine B: `Server`, `Session` (one `claude --bg` session), resources (CPU/RAM/disk), TLS front door. |
| `rsap/local.py` | Machine A: bridge, peer sockets and inbox poller (SendMessage), `call()`, prompt grammar (`dispatch`), hooks. |
| `rsap/__main__.py` | CLI: `up/down/restart/serve/status/ping/ask/hook/trust/configure`. |
| `bin/rsap` | Launcher: `python3 -m rsap` with this checkout on `PYTHONPATH` and `PYTHONSAFEPATH=1`, so the current directory is never imported from. |
| `scripts/setup-{local,remote}.sh` | Installers. They must keep working when piped: `curl -fsSL … \| bash -s -- …`. |

## Facts about `claude --bg` that the code relies on

Each of these was verified against Claude Code 2.1.337:

- Every session has a messaging socket: `messagingSocketPath` in
  `~/.claude/sessions/<pid>.json`, and `$CLAUDE_CODE_MESSAGING_SOCKET` in its tools. It
  takes NDJSON lines `{"msgV":1,"type":"user","from":"uds:…","message":{…
  "<cross-session-message from=\"uds:…\">…"}}`. `SendMessage(to="uds:<any socket>")`
  writes such a line to that socket, and the receiver replies to `from`. RSAP rewrites
  `from` at each hop (`wire.rewrite_from`) to a socket on the receiver's machine:
  A's peer socket `~/.rsap/peers/<machine>-<id>.sock` or B's return socket
  `~/.rsap/peers/a-<hash>.sock`. No `crossSessionInbound` setting is needed.
- `claude --bg --name "[REMOTE] …" --permission-mode auto … "<prompt>"` prints
  `backgrounded · <8-hex id>`. `claude agents --json --all` maps that id to the
  full `sessionId`, and gives `pid`, `status` (busy/idle) and `state`.
- A **running** background session (even an idle one) cannot take a resumed message:
  `--resume` starts a *copy*. Passing any flags with `--resume` also makes a copy.
  To deliver a message: `claude stop <id>`, **wait until the pid is gone**, then
  `claude --bg --resume <full-uuid> "<msg>"` with no other flags. That wakes the same
  session with its saved options.
- `--model M --agent A` on `claude --bg` are saved with the session. Its transcript
  records them as `requestedModel` and `agentSetting`, and replies report those values
  back. `--bg` refuses `-p`/`--print`.
- Sessions are addressed as `@[REMOTE]<machine>/<id>`. The old `@<machine>/<id>`
  form is still accepted.
- A turn has finished when the transcript
  (`~/.claude/projects/*/<uuid>.jsonl`) contains one more
  `{"type":"system","subtype":"turn_duration"}` record.
- `claude agents --json` takes seconds on a busy machine. `remote.Claude.agents()`
  caches it briefly and shares one call between threads. `ping` must never call it,
  or A reports the machine as unreachable.
- `claude stop` returns before the process has exited. `rsap down` likewise has to
  tolerate a daemon that is already gone.
- The gateway environment travels in `--settings ~/.rsap/claude-settings.json`,
  because the background service may have started without it.

## Rules

- Standard library only, Python ≥ 3.8. No third-party packages.
- Every hook must do nothing for tool calls that are not ours, and on machines without
  `~/.rsap/local.json`. Remote sessions run with `RSAP_DISABLE=1`, so they never
  proxy onward.
- Keep the README short: setup on each machine, then usage.
- With every change, update `CHANGELOG.md` (under `[Unreleased]`) and any of
  `REQUIREMENTS.md`, `AGENTS.md`, `CLAUDE.md` and `README.md` that it affects.
  Bump `version` in `.claude-plugin/plugin.json` when releasing.
- Never write to the real `~/.claude.json` or `~/.rsap` in tests. Set `HOME` and
  `RSAP_HOME` to a throwaway directory.

## Testing

Use Claude Code against `http://localhost:4000` with model `gpt-6-luna`
(`ANTHROPIC_AUTH_TOKEN=dummy`).

- `python3 -m unittest tests/test_transport.py` takes seconds and needs neither
  Claude nor a network. It covers the link, the token, certificate pinning, the hook
  decisions, the prompt grammar and cross-session message lines.
- `tests/e2e.sh [WORKDIR]` (default `~/.cache/rsap-e2e`, ports 18441 and 18442) stands
  up two remote machines and one local machine on this host, each with a throwaway
  HOME, using the real setup scripts with `--yes`. It then checks:
  - CLI round trips, with the session remembering what it was told;
  - exactly one `[REMOTE]` session in the remote machine's `claude agents`;
  - `agent:Explore` and `model:` applied, and confirmed from the transcript;
  - a real foreground `claude -p` that starts a `RemoteClaudeSession`, sends it a
    follow-up and gets both answers back.
  - a SendMessage line written to a remote session's peer UDS on A, and the
    remote session's own `SendMessage` reply arriving back with `from` set to that
    peer socket.

  It wipes `WORKDIR`, so never edit `tests/e2e.sh` while it runs; bash reads the
  script as it goes.
