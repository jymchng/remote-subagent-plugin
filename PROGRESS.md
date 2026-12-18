# Progress: RSAP v2 (Go many-to-many mesh)

Status snapshot, updated 2026-12-09 (`v2.0.0-rc2` released as a pre-release). The detail lives in `prds/` (start at
`prds/README.md`, then `prds/WAVES.md`).

## Log

### 2026-12-18 22:00 CET

- **PRD-16 commands built** (branch `w6-cli-commands`): `rsap machines [--detail]`, `resolve`, `alias set|rm|ls`
  (owner-only, reserved mesh-wide), `resume`, `tail` (new `Tracer.Subscribe`), `spool ls|stats|purge`, `config
  show`, `completion bash|zsh|fish`; `mesh revoke` and `spool purge` ask (P16-R10). Tests: five daemon tests on
  three real daemons, CLI tests on the real binary with fake sessions, completion kept equal to `Run` by a test;
  seven mutants all killed. `go test` of cli, daemon, obs, audit and the revoke fault tests pass. README, website
  (re-rendered), CHANGELOG, PRD-16 notes, WAVES updated.
- **Next:** S6 (throughput) redesign.

### 2026-12-18 21:00 CET

- **Released 2.3.1** (Wave 5): #31 (tested Claude Code range to 2.1.352, soak accepted at 3 h by the owner, 2.3.0) and
  #32 (`dev` → `main`) were tagged `v2.3.0`, whose release workflow failed in verify on a flaky test
  (`TestAliasQuorumMajority` asked during the alias conflict it creates); nothing was published and the tag stays. #33
  fixed the test and set 2.3.1, #34 merged `dev` into `main` (`e63203a`), tag `v2.3.1`: release run 50371315978
  passed (gate against v2.3.0, tests, four builds, cosign, SBOM), 8 assets, the latest stable release, notes from
  the CHANGELOG. The install smoke that follows it passed on Linux and macOS (2 s each). The website serves the new
  screenshots.
- **Next:** the PRD-16 commands not built yet (owner: build them next), then S6.

### 2026-12-18 19:40 CET

- **Landed in `dev`:** #28 (release gate against the previous release, notes from `CHANGELOG.md`,
  `install-smoke.yml`, installer re-run fix), #29 (a spawned session is told it will be messaged and how to answer).
  In review: `w5-evidence` (screenshots, README, website, PARITY, WAVES, this entry).
- **Wave 5 exit met:** the README install reaches a green status in 2 s on clean Linux and 5 s on macOS CI runners,
  re-runs and uninstalls cleanly; it also installed both machines of the two-Codespace run.
- **Two-Codespace run** (Claude Code 2.1.352, `gpt-6-luna` through the forwarded gateway): spawning both ways,
  `claude agents`, `rsap ls`, a recorded `SendMessage` round trip, the URL shortener on beta (3 passed, 95%, checked
  with `pytest --cov` by the tester). Found that a remote session's reply was denied by the auto-mode check (#29).
  Both Codespaces deleted.
- **Soak verdict:** stopped by the owner at 3.0 h to free a Codespace. 5,400,001 sent and received, goroutines flat,
  summed RSS +3% from 1.1 h to 3.0 h. The owner's 12 h rule cannot be applied to 3 h: the 24 h soak stays unmet.
- **Tests:** CI green on #28 and #29 (install smoke on Linux and macOS included); hook, daemon, cli and the shell tests
  locally. Each fix has a test that fails without it.
- **Open:** release 2.3.0; a 24 h soak; S6; PRD-16 commands not built (`machines`, `resume`, `tail`, `alias`, `spool`,
  `config`, `completion`).

### 2026-12-18 17:00 CET

- **Decisions (owner):** release 2.2.0 now, without waiting for the soak; S6 is a known gap, redesigned after the
  release; the margin on a target is 2x; a soak passes if its last 12 h are flat (RSS under 10% growth, nothing lost,
  goroutines steady).
- **Re-graded at 2x:** S6, S10's idle CPU and S3 on the Codespace miss; the rest are met (docs/PERFORMANCE.md).
- **Released 2.2.0:** #25 (version, changelog, re-grade) into `dev`, #26 `dev` into `main` (`87cfbe6`), tag `v2.2.0`.
  CI green on both; `release.yml` run 50335041730 succeeded, 8 assets, the latest stable release.
- **In flight:** the 24 h soak at 1.2 h: summed
  RSS 1,008 MiB, all messages delivered, goroutines flat at about 13,500; m00's live heap 47 to 55 MB in 50 minutes.
  A local job keeps the Codespace awake every 25 minutes.

