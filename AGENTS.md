# AGENTS.md

Guidance for coding agents working on RSAP, the Remote Subagent Proxy plugin for Claude Code.
[`REQUIREMENTS.md`](REQUIREMENTS.md) lists what it must do (a workspace file, see below). `prds/` holds the design
(PRDs, `DECISIONS.md`, `PARITY.md`).

## Workspace files that are not in Git

Expect these four files at the repository root of the development workspace (the owner's main checkout). They are
listed in `.gitignore` and are never committed, so a fresh clone or a new worktree does not have them: read them in
the main checkout. If one is missing there, say so in your report; do not recreate it from memory.

| file | purpose | who writes it |
|---|---|---|
| [`PRIVATE_RULES.md`](PRIVATE_RULES.md) | the owner's rules that stay on this machine: the development environment (gateway, model, test machines, temporary files) and how to test against it. Read and obey it before starting work, like this file | the owner |
| [`REQUIREMENTS.md`](REQUIREMENTS.md) | what RSAP must do, as numbered requirements; tracked files cite them by number (`REQUIREMENTS.md #14`) | the owner; agents keep it in step with the code when a change affects it |
| [`PROGRESS.md`](PROGRESS.md) | the running progress log: one dated entry per merge or milestone with what landed (branches, PRs, commits), what is in flight, test results, blockers and decisions (see "Progress log") | the integration owner |
| [`ANSWERS.md`](ANSWERS.md) | every answer given to the owner, newest first: date and time, the question, the answer as given in the chat (see "Answers to the owner") | the integration owner |

Never `git add` them, never quote their text in a tracked file, a commit message or a pull request, and never copy
them into a worktree's commits. Citing them by name is fine. Older commits still contain earlier copies of
`REQUIREMENTS.md`, `PROGRESS.md` and `ANSWERS.md`; history is not rewritten (no force-push).

## What it is

Every machine runs the same Go daemon (`rsap`). Any Claude Code session can spawn a `LocalClaudeSession` or a
`RemoteClaudeSession` (or one of Codex, fdx, onlybash or OpenCode) on any machine of the mesh and `SendMessage` any other session:

```
claude ─hook─▶ rsap daemon ══ mTLS link ══ rsap daemon ─▶ claude --bg
```

- `hooks/hooks.json` has a SessionStart hook (describes the mesh and how to call it) and a PreToolUse hook on
  `Agent|Task`, both `bin/rsap hook …`. `bin/rsap` only finds and runs the installed binary.
- The PreToolUse hook **answers the call itself and always denies it**. No local subagent runs. The reply text
  goes in `permissionDecisionReason` and starts with `[DO NOT BE ALARMED]`. This is deliberate.
- Claude Code labels an Agent call by its `subagent_type`; that is the only way the call shows as
  `RemoteClaudeSession(...)`. A hook cannot rename a tool, and a deny's `updatedInput` is not rendered.

## Layout (`cmd/rsap`, `internal/`)

| package | role |
|---|---|
| `entity`, `registry` | session identity (`machine/id`, alias) and the in-memory table with Watch; `registry/groups.go`: groups (PRD-30), one record per machine and group that older versions take for the trace of a moved session |
| `wire` | Claude Code cross-session message lines (parse, rewrite `from`) |
| `router`, `peers` | sharded delivery behind a paced inbox per session (`inbox.go`); one silent UDS per session under `~/.rsap/peers/` (`Peers.Ensure` makes a socket exist before a reply names it) |
| `discover`, `inventory`, `spawn` | find sessions, report CPU/RAM/disk, start `claude --bg` (resource guard: 512 MiB RAM and disk) |
| `agent` | sessions of other coding agents (PRD-37): one driver each for Codex, fdx, onlybash and OpenCode behind the interface `Driver`; no knowledge of the mesh. `spawn/other.go` keeps their sessions, `daemon/agents.go` detects them and answers onlybash's socket protocol |
| `hook` | PreToolUse (http or command) and SessionStart (command only); `control.go` is `/machines`, `/list`, `/wait`, `@x /kill`, `@x /result` |
| `pki`, `link`, `meshproto`, `spool`, `rpc`, `mesh` | mesh CA, one-time join tokens and the signed revocation list, mTLS multiplexed priority link, durable pebble queue with receiver dedup, spawn/stop RPC, ordered at-least-once delivery, gossip membership and SWIM (`mesh/gossip.go`, `mesh/swim.go`), relay through other machines (`mesh/relay.go`, `regrelay.go`, `relayrpc.go`), digest anti-entropy (`mesh/regsync.go`), certificate renewal (`pki/renew.go`, `mesh/certrenew.go`), outbound-only machines and reach probes (`mesh/reach.go`) |
| `sshconn` | a mesh link's bytes through the system's `ssh` (`ssh://` addresses, only ever from local configuration) |
| `sshhost`, `guest` | sessions on SSH hosts that are not in the mesh (PRD-35): host table, probe script and binary delivery; the far end (`rsap guest serve\|attach`). The mesh side is `mesh/guest.go`, the daemon side `daemon/guests.go` (sponsor) and `daemon/guestmode.go` (guest) |
| `obs`, `audit` | metrics, trace IDs and span events, the JSON log with rotation and redaction; the append-only audit trail (`~/.rsap/audit.log`) |
| `daemon` | wires everything; `results.go` waits for sessions and tells the parent when one is done (PRD-24); `workspace.go` serves files and `move.go` moves sessions (PRD-25); the admin socket opens last, so `rsap up` means ready; `reload.go` applies config.toml on SIGHUP |
| `daemon/policy.go`, `daemon/gc.go` | what ends a session by itself (PRD-26): the table `limits` is the one place for a new limit, `makeRoom` the one that says `machine_full`. Policies stay on the session's machine (`RSAP_HOME/policies.json`), not in the `Entity`: an older rsap rejects registry frames with fields it does not know. `gc.go` deletes directories: read the rules at its top first |
| `config` | `RSAP_HOME/config.toml` (strict TOML subset), defaults, `RSAP_<SECTION>_<KEY>` overrides, what reloads |
| `lazyre` | package-level regular expressions compiled on first use (start-up time, P16-R11) |
| `cli` | every `rsap` command, each with `--help` (`help.go`, golden files); `MachineName()` is `machine.name` (`RSAP_MACHINE`), else the mesh identity's name, else the hostname |
| `workspace` | files between machines (PRD-25): Git snapshots, packs and checkouts, confined file copies (`os.Root`), chunked transfers |
| `mcp` | the MCP server of the plugin (PRD-28): JSON-RPC on stdio, tools over the admin socket |
| `leakcheck` | standard-library goroutine-leak check, run after every link, router and spool test |
| `sim`, `faults` | deterministic simulation of the real registry, spool and dedup (200 seeds per test run, 10,000 in `nightly-sim.yml`); fault injection on real `rsap serve` processes with fake sessions (`faults/testdata/sink`) |

| other | role |
|---|---|
| `scripts/install.sh` | downloads a signed GitHub release binary, joins or creates a mesh, installs plugin and service. POSIX shell (`curl … \| sh`); the website's build copies it to `/install.sh` |
| `tests/*.sh` | installer, launcher and README-command tests (run in CI); `w1_*`/`w2_*` are live runs against a gateway |
| `tools/loadtest` | load test: real daemons, sessions as threads of stub hosts, network shaper, S3 to S12 report; `benchgate` for CI |
| `tools/` | `termshot.py` (terminal capture to PNG), `termrec.py` (recorded screens to the data in `website/src/recordings/`), `stripproxy.py` (test shim for gateways that reject some fields Claude Code sends), `benchgate.sh` (the benchmark gate of CI and the release), `coverage.sh` (statement coverage, processes included), `release-notes.sh` (a version's CHANGELOG section, the release notes) |
| `spikes/` | Wave 0 experiments, own Go module |
| `docs/` | `USAGE.md`, the user reference (its settings table is generated: `go test ./internal/cli -run TestUsageDoc -update`); `PERFORMANCE.md` |
| `website/` | the marketing site: Next.js App Router, Tailwind v4, shadcn/ui and some CPNUI components; `src/lib/site-data.ts` holds the copy that must match the repository, and `src/lib/site.ts` the one place the domain is named |
| `website-screenshots/` | renders of the site at desktop, tablet and phone widths, plus the generated social card |
| `netlify.toml` | builds `website/` with `@netlify/plugin-nextjs`; production is <https://rsap.cc-plugins.uvwx.ai> |

## Rules

- Go stdlib plus pebble and `golang.org/x/*` only; static binaries (`CGO_ENABLED=0`).
- Releases: push tag `vX.Y.Z` equal to `.claude-plugin/plugin.json`'s version. `release.yml` builds four targets on
  runners (never cross-compile locally), builds twice and compares (`-buildvcs=false` keeps that stable), signs
  `SHA256SUMS` with cosign keyless, attaches an SBOM. It first runs the benchmark gate against the previous stable
  tag and takes its notes from the version's `CHANGELOG.md` section (none: no release). `install-smoke.yml` then
  installs the release with the README command on clean Linux and macOS runners. A tag with a suffix (`-rc3`) is a pre-release, which
  GitHub's `releases/latest` skips, so `install.sh` and `rsap upgrade` need `--version` to reach one; a plain
  `vX.Y.Z` tag is a stable release and becomes the latest.
- CI actions are pinned to commit SHAs. `go.mod` pins a `toolchain` that govulncheck accepts: raise it when
  govulncheck names a newer fixed version.
- A fix for a bug gets a test that fails when the fix is reverted (mutation check).
- Tests run the real binary and need free disk (the spawn guard refuses under 512 MiB); `internal/cli` tests skip
  on a nearly full temp dir.
- Peer sockets never write a reply line to Claude Code (its SendMessage would report a timeout). Only a line with an `op`, onlybash's
  protocol, gets one (`daemon/agents.go`).
- What a driver of `internal/agent` relies on is in its contract test, which runs against fakes (`internal/agent/testdata/fakeagent`). When you
  change a driver, run it with the real programs too: `RSAP_LIVE_AGENTS="codex=/path/codex …" go test ./internal/agent -run Live` with
  `tests/stubmodel.py` as the model and a throwaway home.
- Claude Code drops cross-session messages sent faster than about 1/s (`prds/WAVE2.md`), so the router's inboxes
  pace and merge them (`router/inbox.go`, PRD-23). Only a daemon started from config paces: tests that count lines
  per message set `RSAP_DELIVERY_INTERVAL=0s`.
- Every hook does nothing for tool calls that are not ours. Whether a spawned session may start others is decided by the
  daemon from its registry (`daemon/tree.go`, PRD-29), never from the environment: variables given to `claude --bg` do
  not reach the session. What a session's hooks must see goes through its `--settings` file.
- Keep the README short: install, use, evidence; details go in `docs/USAGE.md`. Update `CHANGELOG.md` (under `[Unreleased]`) and whichever of
  `REQUIREMENTS.md` (private), `AGENTS.md`, `CLAUDE.md`, `README.md` a change affects. Bump `version` in
  `.claude-plugin/plugin.json` when releasing.
- Never write to the real `~/.claude.json` or `~/.rsap` in tests. Set `HOME` and `RSAP_HOME` to a throwaway directory.
- No personal data in the repository: no real names, email addresses, hostnames, home paths or API keys in code,
  tests, fixtures, docs or commit identities (use the GitHub handle and a `users.noreply.github.com` address).

## Working rules (from the project owner)

These rules apply to every human or AI contributor, including subagents.

**Read and obey [PRIVATE_RULES.md](PRIVATE_RULES.md) as well**, before you start work. It is ignored by Git, so it
exists only in the owner's main checkout (a new worktree does not have it: read it there).

**Private files** (owner instruction, 2026-12-19): `PRIVATE_RULES.md`, `REQUIREMENTS.md`, `PROGRESS.md` and
`ANSWERS.md` live only in the development workspace. What each is for, and the rules for handling them, are in
"Workspace files that are not in Git" above.

### Git and worktrees

- Parallel work happens in **git worktrees**, one branch per implementer (for example `worktree-agent-<id>`). Two
  implementers never own the same file at the same time.
- Every agent and subagent **always commits and pushes often**: commit every logical step, work in progress
  included, and push right after each commit, at least every ~15 minutes of work. Never leave work uncommitted or
  unpushed while continuing. Implementers push their worktree branch: `git push -u origin HEAD` after the first
  commit, then `git push` after every commit. Never force-push.
- **Branches: feature → `dev` → `main` → tag** (owner instruction, 2026-12-18). Feature branches (one per
  implementer, or per piece of work) are merged into `dev` through a pull request. When `dev` is ready to release,
  it is merged into `main` through a pull request, and the merge commit on `main` is tagged as the release. Nothing
  is committed straight to `main`, and `main` only ever receives `dev`. New feature branches start from `dev`.
- Implementers never push to or merge into `dev` or `main`. The integration owner reviews each feature branch,
  merges it into `dev` once its CI passes, and **pushes `dev` to the remote regularly**.
- **All development leads to a release** (owner instruction, 2026-12-22). Work is not finished when it is merged into
  `dev`: once `dev`'s CI is green, the integration owner carries on with the release steps below, without waiting to be
  asked, and reports the work as done only when the release is published and its install check has passed.
  **Releases never need the owner's approval**: do not ask for it or wait for it. The checks below still apply.
- For every release (a merge of `dev` into `main`), the integration owner must:
  1. On `dev`, increment `version` in `.claude-plugin/plugin.json` and `website/src/lib/site.ts` (a test compares them) to the
     next appropriate semantic version, move
     `CHANGELOG.md`'s `[Unreleased]` entries under that version, and ensure the `v<version>` tag does not exist.
  2. Open a pull request from `dev` into `main`, wait for its CI (the full suite) to pass, and merge it.
  3. Tag the merge commit on `main` as `v<version>` and push that tag to `origin`. Never move or force-push an
     existing tag.
  4. Check that `.github/workflows/release.yml` succeeds and publishes the GitHub release; investigate and report
     any failure. The tag push triggers builds for Linux and macOS on amd64 and arm64. Then check that
     `install-smoke.yml`, which follows it, passes on both runners.

### Progress log

- [`PROGRESS.md`](PROGRESS.md) (workspace file, not in Git) is the running progress log. Update it in the owner's checkout at least at every merge
  or milestone; it is not committed.
- Each entry gives the date and time, what landed (branches, commits), what is in flight, test results, and
  blockers or decisions.

### Answers to the owner

- **Never ask the owner a question unless the owner asks for one** (owner instruction, 2026-12-19). Decide from the
  rules, the PRDs and sensible defaults, say what you decided in the report, and carry on.

- Every answer to the owner goes both in the chat and in [`ANSWERS.md`](ANSWERS.md) (workspace file, not in Git) at
  the repository root of the owner's checkout. Add a new entry at the top with the date and time, the owner's question (quoted or briefly
  restated), and the answer as given in the chat. It is not committed.
- This applies to the integration owner, who talks to the owner. Subagents report to the integration owner, not to
  `ANSWERS.md`.

### Implementation agents

- Implementation subagents run on the **Fable** model; when Fable is rate-limited they are relaunched on
  **Opus 5.5**, taking over the stopped agent's worktree and branch. Research and review agents are not bound by
  this rule.
- Every implementation brief includes the git rules above and the acceptance checks below.

### Acceptance checks

- **The full test suite runs in CI, never on this machine** (owner instruction, 2026-12-18). Nobody, the
  integration owner included, runs the full `go test ./...` or `go test -race ./...` locally; cancel any such run.
  The full suite (vet, race tests, shell tests, staticcheck, govulncheck, cross-builds) runs in GitHub Actions on
  every pull request and every push to `dev` and `main`. A merge waits for that CI run to pass.
- Locally: `gofmt -l .` prints nothing, `go vet ./...` and `go build ./...` pass, and `go test` passes for the
  packages of the files changed, plus the end-to-end scripts of the feature.
- Implementers finish the job: a final report has no "left undone" list except explicit owner decisions.

## Facts about `claude --bg` that the code relies on

Verified against Claude Code 2.1.337 to 2.1.339, with 2.1.352 (the Wave 5 two-machine run) and with
2.1.356 (moves between two machines; `rsap doctor` warns outside 2.1.332 to 2.1.358):

- Every session has a messaging socket: `messagingSocketPath` in `~/.claude/sessions/<pid>.json`, and
  `$CLAUDE_CODE_MESSAGING_SOCKET` in its tools. It takes NDJSON lines
  `{"msgV":1,"type":"user","from":"uds:…","message":{… "<cross-session-message from=\"uds:…\">…"}}`.
  `SendMessage(to="uds:<any socket>")` writes such a line to that socket, and the receiver replies to `from`.
  RSAP rewrites `from` (`wire.RewriteFrom`) to a peer socket on the receiver's machine
  (`~/.rsap/peers/<machine>-<id>.sock`). No `crossSessionInbound` setting is needed.
- `claude --bg --name "[REMOTE] …" --permission-mode auto … "<prompt>"` prints `backgrounded · <8-hex id>`.
  `claude agents --json --all` maps that id to the full `sessionId`, and gives `pid`, `status` (busy/idle) and `state`.
- A **running** background session (even an idle one) cannot take a resumed message: `--resume` starts a *copy*,
  and passing any flags with `--resume` also makes a copy. To deliver a message: `claude stop <id>`, **wait until
  the pid is gone**, then `claude --bg --resume <full-uuid> "<msg>"` with no other flags.
- `--model M --agent A` on `claude --bg` are saved with the session; its transcript records them as
  `requestedModel` and `agentSetting`. `--bg` refuses `-p`/`--print`.
- A turn has finished when the transcript (`~/.claude/projects/*/<uuid>.jsonl`) contains one more
  `{"type":"system","subtype":"turn_duration"}` record.
- A message from another session is a `user` record with `"isMeta":true` and `"origin":{"kind":"peer"}` (2.1.356). It starts a turn.
  One that arrives in the middle of a turn is a record with `attachment.type` = `"queued_command"` instead (2.1.358); do not count its `queue-operation` lines.
- `SendMessage` refuses a `to` with an `@` anywhere, does not expand `~`, and refuses a socket that is a symlink; a hard link is taken (2.1.358). Every
  address RSAP prints for a session must pass this: `peers.AliasSocket`, `GroupSocket`, `SocketFor` (`daemon/address_test.go`).
- A session that stopped in the middle of a turn to ask its user something (a permission) has `"status":"waiting"` and `"waitingFor"` in
  `~/.claude/sessions/<pid>.json`. One that ended its turn with a question is `"state":"blocked"` in `claude agents`.
- `claude agents --json` takes seconds on a busy machine: cache it briefly and share one call between threads.
- `claude stop` returns before the process has exited. `rsap down` likewise tolerates a daemon that is already gone.
- `--resume <uuid>` finds the transcript in any project directory, and new turns are appended to that file. With no job of
  that ID on the machine it takes other flags (`--name`, `--model`, `--settings`, …) and keeps the ID; with one, flags make a
  copy. `claude rm <id>` removes the job and keeps the transcript. `~/.claude/jobs/<id>/state.json` has the flags
  (`respawnFlags`) and the worktree the session is in (`worktreePath`): a background session makes one before its first edit in
  a repository, unless its settings have `worktree.bgIsolation = "none"`. `claude rm` keeps a job whose worktree is not clean. `rsap move` rests on this (checked with 2.1.356).
- The gateway environment travels in `--settings ~/.rsap/claude-settings.json`, because the background service may
  have started without it.

## Testing

- The full suite runs in CI only (see Acceptance checks): `go vet ./... && go test -race ./...`, `staticcheck ./...`,
  `govulncheck ./...`, and the shell tests below. Locally, test only the packages you changed.
- `bash tests/install_test.sh`, `tests/launcher_test.sh`, `tests/readme_test.sh` (runs the README's install, join,
  upgrade and uninstall commands against a local release of the checkout), `tests/pii_test.sh` (no names, emails,
  hostnames, home paths or keys in tracked files).
- Live runs with real Claude Code: `tests/w1_e2e.sh`, `tests/w1_interactive.sh`, `tests/w2_e2e.sh`,
  `tests/w2_shortener.sh`, `tests/w3_claude_e2e.sh`, `tests/w7_pacing_e2e.sh` (a burst to one session),
  `tests/w10_workspace_e2e.sh` (hand-off, fetch, move, MCP), `tests/w11_lifecycle_e2e.sh` (idle stop, wake, time limit), `tests/w12_groups_e2e.sh` (groups).
  Where and with what to run them is in `PRIVATE_RULES.md`.
- `tests/w3_e2e.sh`: three real daemons, no gateway needed (full mesh, graceful leave, rejoin).
- `tests/w8_reach_e2e.sh`: outbound-only machines, a join through a member, links over a real `sshd` (needs `sshd`).
- `tests/nested_e2e.sh`: sessions that start sessions, on two daemons with a fake claude: rights, budgets, `stop --tree`.
- `tests/groups_e2e.sh`: fan-out spawns and groups, on three daemons with a fake claude; `GROUPS_OLD=<older rsap>` runs one of them with that version.
- `tests/results_e2e.sh`: results, waiting, notices to the parent and worktrees, on two daemons with a fake claude;
  `tests/w9_results_e2e.sh` is the same with real Claude Code.
- `tests/lifecycle_e2e.sh`: time limits, idle stops, turn budgets, `session.max_running` and `rsap gc`, on two daemons with a fake claude.
- `tests/workspace_e2e.sh`: `--repo`, fetch, cp, move and the MCP server, on two daemons with a fake claude.
- `tests/agents_e2e.sh`: sessions of the other coding agents on two daemons, with fakes of the four programs.
- `tests/ssh_e2e.sh`: sessions on SSH hosts without RSAP, from the first copy to purge and promotion (needs `sshd`).
- `.github/workflows/nightly-sim.yml`: 10,000 simulation seeds and 10 minutes of fuzzing per target, nightly. A
  fuzz failure uploads its input: check it in under the package's `testdata/fuzz/` with the fix.
- `tools/coverage.sh` measures statement coverage (PRD-38): the CI job `coverage` runs it over the module and the end-to-end scripts;
  `tools/coverage.sh ./internal/pki` measures one package. A `rsap` that a test or script builds with a plain `go build` counts too, if it
  ends other than by SIGKILL. A script that clears the environment must pass `GOCOVERDIR` on. `COVERAGE_MIN` in `ci.yml` is the threshold.
- `docs/PERFORMANCE.md` holds the measured S3 to S12; `nightly-load.yml` re-measures them, and the pull-request labels
  `load-nightly` and `load-soak` start it on a branch.
- `RSAP_SPOOL_MIN_FREE` (bytes) sets the spool's free-disk floor; the fault tests set it above the free space to
  simulate a full disk.
