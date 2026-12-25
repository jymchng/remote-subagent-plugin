# Changelog

All notable changes to RSAP are recorded here. Format:
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions follow `.claude-plugin/plugin.json`.

## [Unreleased]

### Added
- One call can start several sessions (PRD-30), from the Agent tool, `rsap spawn` and the MCP server: `--count 4` with the same task, or `--each "linux|darwin"` and
  `--each-file <file>` with one per item, where `{item}` and `{index}` in the task are replaced. One reply lists them all. The whole call is checked against the caller's
  rights and budgets and the room on the machines before the first session starts. `--spread machine` puts them on as many machines as it can.
- Groups of sessions: `--group <name>`, or the name of the call that started them. `@group:<name>` takes messages for all of them, and works with
  `rsap send`, `wait`, `result` and `stop`, with `/result`, `/kill` and `/wait`, and in the MCP tools. `rsap group ls|add|rm` shows and changes groups. A mesh with older machines keeps
  working; a session on one of those can be in a group but cannot write to it.
  A session can stop only a group whose members it started; `rsap stop @group:<name>` asks and stops all.
- Settings `spawn.max_count` (16) and `group.gc_after` (24h). `rsap wait --all` is the default, spelled out.

### Changed
- A broadcast (`@all`, `@machine:<name>`) whose messages were all queued says `queued` and no longer `partial`, and one that reached only some says which it missed and why.

### Fixed
- `SendMessage` to an alias, to `@all` or to `@machine:<name>` never worked from a Claude Code session, although RSAP recommended the first: Claude Code refuses an
  address with an `@`, one that begins with `~`, and a symlink. These sockets now have names that it takes, `alias:<alias>.sock`, `all.sock` and `machine:<name>.sock`, as
  groups have with `group:<name>.sock`. Every address that RSAP prints is one of these, with its whole path. The names with `@` stay for scripts.
- An answer to a notice from RSAP itself could not be sent, for the same reason.
- `rsap msg` never said `seen` for a message from `rsap send`, or any other without an ID of its own, to a session of another machine. The other machine had given it a new ID.
- `rsap spawn local`, and `--machine auto` when it chose this machine, failed with `not_trusted` in a shell without `--cwd`, unless `~/.rsap/work` had been
  trusted by hand. Such a session now gets a trusted directory of its own, `~/.rsap/work/<alias>`, as sessions of other machines do.

## [2.15.0] - 2026-12-25

### Added
- Sessions that stop by themselves (PRD-26), when you ask for it: `--timeout 2h`, `--idle-stop 30m` (a message wakes the session again) and
  `--max-turns 5`, for `rsap spawn`, the Agent tool and the MCP server, and for every coding agent. The session that started it is told why.
  `rsap policy show|set` shows and changes them, and `rsap ls` shows when a session will be stopped.
- `session.max_running`: how many sessions started by RSAP may run on a machine. One more stops the one idle longest, or fails with
  `machine_full`; automatic placement then tries the next machine.
- `rsap gc [--dry-run] [--ignored] [--older-than 7d]` removes what stopped sessions left: their entry, and the work directory if RSAP made it. Work that is
  not committed or not fetched is kept and named, and so are files that Git ignores, unless you add `--ignored`. `rsap stop --keep-workdir` keeps a directory for good.
- Settings `session.default_timeout`, `session.default_idle_stop`, `session.max_running` and `session.gc_after`, all off by default.
- CI measures test coverage over the whole module, processes that tests start included (`tools/coverage.sh`, job `coverage`), and prints it per
  package.

### Changed
- A message to another machine costs the daemons less than half the CPU (303 to 133 µs, both ends; PRD-39, `docs/PERFORMANCE.md`). Machines that both have
  this version exchange batches in a binary form; with an older one they use the form it knows.
- CI runs of a pull request are cancelled when a newer push replaces them.
- `rsap doctor` and discovery treat Claude Code 2.1.358 as tested.

### Fixed
- One message ID sent to several sessions of the same remote machine reached only the first of them.
- The daemon's log file stayed closed for good after one failed rotation, for example on a full disk. It is opened again at the next line.
- `loadtest`: connections that a restarted daemon had closed counted as send errors, and `-churn 0` crashed the churn scenario.

## [2.14.0] - 2026-12-25

### Added
- `curl -fsSL https://rsap.cc-plugins.uvwx.ai/install.sh | sh` installs RSAP; the website serves `scripts/install.sh`. The commands with the
  GitHub address and `bash` still work.
- In a terminal the installer asks for the address other machines use, suggests the one it finds, and prints the command for the next machine.

### Changed
- The installer runs in any POSIX shell (dash, busybox, bash, macOS `sh`) and no longer needs bash. The command it prints for the next machine
  can be pasted as it is: the machine is named after its hostname unless `--name` is given.
- The recordings on the website play at twice the speed, and its install section is one panel.
- The website opens with a recording of eight machines that all hear each other. The other recordings and the captures of the earlier run are
  choosers instead of long lists, installing comes before the commands, and text is larger. `website-screenshots/` re-rendered.
- The website states what was tested as it is now: eight machines on four computers, and fdx and onlybash with a real model.

### Fixed
- The website's opening raised a script error for visitors who prefer reduced motion.

## [2.13.2] - 2026-12-25