### 2026-12-18 16:10 CET

- **Landed in `dev`:** #20 (mesh: batches of up to 64 with one fsync, the lost wake-up fixed), #21 (inotify
  discovery, start beside reconcile, lookup timing; the nightly load at the runner's scale), #22 (ready within
  200 ms of settling, cached registry digests, the benchmark gate's alignment floor), #23 (memory leak: one context
  per mesh machine worker, found by the 5.5 h soak). `dev` at `04597ec`.
- **Tests:** CI green on each before merging. The nightly load job runs again (the earlier one starved its runner
  until it lost contact with GitHub). Each fix has a test that fails without it.
- **Measured (Codespace, `04597ec`; docs/PERFORMANCE.md):** S3 p99 786 to 41 ms (7.2 ms on the CI runner), S10 idle
  CPU at 10,000 entities 12% to 2.9%, S11 1.12 to 0.32 s, S5 25 machines on one Codespace (full links in 3.8 s), S6
  6,082 msg/s. Within the owner's 200% margin every SLO is met except S6 and S3 on the Codespace.
- **In flight:** the 24 h soak on Codespace `w4-perf2-bench` (`04597ec`, 500 msg/s over 5 machines), started
  14:48 UTC; the first 20 minutes grew far slower than the failed run.
- **Blockers or decisions:** S6 needs about 5.5x less CPU per message (pebble point reads on the ack and dedup
  paths, a socket dial per local delivery): a design change, not a fix. Not released.

### 2026-12-18 10:45 CET

