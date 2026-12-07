# AGENTS.md

Guidance for coding agents working on RSAP, the Remote Subagent Proxy plugin for
Claude Code. `REQUIREMENTS.md` lists every requirement it must meet; read it first.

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
| `rsap/wire.py` | NDJSON frames, UDS/TLS sockets, byte splice. Bridges never parse frames. |
| `rsap/config.py` | `~/.rsap/local.json` (named remotes) and `~/.rsap/remote.json`. `RSAP_HOME` overrides `~/.rsap`. |
| `rsap/remote.py` | Machine B: `Server`, `Session` (one `claude --bg` session), resources (CPU/RAM/disk), TLS front door. |
| `rsap/local.py` | Machine A: bridge, `call()`, prompt grammar (`dispatch`), hooks. |
| `rsap/__main__.py` | CLI: `up/down/restart/serve/status/ping/ask/hook/trust/configure`. |
| `bin/rsap` | Launcher: `python3 -m rsap` with this checkout on `PYTHONPATH`. |
| `scripts/setup-{local,remote}.sh` | Installers. They must keep working when piped: `curl -fsSL … \| bash -s -- …`. |

## Facts about `claude --bg` that the code relies on

Each of these was verified against Claude Code 2.1.337:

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
- The gateway environment travels in `--settings ~/.rsap/claude-settings.json`,
  because the background service may have started without it.

## Rules

- Standard library only, Python ≥ 3.8. No third-party packages.
- Every hook must do nothing for tool calls that are not ours, and on machines without
  `~/.rsap/local.json`. Remote sessions run with `RSAP_DISABLE=1`, so they never
  proxy onward.
- Keep the README short: setup on each machine, then usage.
- Never write to the real `~/.claude.json` or `~/.rsap` in tests. Set `HOME` and
  `RSAP_HOME` to a throwaway directory.

## Testing

Use Claude Code against `http://localhost:4000` with model `gpt-6-luna`
(`ANTHROPIC_AUTH_TOKEN=dummy`). `tests/e2e.sh` stands up two remote machines and one
local machine on this host under a throwaway HOME, using the real setup scripts.
Then it drives remote sessions through the CLI and through a real foreground
`claude -p`.
