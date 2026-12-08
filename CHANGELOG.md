# Changelog

All notable changes to RSAP are recorded here. Format:
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions follow
`.claude-plugin/plugin.json`.

## [Unreleased]

### Fixed
- Two threads delivering the same queued follow-up could crash a request ("closed
  the connection without answering"). `pump()` now checks the queue again under the
  lock.
- `[model:x] [agent:y]`, with the brackets the help text uses for optional parts, is
  now understood. It used to be ignored.
- A new session's name no longer starts with RSAP's reply note when no title is
  given.
- README: the logo (`assets/`, linked by its raw GitHub URL) above the title.
- README: title and badges centered in a `<div align="center">`. Requirements 32–35.
- README section 3: installing, updating, disabling and removing the plugin in Claude Code.
- Evidence replaced by screenshots 15–20 from one end-to-end run on Claude Code
  2.1.339: spawn, Agents Hub, SendMessage both ways seen from A and from B, and the
  finished FastAPI app (97% coverage). Screenshots 01–14 were removed (requirement 34);
  requirement 30 no longer asks for the local-subagent screenshot.
- `tests/e2e.sh` no longer lets its sessions reply into the Claude session that runs
  it.

## [0.4.0] - 2026-12-07

### Added
- **SendMessage across machines, both ways.** Each remote session gets a peer socket
  on A (`~/.rsap/peers/<machine>-<id>.sock`), and every reply and `/list` names it.
  `SendMessage(to="uds:<that path>")` reaches the remote session's own messaging
  socket on B. The remote session replies with `SendMessage` to a return socket on
  B; A's bridge collects those replies (B op `inbox`) and delivers them into the
  foreground session's messaging socket. They arrive there as
  `<cross-session-message from="uds:<peer socket>">`. New B ops: `deliver`,
  `inbox`. No Claude Code setting is changed.
- README: installing the plugin in Claude Code, and an Evidence section with
  screenshots in `evidences/`. Requirements 29–31.
- `tools/termshot.py`: turns a `tmux capture-pane -e` screen into a PNG, for
  `evidences/`.
- `CHANGELOG.md`, plus requirements 27 (public repo) and 28 (keep the docs current).
- `AGENTS.md`: what the `claude agents` cache and `rsap down` must tolerate, and what
  each test covers. `CLAUDE.md`: publishing notes.

### Fixed
- A turn that the API refuses (for example an unknown model) writes no
  `turn_duration` record, so B waited out the whole timeout. An API-error reply, or a
  session that `claude agents` shows as `failed`, now ends the turn. The error
  text reaches the foreground model.

## [0.3.0] - 2026-12-07

First public release: <https://github.com/jymchng/remote-subagent-plugin>.

### Added
- The foreground Claude session on A starts and talks to backgrounded Claude Code
  sessions on remote machines B, over UDS -> TLS/TCP -> UDS.
- **`RemoteClaudeSession`**: the Agent tool with `subagent_type: "RemoteClaudeSession"`
  (alias `"remote"`) is answered by a PreToolUse hook, and no local subagent runs.
  The call shows as `RemoteClaudeSession(<description>)`. The reply arrives as a
  denied call that starts with `[DO NOT BE ALARMED]`.
- **SessionStart hook**: lists every remote machine with its CPUs, load, free and
  total RAM, and free and total disk, and explains how to call it.
- **Choice of machine, model and agent type**:
  `on:<machine> model:<m> agent:<type> <task>` (options in any order; the Agent
  tool's `model` field also works). `--model` and `--agent` go to the remote
  `claude --bg`. Every reply reports the model and agent read back from the
  session's transcript (`requestedModel`, `agentSetting`).
- **Remote sessions** are `claude --bg --permission-mode auto`, named
  `[REMOTE] <title>`, and visible in the remote machine's `claude agents`. They are
  addressed as `@[REMOTE]<machine>/<id>`. A follow-up wakes the same session
  (`claude stop`, then `claude --bg --resume <uuid>`), and is queued while a turn is
  still running. Session records survive a restart of the remote daemon.
- **Several remote machines** on A, each with its own UDS socket and pinned TLS
  certificate. Each request is authenticated with a token.
- **Setup scripts** `setup-remote.sh` and `setup-local.sh`:
  - work from a checkout or via `curl -fsSL … | bash`, and install the files into
    `~/.rsap/plugin`;
  - are interactive, or silent with `--yes`;
  - check that `claude` is installed and print install steps if not;
  - mark folders trusted, and smoke-test `claude` (remote script);
  - the remote script prints every value, plus the command to run on A.
- Tests: `tests/test_transport.py` (fast, needs neither Claude nor a network) and
  `tests/e2e.sh` (two remote machines plus a real foreground `claude`).
- `README.md`, `REQUIREMENTS.md`, `AGENTS.md`, `CLAUDE.md`, MIT `LICENSE`.

### Fixed (found by the end-to-end tests before release)
- A follow-up could start a copy of the session, because `claude stop` returns before
  the process exits. Delivery now waits until the process is gone, and removes any
  copy that is still created.
- A reported every machine as unreachable on a busy host, because `ping` waited on
  the slow `claude agents`. That call is now cached, and `ping` never makes it.
- `rsap down` could crash with `ProcessLookupError`. `python3 -m rsap` could import
  the code in the current directory instead of `~/.rsap/plugin`; `PYTHONSAFEPATH=1`
  now prevents that.