### Added
- `--mode dontAsk` for sessions of fdx, with fdx 4.0.158 or later: what your rules do not allow is declined, and the session goes on.

### Changed
- A session of fdx 4.0.157 or later takes messages while a terminal shows it. With an older fdx the error says which version is needed.
- The hint about a permission request that onlybash does not show names the version that shows it, 0.8.174.
- The guide and the README state the limits of fdx and onlybash as they are now.

## [2.13.1] - 2026-12-24

### Fixed
- `--mode` had no effect on sessions of fdx: they asked before every change and command, and `plan` did not hold them back. `plan`, `auto`,
  `acceptEdits` and `default` now do what they say, also after a stop and a resume. `dontAsk` is refused, because fdx cannot do it without a terminal.
- A session of onlybash that needs a permission during a turn that a message started showed as working forever, because onlybash shows the request
  nowhere. `rsap result`, `rsap peek` and the notice to the parent now say that it waits, and what to do.
- `--repo` failed with onlybash 0.8.169, which asks whether you trust a repository. RSAP answers that for the copies it makes itself. For your own
  repositories the error now says what to run.
- Sessions of other agents tried to answer a message sent from a shell with `session_send` or `send_message`, which cannot reach a shell, and
  reported a failure. The message now says so.
- `rsap send` prints why a message could not be delivered. The guide now says that a session of fdx takes no message while a terminal shows it.

## [2.13.0] - 2026-12-23

### Added
- `rsap ssh add --forward-settings` also gives the host the logins of Codex, fdx, onlybash and OpenCode, for those it has installed. It never
  replaces a login of the host itself, and `rsap ssh rm --purge` removes what it put there. Hosts registered before get none until you add
  them again with this option.

## [2.12.0] - 2026-12-23

### Added
- OpenCode sessions that you opened yourself appear in `rsap ls` and can be sent messages, when OpenCode was started with a port
  (`opencode --port 0`). They keep the agent and model you chose.

### Fixed
- Waking a Codex session that you opened yourself could start a second Codex server instead of using Codex's own. (That such
  sessions can be sent messages was already so in 2.11.0; its documentation said they cannot.)
- A session of another agent that you opened yourself and closed while the daemon was not running stayed in `rsap ls`.
- When one server of an agent does not answer, sessions found earlier are no longer dropped from the list.

## [2.11.0] - 2026-12-23

Sessions of other coding agents: Codex, fdx, onlybash and OpenCode (PRD-37). Upgrade every machine of the mesh: older ones cannot
start such sessions and take those of others for sessions of Claude Code.

### Added
- `rsap spawn local|remote --with codex|fdx|onlybash|opencode` starts a session of that agent. In Claude Code the types are
  `LocalCodexSession`, `RemoteCodexSession` and so on. Messages, results, waiting, notices, stop and resume, worktrees and
  repository copies work as for Claude Code, on SSH hosts too.
- `rsap mcp --all`: the MCP server for agents without the plugin, with two more tools, `session_send` and `session_spawn`.
  Sessions that RSAP starts get it by themselves.
- `rsap attach <address>` opens a background session of this machine in the terminal, whichever agent it is of.
- onlybash and fdx sessions that you opened yourself appear in `rsap ls` and can be sent messages.
- `rsap machines --detail`, `rsap doctor` and `rsap ssh test` name the other agents of a machine. `--machine auto` picks one that has the agent.
- Settings `agents.codex`, `agents.fdx`, `agents.onlybash`, `agents.opencode`: the program, or `off`.
- RSAP's peer sockets answer the control protocol of onlybash (`{"op":"send",...}`), so its `send_message` reaches any session.

### Changed
- A machine without Claude Code is fine when it has another agent: `rsap doctor` warns instead of failing, and
  `rsap ssh add` accepts the host.
- The systemd service stops only the daemon (`KillMode=process`), because sessions of other agents are its children. `rsap restart`, and so `rsap upgrade`, adds this to an older service file.

### Fixed
- The MCP server could cancel a call without an answer when a client used the ID of the call before it again.

## [2.10.2] - 2026-12-23

Fixes from runs with real Claude Code: five machines on two computers, then eight machines on four. Upgrade every machine of the mesh: the ones
between two others are what passes messages on.

### Fixed
- Messages between a host reached by SSH (`rsap ssh add`) and a machine without a link to its sponsor were queued for ever,
  although a session could be started there. A message now crosses two relays, as spawns do, and the sponsor of an SSH host.
- An SSH host took machines its sponsor has no link to for dead, and the other machines suspected it every few seconds.
- An SSH host could be asked to carry messages of other machines. It no longer is.
- An SSH host that had not been used yet was unknown to machines without a link to its sponsor (`machine_unknown`).
- `rsap send --wait` could print that the session could not deliver its answer: it had tried to message the shell. Messages of
  `rsap send` now say that the answer is read as text.

### Changed
- `rsap mesh ls` shows the way to an SSH host two relays away.
- `rsap doctor` and discovery treat Claude Code 2.1.357 as tested.
- The website plays recordings of real terminals.

## [2.10.1] - 2026-12-23

Files between machines, and sessions that move (PRD-25, PRD-28, and the peek of PRD-27). Upgrade every machine of the mesh
before you use `rsap move`: older ones do not follow a session that has moved. (2.10.0 was tagged on the
wrong commit and not published.)

