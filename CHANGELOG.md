# Changelog

All notable changes to RSAP are recorded here. Format:
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions follow
`.claude-plugin/plugin.json`.

## [Unreleased]

(`2.0.0-rc2` is the next pre-release: everything below.)

### Added
- Go v2 planning (no behaviour change; the Python implementation is untouched): 22 PRDs,
  `DECISIONS.md`, `WAVES.md` and `parity.md` in `prds/`.
- Wave 0 of the Go rewrite: Go module and `rsap version` skeleton (`cmd/`, `internal/`),
  CI workflow, golden files and tests for Claude Code's session, `agents --json` and
  `turn_duration` formats, and spike code in `spikes/` (own module). Results and the
  decisions they drive (PreToolUse over `http`, SessionStart as a command hook, eager peer
  sockets, in-tree multiplexer, `pebble` spool) are in `prds/WAVE0.md`.
- `spikes/toolinput/`: tests whether SessionStart can make the model pass extra Agent
  fields and whether `updatedInput` can add them. PRD-14 P14-R7a maps each spawn option to
  the native field (`name`, `mode`, `model`) or the prompt flag block (`machine`, the rest).
- `spikes/hookcapture/`: a plugin that records the JSON each Claude Code hook event receives,
  plus redacted payloads for 12 event/tool combinations from a real run. PRD-14 now records
  the SessionStart contract (command-only per the hooks docs) and what the payloads imply.
- Wave 1 of the Go rewrite (the Python implementation is untouched and still the shipped
  plugin): the `rsap` Go binary now runs a daemon (`rsap serve|up|down|status|ls|send|hook`)
  that serves `Agent(subagent_type="LocalClaudeSession")` through an HTTP PreToolUse hook and a
  command SessionStart hook, starts durable `[LOCAL]` `claude --bg` sessions, and routes
  `SendMessage` between any local sessions through per-session peer sockets. New packages:
  `entity`, `registry`, `wire`, `router`, `peers`, `discover`, `inventory`, `spawn`, `hook`,
  `daemon`, `cli`. `tests/w1_e2e.sh` runs it against real Claude Code. Results and open items are in `prds/WAVE1.md`.
- `rsap doctor --wire` (checks the session-file fields discovery relies on, the cross-session line
  parse/rewrite, and a real router delivery) and `rsap doctor --fix` (permissions, stale pid/port
  files, and an `http` SessionStart hook rewritten to a command hook with a `.bak`).
- `spikes/stallprobe/`: two C programs showing the ~70 ms wake-up stalls on the test host are not
  caused by Go.
- `rsap spawn local`, `rsap stop` and `rsap doctor` (with a `--hooks FILE` lint that fails on an
  `http` SessionStart hook, which Claude Code ignores). `tests/w1_interactive.sh` runs real
  interactive Claude Code in tmux: an unrelated session with no plugin is discovered and
  messaged, and a background session messages it unprompted.
- Router: inline delivery on the caller's goroutine when the destination shard is idle, a
  one-pass `wire.Scan`, pooled buffers in `peers` (about half the CPU per routed message).
- PRD notes from Wave 1 in PRD-08, 10, 11, 14, 15, 16 and 19.

- Wave 2 of the Go rewrite (the Python implementation is untouched and is still what ships): two
  machines. New packages `meshproto`, `pki` (mesh CA, join tokens, mTLS), `link` (multiplexed priority
  link), `spool` (durable pebble queue with receiver dedup), `rpc` (spawn/stop/inventory and `--machine
  auto` placement) and `mesh` (links, registry exchange, ordered at-least-once delivery, spawn RPC).
  New commands: `rsap mesh init|token|join|ls`, `rsap spawn remote`. `tests/w2_e2e.sh` runs two real
  daemons and real Claude Code; `tests/w2_shortener.sh` has a remote session build the FastAPI URL
  shortener and checks coverage with its own pytest run. Results, the missed performance targets and a finding that Claude Code
  drops cross-session messages sent faster than about 1/s are in `prds/WAVE2.md`.
- `.github/workflows/release.yml` (tag `vX.Y.Z` builds linux and darwin x amd64 and arm64 on the runners,
  checks the build is reproducible, signs `SHA256SUMS` with cosign keyless, publishes a GitHub Release) and a
  `cross-build` job in `ci.yml`. Neither has run on GitHub yet. `prds/PARITY.md` lists what remains before a
  v1 user can move to the Go version (installer, `rsap migrate`, missing v1 commands, plugin switch).
  Decisions D28 to D30 in `prds/DECISIONS.md`.
