# Progress: RSAP v2 (Go many-to-many mesh)

Last updated 2026-12-08 (after Wave 2). This file is a status snapshot. The detail lives in `prds/` (start at
`prds/README.md`, then `prds/WAVES.md`). Nothing described here is committed to git yet.

## The goal

Turn the Python plugin into a many-to-many hub, in Go, highly concurrent and performant:

1. any foreground Claude session can spawn a `RemoteClaudeSession` and a `LocalClaudeSession`;
2. any entities can message each other through Claude Code's own `SendMessage`, unfettered.

Decisions made with the user are recorded in `prds/DECISIONS.md` (D1 to D27).

## Where things stand

| Wave | What | Status |
|---|---|---|
| Planning | 22 PRDs, decisions log, parity matrix, wave plan | Done (`prds/`) |
| W0 | Spikes and skeleton | Done (`prds/WAVE0.md`) |
| W1 | One machine, `LocalClaudeSession` | Built; **S1/S2 latency criteria still open** (`prds/WAVE1.md`) |
| W2 | Two machines: mTLS, link, spool, remote spawn | Built; exit criteria met with real Claude Code; **three performance targets missed** (`prds/WAVE2.md`) |
| W3 | The mesh: gossip, replicated registry, any-to-any | Not started |
| W4 | Hardening: simulation, load tests, observability, security review | Not started |
| W5 | Release, installer, Python cutover | Not started |

The Python implementation is untouched and is still what the plugin ships.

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

- **S1 and S2 latency, deferred by the user to the very end of the project.** On ordinary runs
  neither target is met (hook p99 < 5 ms: met 1 in 3 runs; message p99 < 2 ms: met 0 in 3). At
  elevated priority S1 is met 5 of 5 and S2 4 of 5. The cause is the host: a C program with no Go
  runtime also sees a blocked thread wait about 70 ms in roughly 1 wake-up in 1,000
  (`spikes/stallprobe/`). Options at the revisit: a quiet host, accept "met at elevated priority",
  or change the targets. Not loosened in the meantime.
- One unexplained 8-minute hang seen once by a subagent in the new inline-delivery router path. It
  did not recur in 70 stress runs, so it is unexplained, not ruled out.
- The shipped plugin (`hooks/hooks.json`) is still the Python one, by plan, until the W5 cutover.
- macOS: only cross-vetted, never run. `staticcheck`, `govulncheck` and the GitHub workflow were
  never run.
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
guarantee. Not done: renewal, revocation, SWIM, relay, alias quorum (W3); regenerated screenshots.

## What to do next

1. **Decide how to treat Wave 1's open S1/S2 items** (the user said: revisit at the very end). The
   goal is paused on this. Either start Wave 2 with Wave 1 left open, or change the goal to "Wave 1
   complete except S1/S2".
2. **Wave 3** (`prds/WAVES.md`): SWIM membership, replicated registry, any-to-any routing, `--machine
   auto` with gossiped inventory, `@rsap`/`@all`/`@machine`, revocation. Decide first what to do about
   Wave 2's three missed performance targets (see `prds/WAVE2.md`).
3. Commit. Nothing from this work is in git: the repo's working tree also still shows the earlier
   Python-side changes as uncommitted.

## Where to look

| What | Where |
|---|---|
| Requirements, decisions, wave plan | `prds/README.md`, `prds/DECISIONS.md`, `prds/WAVES.md` |
| Wave results with every measurement | `prds/WAVE0.md`, `prds/WAVE1.md` |
| v1 requirement to v2 PRD mapping | `prds/parity.md` |
| End-to-end tests against real Claude | `tests/w1_e2e.sh`, `tests/w1_interactive.sh` (need `claude` and the gateway at `localhost:4000`) |
| Spike code and evidence | `spikes/` |
| Change history | `CHANGELOG.md` under `[Unreleased]` |