### Added
- `--repo <dir>` on an Agent call or `rsap spawn` gives the session a copy of your Git repository, with your uncommitted
  changes, on any machine, on the branch `rsap/<alias>`. `--repo-untracked` adds untracked files. A second hand-off of the
  same repository sends only what is new.
- `rsap fetch <addr> [--into REPO] [--branch NAME]` brings a session's commits and uncommitted changes into your repository as
  a branch; your checked-out branch and files are not touched. In Claude: the prompt `@<alias> /fetch`.
- `rsap cp <addr>:<path> <local>` and back copies files, only inside the working directory of the session.
- `rsap move <addr> <machine>|auto [--cwd DIR]` moves an idle background session to another machine, with its conversation,
  files, alias, model and permission mode. Messages sent meanwhile, and later ones to the old address, reach it there. In
  Claude: `@<alias> /move <machine>`.
- `rsap peek <addr>` and `@<alias> /peek`: how long the turn has run, the last tool calls and the last text of a session.
- `rsap mcp`, an MCP server that the plugin starts in every session, spawned ones included: `mesh_machines`,
  `mesh_sessions`, `session_result`, `session_wait`, `session_peek`, `session_stop`, `message_status`, `workspace_fetch`.
- Settings `workspace.max_bytes`, `workspace.cache_bytes`, `workspace.exclude` and `mcp.enabled`. The audit log records
  every hand-off, fetch, copy and move with its size.

### Fixed
- `rsap wait`, `rsap result`, `rsap send --wait` and the notice to the parent could give the answer of the turn before: right
  after a session was resumed, and with Claude Code 2.1.356 whenever another session's message had started the turn.

### Changed
- `rsap doctor` and discovery treat Claude Code 2.1.332 to 2.1.356 as tested (was 2.1.352).

## [2.9.0] - 2026-12-22

The loop around delegated work, after a comparison with T3 Code (PRD-36, PRD-24). Upgrade every machine of the mesh:
sessions on an older one cannot report results.

### Added
- The session that started another one is told when the work is done, with the answer. `--notify auto|every|off` on an Agent
  call or `rsap spawn` says when; the default tells it once, if the reply to the spawn did not have the answer yet.
- `rsap result <addr> [--turn N]` prints what a background session of any machine answered; `rsap wait <addr>... [--any]
  [--timeout D]` waits until sessions are done. In Claude: the prompts `@<alias> /result` and `/wait [any] [SECONDS] <alias>...`.
- `rsap send --wait SECONDS` prints the answer to the message.
- `--worktree <base>` gives a new session its own Git worktree and branch (`rsap/<alias>`) of the repository at `--cwd`.
- A session that has stopped to ask something is reported as `needs_input`; exit code 9.
- `rsap spawn` and `rsap send` read the prompt from standard input when it is `-`.

### Fixed
- The reply to a spawn that did not wait long enough promised that the answer would arrive as a message. Nothing sent it
  unless the new session decided to.

## [2.8.2] - 2026-12-22

Documentation and website only; the program is that of 2.8.1.

### Added
- `docs/USAGE.md`: every option of a spawn, nested spawning, SSH hosts, messages, all settings and the common errors.

### Changed
- README: the performance figures were older than the fixes since; they now match `docs/PERFORMANCE.md`.
- Website: the current version, the commands and settings added since 2.0.0, and present limits.

## [2.8.1] - 2026-12-22

(2.8.0 was tagged but not published.)