- **Landed in `dev`:** Wave 4. `w4-obs` (#13), `w4-security` (#12), `w4-sim` (#16), the integration branch
  `w4-integrate` (#17) and `w4-perf` (#15). The four implementers had stopped on a rate limit; the work was finished
  by the integration owner and one implementer (perf).
- **Integration (#17):** security S-2 and S-4 (patches from the review), S-5, S-6, S-13, S-14, S-15 fixed, and S-3,
  hardening and the audit trail wired, each with a test that fails without it. Two `wire` parser bugs found by the
  first nightly fuzz run, fixed. Fault injection on real daemons (`internal/faults`, nine faults), which found that a
  send to a revoked machine's session was acknowledged (fixed). A clock-jump fault in the simulation. Two flaky
  tests fixed (`rsap top` rate, a port race in the fault tests).
- **Tests:** CI green on every merged PR, including the benchmark gate and the GOMAXPROCS=1 job. Nightly simulation:
  10,000 seeds pass; 10 of 12 fuzz targets clean for 10 min, the other two found the `wire` bugs and then ran 10 min
  clean locally after the fix.
- **In flight:** the nightly load run (runs/50261629633) and a 5.5 h soak (runs/50261614266), both on the perf branch.
- **Slip:** the first docs PR (#18) also committed the owner's session transcript (`CLAUDE_UW_*.txt`: home paths
  and the work log, no keys). The PII check in CI caught it; the PR was closed, its branch deleted, and the file
  pattern is now in `.gitignore`. The commit stays reachable through the closed PR on GitHub.
- **Blockers or decisions:** the Wave 4 exit is not met in full: S3, S6, S10 and S11 at 10,000 miss and S5 is not
  shown (fixes named in `docs/PERFORMANCE.md`); a 24 h soak needs a self-hosted runner; whether the dedup "delivered"
  record may skip fsync.

### 2026-12-18 04:08 CET

- **Landed:** `wave3-mesh` merged into the new `dev` branch (#10, `d293694`), then `dev` into `main` (#11, `9bbc1d3`),
  tagged `v2.1.0`. The release workflow succeeded; `v2.1.0` is the latest stable release (8 assets).
- **Process:** branches now go feature → `dev` → `main` → tag, and the full suite runs only in CI (owner rules, in
  `AGENTS.md` and `CLAUDE.md`). CI also runs on pushes to `dev`.
- **Tests:** CI passed on #10 and on the `dev` push. On #11 the `go` job failed once on a flaky test
  (`TestWithoutIndirectProbesTheBrokenPathSuspects`: it polled a state that lasts milliseconds) and passed on rerun;
  the same commit had passed in the `dev` push run. The merge and tag went ahead before that rerun, by mistake.
  The test is fixed on `fix-swim-flake` (it counts suspicions; 20 race runs pass; with indirect probes on, it fails).
- **In flight:** Wave 4, four implementers on Fable, each in its own worktree and branch from `dev`: `w4-obs`
  (PRD-18), `w4-security` (PRD-22), `w4-sim` (PRD-20 simulation, faults, fuzzing, golden tests), `w4-perf` (PRD-19 and
  the three missed Wave 2 targets). Each opens a draft pull request into `dev`.
- **Blockers or decisions:** none.

### 2026-12-17 19:39 CET

- **Landed on branch `wave3-mesh` (pushed, not merged):** automatic certificate renewal (`9025f3c`, `36888bd`); the
  session limit and alias grants on disk (`6e0a127`); the two-level registry digest (`c015209`, whose message names
  the session limit by mistake; tests in `d5cc99b`). Wave 3 has no open in-scope item left.
- **In flight:** nothing.
- **Tests:** the full `go test -race ./...` passed before the last two small changes (recording old serials at renewal,
  lint fixes). Re-running the mesh package after them failed about once in five runs on a busy machine: two tests read
  a state before a closing link had settled. Both tests are fixed (72 repeats under load, then four clean runs of the
  package). `go vet`, gofmt, staticcheck, govulncheck with the release
  toolchain, and the installer, launcher, README, personal-data and `tests/w3_e2e.sh` scripts pass. Run between two
  separate machines: 61-day-old certificates renewed over the link with no restart, and a real Claude session was
  started on the other machine and answered two messages.
- **Blockers or decisions:** opening the pull request, and the version number for the merge.

### 2026-12-17 17:24 CET

- **Landed on branch `wave3-mesh` (pushed, not merged):** `e872456`, the Wave 3 code, which until now existed only
  as uncommitted files; `1de3da3`, the owner's working rules in `AGENTS.md`.
- **In flight:** nothing.
- **Tests:** `go vet ./...` and `gofmt` clean; `go test` passes for `internal/mesh`, `internal/registry`,
  `internal/pki` and `internal/router`; `tests/pii_test.sh` passes. Not run: the full suite, `-race`, the other shell
  tests and the live runs.
- **Blockers or decisions:** merging needs a version number. `evidences/w3-claude-e2e.log`, which the docs cite, is
  ignored by Git (`*.log`) and contains home paths, so it is not in the repository.

## The goal

Build a many-to-many hub, in Go, highly concurrent and performant:

1. any foreground Claude session can spawn a `RemoteClaudeSession` and a `LocalClaudeSession`;
2. any entities can message each other through Claude Code's own `SendMessage`, unfettered.

Decisions made with the user are recorded in `prds/DECISIONS.md` (D1 to D27).

## Where things stand

| Wave | What | Status |
|---|---|---|
| Planning | 22 PRDs, decisions log, parity matrix, wave plan | Done (`prds/`) |
| W0 | Spikes and skeleton | Done (`prds/WAVE0.md`) |
| W1 | One machine, `LocalClaudeSession` | Built; every exit criterion met (the hook/message latency targets were removed, 2026-12-09) |
| W2 | Two machines: mTLS, link, spool, remote spawn | Built; exit criteria met with real Claude Code; **three performance targets missed** (`prds/WAVE2.md`) |
| W3 | The mesh: gossip, SWIM, any-to-any, relay, revocation, persistence | Done; the exit run (four pairings, alias race) passed with real Claude sessions (`evidences/w3-claude-e2e.log`) |
| W4 | Hardening: simulation, load tests, observability, security review | Not started |
| W5 | Release and installer | Done for `v2.0.0-rc2`; the Python version was deleted, not migrated |

## Wave 0 (done)

Four spikes, each with code under `spikes/` and a recorded decision:

- **Hooks:** `PreToolUse` can be an `http` hook. `SessionStart` cannot (the docs say it is
  command-only), so it is a command hook. The Agent tool accepts `name`, `mode` and an enum `model`
  but strips unknown fields such as `machine`, and `updatedInput` works.
- **Peer sockets:** eager sockets are fine up to 10,000 (about 30 MiB).
- **Multiplexer:** build in-tree, with bulk traffic on its own TCP connection.
- **Spool:** `pebble`, about 15k appends/s on a real disk. The per-daemon 100k/s target was
  restated, since 100k/s was a mesh-wide figure.
- Also: Go module and CI workflow, golden files for Claude's formats (3 recorded, 1 synthetic),
  captured payloads for 12 hook events.

## Wave 1 (built, one criterion open)

**Code:** about 11,400 lines of Go plus about 9,500 lines of tests, in `cmd/rsap` and
`internal/{entity,registry,wire,router,peers,discover,inventory,spawn,hook,daemon,cli,version}`.

**What works, verified against real Claude Code 2.1.339 and the live gateway:**

- A real `claude -p` calls `Agent(subagent_type="LocalClaudeSession")`; the Go daemon's HTTP hook
  answers with a `[DO NOT BE ALARMED]` deny and starts a durable `[LOCAL]` `claude --bg` session
  (`tests/w1_e2e.sh`, passed twice).
- A foreground session `SendMessage`s that session through a peer socket and it answers.
- An unrelated interactive `claude` (no plugin loaded, run in tmux) is discovered, receives
  `rsap send`, and receives an unsolicited message from a background session
  (`tests/w1_interactive.sh`, passed).
- CLI: `serve up down status ls send spawn stop doctor hook`, plus `doctor --hooks`, `--wire` and
  `--fix`.
- `go vet` and `gofmt` clean; `go test -race ./...` passes for every package on the final code.

**What is open:**

- One unexplained 8-minute hang seen once by a subagent in the new inline-delivery router path. It
  did not recur in 70 stress runs, so it is unexplained, not ruled out.
- `staticcheck`, `govulncheck` and the GitHub workflows have since run (see `prds/PARITY.md`).
- Cold scan of 1,000 session files takes 0.5 to 1.1 s (target restated to under 2 s).

## Things the real runs taught us (not visible from unit tests)

- A peer socket must stay silent: a reply line makes Claude's `SendMessage` report "Timed out
  sending", though the message arrived.
- `hook.Server.Serve` and `Shutdown` raced (found by `-race`).
- The Agent tool requires `description`; a gateway model id must be set explicitly or the model
  passes `sonnet` and the gateway rejects it.
- The first versions of both end-to-end scripts passed while checking too little (the foreground
  model's paraphrase, the TUI screen). They now read the transcripts Claude Code wrote.
- `claude agents --json` entries for background sessions carry no `pid` or `status`, contradicting
  `AGENTS.md`.

## How the work was done

Subagents built the Wave 1 packages (`wire`/`router`, `peers`, `discover`/`inventory`, `spawn`,
`hook`) and later the `spawn`/`stop`/`doctor` commands, the latency optimisation and
`doctor --wire`/`--fix`. Two tasks had to be redone: the first router agent reported done twice with
no files written, and one agent was stopped by a misclick. Every package was verified directly with
`go vet` and `go test -race` before being counted. I wrote the registry, entity types, daemon,
admin protocol, base CLI and both end-to-end scripts myself.

## Wave 2 (built, performance targets missed)

New packages `meshproto`, `pki`, `link`, `spool`, `rpc`, `mesh`; new commands `rsap mesh init|token|join|ls`
and `rsap spawn remote`. Verified against real Claude Code with two real daemons
(`tests/w2_e2e.sh`, `tests/w2_shortener.sh`, both passed on the final code; both Wave 1 scripts and
`go test -race ./...` still pass):

- the mesh forms from a join token, both sides list each other up, a reused token is rejected;
- a foreground `claude -p` on alpha starts a `[REMOTE]` session on beta; it runs only on beta;
- two-way `SendMessage` through the mesh; a SIGKILLed daemon loses no acknowledged message (the 400-append
  fault injection at the Go level, and a paced live burst);
- the FastAPI URL shortener built on beta: 7 tests, 97% coverage, checked by our own `pytest --cov`.

**Missed, measured on the shared host, not deferred by the user:** spool append rate (3.2 to 4.6k pairs/s vs
10k/s target), link CTRL latency under a saturated message class (p99 about 100 ms vs 20 ms), link throughput
(82k one-way frames/s vs 200k/s). **Finding:** Claude Code drops cross-session messages that arrive faster
than about 1/s (a plain session with no mesh kept 42 of 200), so delivery to the socket is all RSAP can
guarantee. Not done: regenerated screenshots; wider messaging runs (a later release).

## What to do next

1. **Wave 4** (`prds/WAVES.md`): hardening. Decide first what to do about Wave 2's three missed
   performance targets (see `prds/WAVE2.md`).
2. Run the messaging rounds again with recordings (they were tested, not recorded).

## Where to look

| What | Where |
|---|---|
| Requirements, decisions, wave plan | `prds/README.md`, `prds/DECISIONS.md`, `prds/WAVES.md` |
| Wave results with every measurement | `prds/WAVE0.md`, `prds/WAVE1.md` |
| End-to-end tests against real Claude | `tests/w1_e2e.sh`, `tests/w1_interactive.sh` (need `claude` and a gateway) |
| Spike code and evidence | `spikes/` |
| Change history | `CHANGELOG.md` under `[Unreleased]` |