- v1 parity slice: `scripts/install.sh` (checksum-verified install from a GitHub release; the old setup
  scripts are now shims), `rsap migrate [--dry-run|--rollback]`, `rsap trust|restart|ping|install-plugin|
  install-service`, the v1 prompt commands `/machines`, `/list` and `@machine/id /kill` (which now stops
  sessions on other machines too), and a `bin/rsap` launcher that runs the Go binary on a machine with a
  mesh identity and the Python package elsewhere. README gains a v2 pre-release section. See `prds/PARITY.md`.
- `spikes/burstprobe/` (message loss with no mesh) and `spikes/stallprobe/` (host stalls).
- `v2.0.0-rc1`, the first release from `release.yml`, published as a pre-release (four static binaries,
  `SHA256SUMS` with a cosign keyless signature, a CycloneDX SBOM). The signature was verified with cosign
  against the workflow identity, and the README's install command was run against the published assets.
- `rsap upgrade [--version V] [--check] [--force]` (checksum, cosign when installed, "the new binary runs",
  atomic replace, plugin refresh, daemon restart; identity and spool untouched) and `rsap uninstall [--yes]
  [--purge]` (daemon, service, plugin, binary; keeps `~/.rsap` unless `--purge`, which refuses `$HOME`).
- `tests/readme_test.sh` runs the README's v2 install command against a local release of the checkout, then
  `upgrade` and `uninstall`, and checks that every `rsap <command>` the README names exists. The installer,
  launcher and README shell tests now run in CI with shellcheck.
- `AGENTS.md`, `CLAUDE.md` and `REQUIREMENTS.md` describe the Go layout (requirements 36 to 41).
- A real two-machine run on two GitHub Codespaces with real Claude Code and `gpt-6-luna`: each machine's foreground
  `claude` started three `RemoteClaudeSession` sessions on the other and exchanged `SendMessage` with them both
  ways. New screenshots in `evidences/` replace the Python-era ones. `tools/stripproxy.py` is the test shim for a
  gateway that rejects some of the fields Claude Code sends.

### Removed
- The hook-latency (S1) and same-machine-message-latency (S2) targets, and every macOS claim: PRD-19 rows and
  measurements, WAVE1/WAVES/PROGRESS status text, the `RSAP_LATENCY_STRICT` assertions (the tests still log the
  numbers), and the README and REQUIREMENTS text.

### Changed
- `scripts/setup-local.sh` and `scripts/setup-remote.sh` are now the deprecation shims that forward to
  `scripts/install.sh` (they used to be the v1 installers).

### Fixed
- (Go daemon, found by installing the published release) `rsap mesh init --name gpu1` followed by `rsap up`
  failed with "this machine is <hostname> but the mesh identity is for gpu1" unless `RSAP_MACHINE` was set.
  The machine name is now `RSAP_MACHINE`, else the mesh identity's name, else the hostname.
- (Go daemon, found by `TestW1EndToEnd`) a spawn reply could name a peer socket before it existed;
  `Peers.Ensure` now creates it first.
- The release workflow's build-twice check failed because the first build's `dist/` made the second build
  stamp `vcs.modified=true`; builds now use `-buildvcs=false`.
- (Go daemon) a refusal from a remote machine (alias already taken, no claude installed) was reported as
  "the session may or may not exist" because `mesh.Call` passed the link's error frame on as a transport
  error. It now comes back as that refusal, with its own code.
- (Go daemon) `claude --version` was parsed as its first word, giving `2.1.339` only by luck; it now takes
  the version number wherever it appears.
- (Go daemon, found by the live end-to-end run) `rsap up` reported the daemon ready before its mesh
  and join ports were listening, so `rsap mesh join` straight after it was refused. The admin socket is now
  opened last.
- (Go daemon, found by the live end-to-end run) peer sockets no longer write a reply line:
  Claude Code's `SendMessage` reports `Timed out sending` when it gets one, although the
  message had been delivered.
- (Go daemon) a data race between `hook.Server.Serve` and `Shutdown` that could hang a stop
  issued right after a start.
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