### Added
- Nested spawning (PRD-29). `--allow-spawn N` on an Agent call or `rsap spawn` lets the new session start sessions itself,
  N levels deep. Limits: `spawn.max_depth` (3), `spawn.max_tree` (16 running sessions started by spawned ones, per
  tree) and `spawn.max_tree_total` (64 over the tree's life); beyond them a spawn fails with `depth_exceeded` or
  `tree_budget`. Upgrade every machine of the mesh before using it.
- `rsap stop --tree <addr>` stops a session and everything below it, on every machine. `rsap ls --tree` indents sessions
  under the ones that started them; `rsap ls --json` has `parent`, `root` and `depth`, and nested spawns carry `root` and
  `depth` in the audit trail and the trace.

### Fixed
- A spawned session could start further sessions without limit, although RSAP was documented to prevent it. It now needs
  `--allow-spawn`, also when it runs `rsap spawn` in its shell.

## [2.8.0] - 2026-12-22 (tagged, not published)

The tag's release workflow stopped at its tests (a flaky test, fixed in 2.8.1), so nothing was published. All of it is
in 2.8.1.

## [2.7.0] - 2026-12-22

### Added
- Twelve proposed PRDs for new functionality (`prds/23-*.md` to `prds/34-*.md`, indexed in `prds/README.md`):
  paced delivery and receipts, turn results and waiting, repository hand-off and file transfer, lifecycle
  policies, session inspection, an MCP interface, nested spawning (revises D24),
  fan-out and groups, placement v2, outbound-only and SSH reachability, macOS sessions, environment and secrets.
  Of these, PRD-23 and PRD-32 are built in this release.
- Paced delivery (PRD-23). A session is written to at most once per `delivery.interval` (default 1.2 s); messages that
  arrive in between are merged into one, in order, each headed by its sender. Claude Code dropped most of a burst
  before: of 200 messages sent at once, 51 arrived; now all 200 do. `delivery.interval = "0s"` turns it off.
- `rsap msg <msg_id>` and `rsap msg --from <addr>`: whether a message is accepted, queued, written, seen (in the
  session's transcript) or dropped, and why. `rsap send` prints the `msg_id` on stderr.
- When a message is dropped, the session that sent it is told by a message from `@rsap`.
- Settings `delivery.interval`, `delivery.max_batch_bytes`, `delivery.inbox_max` and `delivery.receipt_ttl`, all
  reloadable. Metrics `rsap_inbox_depth`, `rsap_inbox_coalesced_total` and `rsap_msg_dropped_total`.
- Outbound-only machines (PRD-32). `rsap mesh join --no-listen` (installer: `--no-listen`) joins a machine that nobody
  can dial: it links to every member that listens and reaches the others through them. A machine asks two peers to
  dial it back, after its first link and every `mesh.reach_every` (default 10 min), and becomes outbound-only by itself when they
  cannot; `rsap status` and `rsap mesh ls` say so.
- Links inside SSH: `rsap mesh join --join-via ssh://user@host[:port][/mesh-port]`, `rsap mesh token --join-via …` and
  `rsap mesh peer <machine> ssh://…` run the mesh's mTLS link through the system's `ssh`, with your SSH configuration.
- `rsap mesh token --join-at <machine>`: a member takes the join for a founder nobody can dial. It passes the
  encrypted bytes on; the founder still checks and burns the token.
- Sessions on machines that are not in the mesh (PRD-35). `rsap ssh add <name> <[user@]host>` registers a host that has
  only `sshd`, an account and Claude Code; `--machine <name>` then starts sessions there, from every machine of the
  mesh. The first one copies `rsap` to `~/.rsap-guest` on the host and starts a guest daemon there, which has no
  certificate of the mesh and reaches it only through the machine that registered it. `rsap ssh ls`, `test`, `attach`
  (`--takeover`), `promote` (make it a member; sessions and addresses stay) and `rm` (`--purge` deletes what RSAP wrote).
- `--machine ssh://[user@]host[:port]` for a host that is not registered: on the command line always, in Agent calls only
  with `ssh.allow_adhoc = true`. Settings `ssh.binary`, `ssh.connect_timeout` and `ssh.guest_idle_exit`.
- `rsap mesh ls` shows the path to each machine (`direct`, `ssh`, `relayed via <machine>`) and why a configured
  peer cannot be dialled; `rsap doctor` warns when a mesh hangs on one listening machine.

### Changed
- With pacing on, every message ends with a comment that holds its `msg_id`, and `rsap send` to a session that was just
  written to waits for its next slot.
- Messages from `@rsap` now come from its own address instead of a generated one.
- Decisions: SSH guests are agreed (D32) and nested spawning within limits replaces "no recursive spawning" (D33,
  revising D24). Nested spawning is not built yet.

### Fixed
- A message for a machine reached through another one waited up to 30 s after that path was back. It now leaves at once.
- A machine follows another's change of address without a restart: it kept dialling the first one it had heard.
- Messages acknowledged to the sender could be lost when the receiving machine's daemon was killed and restarted:
  its links came up before it had found its own sessions, and it answered "unknown destination" for them, which
  is final. Until its first scan is done it now answers that the message must wait, and does not announce its
  incomplete session list to the mesh.

## [2.6.1] - 2026-12-19

Documentation only; no code, command or configuration changes.

### Changed
- `AGENTS.md` describes the four workspace files that are not in Git (`PRIVATE_RULES.md`, `REQUIREMENTS.md`,
  `PROGRESS.md`, `ANSWERS.md`): where to find them, what each is for and who writes it. `CLAUDE.md` points to it.

## [2.6.0] - 2026-12-19

Wave 6 finished: the rest of PRD-16 (configuration file, help, schema, start-up time).

### Added
- `~/.rsap/config.toml` (P16-R4): every setting has a default, a key in the file and an environment override
  `RSAP_<SECTION>_<KEY>` (the environment wins). An unknown section or key, a wrong type or a bad value is an error
  naming the line (`config.toml:5: unknown key "levle" in [log] (did you mean log.level?)`): `rsap serve` and
  `rsap up` exit 2 on it before starting. The variables used so far (`RSAP_MACHINE`, `RSAP_TAGS`, `RSAP_CLAUDE`,
  `RSAP_MAX_ENTITIES`, `RSAP_REPO`, `RSAP_HOOK_ADDR`, `RSAP_CLAUDE_HOME`, `RSAP_SPOOL_MIN_FREE`) keep working, and
  `config.json`'s observability keys are still read, under `config.toml`.
- SIGHUP and `rsap config reload` apply `limits.max_entities`, `spool.min_free`, the link's class weights
  (`link.weight_reg|msg|rpc|bulk`, default 1/4/2/1, each 1 to 16), `log.level` and `log.payloads` to the running
  daemon; other changed settings are reported as needing a restart, and an invalid file changes
  nothing. `rsap config check` validates the file, `rsap config example` prints a commented one.
- `rsap <command> --help` and `rsap help <command>` for every command: usage, what it does and its exit codes
  (golden tests in `internal/cli/testdata/help`).
- `docs/schemas/status.schema.json`, the schema of `rsap status --json`, which now carries `schema_version: 1`
  (also when the daemon is down); a test validates the real output against it.

### Changed
- `rsap config show` lists settings by their `section.key` name with the variable that overrides it, the source
  and its origin (`config.toml:4`, the variable set), and marks the settings that reload. Its `--json` rows gain
  `env`, `origin` and `hot`; `name` is now the `section.key`.
- Package-level regular expressions compile on first use: the binary's package initialisation went from about 12 to
  about 6 ms on the shared development host (P16-R11, start in under 20 ms; tested against a process baseline).

### Fixed
- `RSAP_OBS_OFF=1` (now `obs.off`) was listed by `rsap config show` but ignored by the daemon; it now turns metrics
  and trace events off.

## [2.5.1] - 2026-12-19

2.5.0 was tagged but never published: its release run failed on the race fixed below. 2.5.1 contains all of
2.5.0 (faster cross-machine delivery, see its section) and this fix. No command or configuration changes.

### Fixed
- When two machines dialled each other at the same moment, the link that lost the tie-break was closed at once,
  and a call already sent on it was lost: a remote spawn could come back as `spawn_ambiguous`. The losing link now
  stays open until it carries no work (at most two minutes), and new traffic uses the kept link.

## [2.5.0] - 2026-12-19 (not published)

Faster cross-machine delivery (S6 work). No command or configuration changes.

### Changed
- Cross-machine delivery (S6): a delivered batch leaves the spool in one commit, each destination machine has
  eight delivery lanes (a session always in the same one, so order per sender and destination holds), the owner
  delivers a batch's sessions in parallel, and acks no longer read the messages back. On one 4-vCPU Codespace
  with five machines: 8,078 to 10,058 msg/s delivered, daemon CPU per message 305 to 231 µs
  (`docs/PERFORMANCE.md`). S6 (100,000 msg/s across a mesh) is still not shown.
- `REQUIREMENTS.md`, `PROGRESS.md` and `ANSWERS.md` are no longer in the repository: they are private files of the
  owner's checkout, like `PRIVATE_RULES.md`.
- `prds/WAVES.md` (the wave plan) is deleted (owner instruction).

### Fixed
- Four evidence screenshots (01, 02, 07, 11) and their website copies showed the Codespace's shell prompt with
  the owner's handle; they are re-rendered from the same captures with a generic prompt.

## [2.4.0] - 2026-12-19

The PRD-16 commands. Scripts that run `rsap mesh revoke` must now pass `--yes`.

### Added
- The PRD-16 commands that were missing. `rsap machines [--detail]`: RAM, disk, load and sessions of every machine
  (CPUs, CPU use, OS, Claude version and round-trip time with `--detail`). `rsap resolve <addr>`: where an address
  leads. `rsap alias set|rm|ls`: rename a session; only its own machine renames it, and the new alias is reserved
  across the mesh like a spawn's. `rsap resume <addr> [message]`: start a stopped session again. `rsap tail
  [<addr>]`: message and spawn events as they happen (`-n`, `--json`). `rsap spool ls|stats|purge`: messages
  waiting for other machines; purge counts first and asks. `rsap config show`: every setting, its value and its
  source. `rsap completion bash|zsh|fish` (P16-R9). Alias changes and purges are written to the audit trail.

### Changed
- `rsap mesh revoke` and `rsap spool purge` ask for confirmation on a terminal and need `--yes` otherwise, like
  `rsap stop` (P16-R10). Scripts that revoke must add `--yes`.

## [2.3.1] - 2026-12-18

Wave 5: release and cutover. Tested with Claude Code 2.1.332 to 2.1.352. (2.3.0 was tagged but not published.)

### Added
- The release runs the benchmark gate against the previous stable release (more than 10% slower, or more
  allocations, on a hot path stops the release), and its notes are the version's section of `CHANGELOG.md`; a
  missing section stops it too (`tools/release-notes.sh`, `tools/benchgate.sh`, shared with CI's gate).
- `install-smoke.yml`: the README's one-line install on clean GitHub-hosted Linux and macOS runners with Claude
  Code from npm, after every release, weekly and on installer changes: `rsap status` green within 60 s, a second run
  that changes no identity, and `rsap uninstall --purge`.

### Fixed
- A remote session could not answer a message: Claude Code's auto-mode check denied its `SendMessage` back as an
  unrequested write to an unknown address, so the request was carried out on the other machine and the reply never
  left. A spawned session runs with `RSAP_DISABLE=1` and so never learned that it would be messaged. The hook now
  ends every spawned session's task with a short note: who started it, that it may receive further requests, and
  that it answers each with `SendMessage` to the message's `from`. Found by the Wave 5 two-machine run.
- Re-running the installer on a machine whose daemon runs failed at its last step (`rsap up`: already running, exit
  3), so a re-run could not upgrade (P17-R6). It now restarts the daemon onto the new binary; sessions keep running.
  Found by the new install smoke test.

### Changed
- `rsap doctor` and discovery treat Claude Code 2.1.332 to 2.1.352 as tested (was 2.1.339): 2.1.352 ran the
  two-machine run end to end and `rsap doctor --wire` passed against 2.1.351 session files.
- `scripts/install.sh` is back under its 300-line budget (PRD-17).
- `TestAliasQuorumMajority` waited for nothing: it asked while the mesh was still settling the alias conflict the test
  itself creates, and a member that had just lost the alias granted it. It now asks once both members agree on the
  holder. This failed the release workflow of 2.3.0.
- Evidence regenerated on two Codespaces with Claude Code 2.1.352: install and join with the README commands, spawning
  in both directions, `claude agents` and `rsap ls`, a recorded `SendMessage` round trip, and the URL shortener built
  on the other machine with its coverage checked there (`evidences/`, README, `prds/PARITY.md`). The README no
  longer says messaging was not recorded.
- The website shows the same eleven captures; its notes and limits say what this run did and did not show, the
  current performance gaps and the macOS status. `website-screenshots/` re-rendered.

## [2.3.0] - 2026-12-18 (tagged, not published)

The tag's release workflow stopped at its tests (a flaky test, fixed in 2.3.1), so nothing was published. All of it is
in 2.3.1.

## [2.2.0] - 2026-12-18

Wave 4: hardening. Known gaps against PRD-19 (docs/PERFORMANCE.md): S6 throughput (6,082 msg/s), S10
idle CPU at 10,000 entities (2.9%) and S3's p99 on a 4-vCPU Codespace (41 ms).

### Added (observability, PRD-18)
- JSON log at `~/.rsap/log/rsapd.log` with rotation (50 MiB, 5 files) and the PRD's fields; message bodies,
  prompts and tokens are never logged unless `log_payloads` is set in `config.json` (it warns when on).
  `rsap log-level` changes the level at runtime.
- Metrics: counters, gauges and histograms without a client library; `rsap metrics`, and an optional
  Prometheus endpoint (`metrics_port`, loopback; a bearer token when bound beyond it). A golden test fixes the
  metric names.
- Tracing across machines: the trace ID travels with the message and with spawn RPCs; `rsap trace <msg_id|trace_id>`
  collects every machine's events into one timeline. Optional OTLP/HTTP export (`otel.endpoint`).
- `rsap top` (1 Hz, plain ANSI), health checks with 503 on an unwritable spool, a dead mesh listener or an expired
  certificate, alerts in `rsap status`, and `rsap debug pprof` over the admin socket only.

### Added (security, PRD-22)
- Audit trail `~/.rsap/audit.log` (0600, rotated daily, kept 90 days): one JSON line per spawn, stop, mesh init,
  token, join, renewal, revocation and alias change, with the machine and session that asked, never the payload.
- Process hardening: the daemon is not dumpable (`PR_SET_DUMPABLE=0`) and drops capabilities; the systemd unit gets
  a sandbox drop-in (`NoNewPrivileges`, `ProtectSystem=strict`, a read-write allow-list; `--no-harden` skips it).
- Threat review of the whole tree, [prds/WAVE4-security.md](prds/WAVE4-security.md): 15 findings, every High fixed.

### Added (testing, PRD-20)
- Deterministic simulation (`internal/sim`) of the real registry, spool and dedup under drops, duplicates,
  partitions, crashes, stalls, full disks and clock jumps: 200 seeds in every test run, 10,000 nightly.
- Fault injection on real daemons (`internal/faults`): SIGKILL, SIGSTOP, full disk, truncated spool, corrupt frames,
  expired and revoked certificates, slow receiver. Results: [prds/WAVE4-sim.md](prds/WAVE4-sim.md).
- Fuzz targets for every parser (12, nightly for 10 minutes each) and golden tests of Claude Code 2.1.352's formats.

### Added (performance, PRD-19)
- Microbenchmarks of the hot paths; `tools/loadtest` (real daemons, simulated sessions, a network shaper, the S3 to
  S12 report); a benchmark gate on every pull request (more than 10% slower or any new allocation fails, self-tested
  with an injected regression); a nightly load test and an on-demand soak (`nightly-load.yml`); a standard-library
  goroutine-leak check; a GOMAXPROCS=1 CI run. Results: [docs/PERFORMANCE.md](docs/PERFORMANCE.md).
  The gate does not judge the time of a benchmark under 20 ns on both sides (code alignment alone moves those by
  2x), only its allocations.
- `rsap serve` raises the open-file limit to 65,536 (or the hard limit) at start and logs it.

### Changed (performance)
- Spool: an in-memory index of pending messages; delete-only batches (acks, expiry) and the receiver's "seen" record
  are no longer fsynced (appends and "delivered" still are). Spool appends 2x faster.
- Link: per-class handler workers instead of a goroutine per frame; one allocation per received frame (one-way
  frames/s +67%).
- Mesh: messages to a directly linked machine go in batches of up to 64 (`deliver_batch`): the owner applies them in
  order, stops at the first that does not finish and records the delivered ones with one fsync. 1,000 messages between
  two machines: about 900 msg/s against 135 one at a time. A peer from before it gets one message at a time.
- Mesh: a message spooled just as the destination machine's worker exits is sent at once, not after the 1 s poll (the
  cause of the p99 near 1 s at light load).
- Router: a sender's first message is found through a socket-path index instead of a registry scan (53.8 ms to
  microseconds at 10,000 sessions).
- Discovery: driven by inotify on the sessions directory (polling elsewhere), with a cheap pid check every 5 s and a
  full re-verify every 60 s, instead of probing every session on every tick (idle CPU, S10).
- Start: reconcile with `claude agents` and the first discovery scan run beside the start, and ready waits for them
  at most 200 ms (start time, S11). The daemon logs how long each start phase took.
- Registry: lookup latency is sampled off the message path (S7).
- Registry: every machine's digest is cached per snapshot, so anti-entropy rounds on an unchanged registry cost
  nothing (a fifth of an idle daemon's CPU at 10,000 entities, S10).

### Fixed (security)
- A token holder could join under a name already in use, the founder's included (S-1).
- A remote sender unknown to the registry was named from the line's path, which could name a local session (S-2).
- A relay could forge the origin of a message it passed on; relayed deliveries are now signed by their origin (S-4).
  A relayed message from an older version is refused and stays queued until its machine is upgraded.
- `RSAP_HOME` is made private (0700) at start (S-3); the join port serves connections concurrently (S-5); the hook
  token is not read through a symlink (S-6); `rsap mesh token` prints the token only on stdout (S-13); key files are
  read without following symlinks and zeroed after use (S-10).

### Fixed
- Memory leak: every machine worker of the mesh sender (one starts whenever a machine has messages queued, and
  leaves when there are none) left its context registered with the mesh's for good. A 5.5 h soak at 500 msg/s
  grew each daemon's heap by about 1 GB.
- A message for a session of a revoked machine was acknowledged and waited in the spool until it expired; it is
  refused as `unreachable`.
- The line parser let a number that is not JSON through, and read invalid UTF-8 in `from` differently from Claude
  Code (found by fuzzing).
- The nightly load test starved its 4-vCPU runner until the runner lost contact with GitHub, so nothing was
  reported; it now runs at the documented Codespace scale under `nice`.
- The alias-rename notice reached the session as escaped text instead of a cross-session message (S-14), and a peer
  socket wrote an error line for an oversize line (S-15).

## [2.1.0] - 2026-12-18

Wave 3: the mesh. Upgrade every machine of a 2.0.0 mesh, the founder included, before its certificates expire
(90 days after they were issued): 2.0.0 does not renew them.

### Added (certificates)
- **Automatic certificate renewal (P04-R5).** Machine certificates last 90 days and nothing replaced them, so a mesh
  stopped linking 90 days after it was made. The daemon now renews its own certificate after 60 days: the founder
  signs for itself, the others ask it directly or through a neighbour. No restart. `rsap status` and `rsap mesh ls`
  show the expiry and why a renewal failed. Every machine, the founder included, needs this version before its
  certificate expires. One that expired needs a new join (`rsap mesh token` on the founder, then
  `rsap mesh join <token> --replace`).
- `rsap mesh revoke` lists every certificate issued to the machine, not only the newest: after a renewal the previous
  one is still valid for a month.

### Added (website)
- **A site in `website/`.** Next.js (App Router), Tailwind CSS v4 and shadcn/ui, with a few CPNUI
  components (`navigation-header`, `copy-button`, `agent-presence-indicator`) themed to the site.
  Sections: hero with a mesh diagram, how it works, commands, evidence from `evidences/`, install,
  design notes, limits, a "keep reading" block and questions. The page is fully prerendered.
  `netlify.toml` deploys it with `@netlify/plugin-nextjs` to <https://rsap.cc-plugins.uvwx.ai>;
  `website-screenshots/` holds renders at desktop, tablet and phone widths.
- **SEO.** Canonical URL, Open Graph and Twitter tags, a generated 1200×630 social card,
  `SoftwareApplication`/`WebSite`/`FAQPage` JSON-LD built from the page's own FAQ, `robots.txt`,
  a `sitemap.xml`, a web manifest, branded favicon and Apple touch icon, and `/llms.txt` for
  coding agents. The domain is named once, in `website/src/lib/site.ts`.

### Added (Wave 3: the mesh)
- **Peer discovery.** A joiner knows only its seed; machines gossip their addresses and dial each other, so every
  machine links to every other (`rsap mesh ls` on a joiner now lists all machines as `up`). Before, two joiners
  could not reach each other.
- **Relay.** With no direct link to the owner of a session, a message goes through a linked third machine
  (hop limit 8, end-to-end ack, still queued at the origin until acknowledged).
- **Graceful leave.** `rsap down` is announced; the others show the machine as `left` and keep its sessions as
  `unreachable`.
- **Alias races** across machines have one winner everywhere: the earlier claim, then the smaller ID.
- **Revocation.** `rsap mesh revoke <machine>` / `unrevoke`: a CA-signed list of names and certificate serials
  gossiped mesh-wide; links to a revoked machine are closed and refused. `rsap mesh token --replace <machine>` and
  `rsap mesh join <token> --replace` let an operator re-join a revoked name; the old certificate stays rejected and
  the old sessions show as `orphaned`.
- **SWIM failure detection:** probes, indirect probes, suspect/dead with incarnation refutation, `dead_ttl`, periodic
  anti-entropy; `rsap mesh ls` shows `suspect` and `dead`.
- **Alias uniqueness (P07-R4):** a spawn runs a synchronous reservation round with a majority of live members and is
  refused with `alias_taken` on a majority refusal; with too few members answering it falls back to the local
  reservation. A partition loser is renamed `<alias>-<4hex>` and its session is told. A restarted daemon bumps its
  incarnation; tombstones are ordered by the hybrid clock, so a backwards wall clock cannot hide a new entity.
- **Hybrid clocks and tombstones** in the registry; registry replication and spawn/stop/inventory RPCs also go
  through a relay machine (RPCs through up to two).
- **Signed relayed registry frames:** the origin signs each frame; a relayed frame is applied only if its certificate
  chains to the mesh CA, names the machine and is not revoked, so a relay cannot forge another machine's sessions.
- **Registry persistence** (`~/.rsap/registry.db`: own entities, tombstones, clock; a corrupt file is moved aside)
  and **digest anti-entropy**: a two-level Merkle tree per machine. The heartbeat carries the root; when it differs,
  only the buckets that differ are sent, and the rebuilt frame must still carry the owner's signature.
- **Session limit:** a spawn is refused with `registry_full` once the mesh holds 20,000 sessions (`RSAP_MAX_ENTITIES`).
- Alias grants survive a daemon restart (`~/.rsap/alias-grants.json`).
- **Inventory gossip.** `--machine auto` and `--tag` place on the gossiped inventory instead of one RPC per spawn.
  Machine tags come from `RSAP_TAGS` (comma-separated).
- `@all` and `@machine:<name>` reach sessions on other machines; a line to `@rsap` returns the machine table.
- `tests/w3_e2e.sh`: three real daemons (no Claude Code needed). `tests/w3_claude_e2e.sh`: the Wave 3 exit run with real
  Claude Code (Remote on y, Local on x, y messages z, z replies to x, the four pairings, an alias race), recorded in
  `evidences/w3-claude-e2e.log`. `prds/WAVE3.md` lists what was built and what was not.
- `tools/stripproxy.py` takes `STRIP_API_KEY`, so a test gateway key stays in the proxy's environment.

### Fixed
- The daemon ran on the signal context, so `rsap down` closed the links before it could say goodbye.
- Two registry frames from one machine could be handled out of order (link handlers run concurrently), so an older,
  empty frame could wipe a newer one. Direct frames now follow the same `(Epoch, Seq)` rule as relayed ones.
- A leave announcement carried no incarnation, so a peer holding a higher one for that machine ignored it and later
  declared the machine dead.

### Not built
- Relay paths beyond two (P06-R11 specifies one hop) and replay protection beyond `(Epoch, Seq)`. See `prds/WAVE3.md`.

## [2.0.0] - 2026-12-09

The first stable release. Same code as `2.0.0-rc3`; what changed is how it is published and described: it is not a
pre-release, so `releases/latest` resolves and the README's install commands no longer pin a `--version`.
Recorded runs of the session-to-session messaging (tested but not recorded) are planned for 2.1.0.

## [2.0.0-rc3] - 2026-12-09 (pre-release)

### Removed
- **The Python implementation (v1) and `rsap migrate`.** Nobody runs v1, so there is nothing to migrate: `rsap/`,
  `tests/test_transport.py`, `tests/e2e.sh`, `scripts/setup-local.sh`, `scripts/setup-remote.sh`, `internal/migrate`,
  the v1 requirements and PRD-21 are gone. `bin/rsap` now only runs the installed Go binary. The old `on:`/`model:`/
  `agent:` first-line prompt syntax is gone too; use `--machine`, `--model`, `--agent` flag lines.
- The hook-latency and same-machine-message-latency targets (S1, S2) and every macOS claim.

### Changed
- README rewritten to be short: install in two commands, use, evidence. A disclaimer says messaging between
  sessions was tested but not recorded.
- No personal data in the repository: the author is the GitHub handle `jymchng`; the plugin manifests, LICENSE,
  requirements, test fixtures and golden files carry no real name, email, hostname or home path. Tests no longer
  assume `/root`.
- `tests/readme_test.sh` also runs the join command the installer prints, on a second machine, and checks that
  both machines see each other.

## [2.0.0-rc2] - 2026-12-09 (pre-release)

### Added
- `rsap upgrade [--version V] [--check] [--force]` (checksum, cosign when installed, "the new binary runs", atomic
  replace, plugin refresh, daemon restart) and `rsap uninstall [--yes] [--purge]`.
- A real two-machine run on two GitHub Codespaces with real Claude Code and `gpt-6-luna`; screenshots in `evidences/`.
  `tools/stripproxy.py` is the test shim for a gateway that rejects some fields Claude Code sends.
- `tests/readme_test.sh` runs the README's commands; the installer, launcher and README shell tests run in CI.

### Fixed
- `rsap mesh init --name X` followed by `rsap up` failed unless `RSAP_MACHINE` was set: the machine name is now
  `RSAP_MACHINE`, else the mesh identity's name, else the hostname.
- A spawn reply could name a peer socket before it existed (`Peers.Ensure`).
- The release workflow's build-twice check failed on `vcs.modified`; builds use `-buildvcs=false`.

## [2.0.0-rc1] - 2026-12-09 (pre-release)

The first release of the Go rewrite: a mesh of identical daemons (`rsap serve|up|down|status|ls|send|spawn|stop|
doctor|mesh|trust|restart|ping|install-plugin|install-service|hook`), mTLS with one-time join tokens, a durable
pebble spool with receiver dedup, `LocalClaudeSession` and `RemoteClaudeSession`, `SendMessage` between any
sessions, `scripts/install.sh`, and a release workflow (four static binaries, cosign keyless signature, SBOM).
Wave results and the targets that were missed are in `prds/WAVE1.md`, `prds/WAVE2.md` and `prds/PARITY.md`.

## [0.4.0] and earlier

The Python version (a bridge from machine A to machines B). Removed; see git history before the removal.
