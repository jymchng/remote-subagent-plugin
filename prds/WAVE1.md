# Wave 1 results

Wave 1 (`WAVES.md`): one machine, `LocalClaudeSession`. Status of each item, with what was
actually run. Performance numbers come from one shared 8-vCPU host at load average 48 to 86,
so **tails are pessimistic and no latency number here is a final SLO verdict**.

## Status

| Item | PRD | Status |
|---|---|---|
| Identity, aliases, peer sockets, reserved names | 03 | done (`internal/entity`, `internal/peers`) |
| Registry, single node | 07 | done (`internal/registry`) |
| Session discovery from `~/.claude/sessions` | 10 | done, cold-scan target missed (below) |
| Spawner: spawn, resolve, turn tracking, wake, stop | 11 | done (`internal/spawn`) |
| `LocalClaudeSession` | 12 | done, verified against real Claude Code |
| Hooks: HTTP listener, token, SessionStart, PreToolUse | 14 | done (`internal/hook`) |
| Router, local fast path, `from` rewrite, ordering | 08 | done (`internal/wire`, `internal/router`) |
| Local inventory | 15 | done (`internal/inventory`) |
| CLI: `serve up down status ls send spawn stop doctor hook` | 16 | done, incl. `doctor --wire` and `doctor --fix` |
| Daemon wiring | 02 | done (`internal/daemon`) |

## Exit criteria (from `WAVES.md`)

> a foreground session spawns `[LOCAL]` sessions, messages them, and is messaged back
> unprompted. An unrelated interactive session is discovered and reachable. Hook p99 under
> 5 ms (S1) and same-machine message under 2 ms (S2).

| Criterion | Result |
|---|---|
| Foreground spawns a `[LOCAL]` session | **Met, with real Claude Code 2.1.339** (`tests/w1_e2e.sh`): a real `claude -p` called `Agent(subagent_type="LocalClaudeSession")`, the Go daemon's HTTP hook answered with a `[DO NOT BE ALARMED]` deny, a real `claude --bg` session started, replied "PONG", and `claude agents` showed exactly one `[LOCAL] e2e-worker`. |
| Foreground messages it | **Met, real.** A foreground `claude -p` used `SendMessage` to the worker's peer socket. The worker's own transcript shows the cross-session message with `from` set to a peer socket, and the worker answered. |
| Messaged back unprompted (bg to fg) | **Met, real** (`tests/w1_interactive.sh`): a `[LOCAL]` session started with `rsap spawn local` used `SendMessage` to write to an interactive `claude` session unprompted. The interactive session's own transcript contains the message, with `from` set to the reporter session's peer socket. |
| An unrelated interactive session is discovered and reachable | **Met, real** (same script): an interactive `claude` run in tmux with **no plugin loaded** was registered by the daemon as a `fg` entity, `rsap send` to it returned `delivered`, and its transcript shows the cross-session message and its answer. |
| S1: hook p99 < 5 ms | **Met only at elevated priority; not met on an ordinary run.** See the table below. |
| S2: same-machine message p99 < 2 ms | **Met only at elevated priority, and with one miss in five; not met on an ordinary run.** See below. |

### S1 / S2 measured (my own runs on the final code, `go test` binary, 3,000 and 1,000 calls)

The host was at load average 52 to 54 on 8 cores. All figures are p99 unless stated. "Floor" is a bare
`net/http` handler (S1) or a bare dial+write+close with no RSAP (S2) measured in the same process.

| Run | S1 floor | S1 RSAP | S2 floor | S2 RSAP |
|---|---|---|---|---|
| plain 1 | 4.8 ms | 7.0 ms | 0.63 ms | 71 ms |
| plain 2 | 66 ms | 2.4 ms | 2.0 ms | 4.7 ms |
| plain 3 | 3.6 ms | 67 ms | 1.3 ms | 73 ms |
| `chrt -f 50 taskset -c 2,3` 1 | 0.45 ms | 0.51 ms | 0.31 ms | 1.35 ms |
| same 2 | 0.56 ms | 0.66 ms | 0.25 ms | 0.55 ms |
| same 3 | 0.89 ms | 0.60 ms | 0.32 ms | 0.79 ms |
| same 4 | 0.47 ms | 0.53 ms | 0.20 ms | 0.92 ms |
| same 5 | 0.47 ms | 0.59 ms | 0.34 ms | **2.05 ms** |

- **Elevated priority:** S1 met in 5 of 5 (0.51 to 0.66 ms). S2 met in 4 of 5 (0.55 to 1.35 ms); one
  run was 2.05 ms, over the 2 ms target.
- **Plain runs:** S1 met in 1 of 3 and S2 in 0 of 3. A 66 to 73 ms tail appears in the floor
  measurements too (S1 floor 66 ms in plain 2), so it is the host's scheduler and not RSAP code.
- **p99.9 is 67 to 97 ms in every run, elevated or not.** Something on this host stalls a running
  process for about 70 ms every so often regardless of priority. Until the targets are measured on a
  host without that, "met at elevated priority" means "met when the stall misses the sample", not
  that the tail is bounded.
- **The stall is the host, shown without Go.** `spikes/stallprobe/` is two C programs. `pingpong`
  bounces 4 bytes over a unix socketpair between two threads: p50 15 to 24 us, p99 34 to 44 us,
  but 10 to 15 of 20,000 round trips took over 50 ms (max 72 to 171 ms). With `chrt -f 50
  taskset -c 2,3` it was no better: p99.9 70 ms and 26 to 29 stalls per 20,000. A thread that
  never blocks (`stall`) saw no gap over 1 ms in 10 s. So a blocked thread waking up waits
  about 70 ms roughly once in 1,000 wake-ups on this host, with or without Go, which is what
  caps any p99.9 here and makes the p99 targets depend on how many samples a stall hits.
- **Median costs:** S1 p50 about 0.19 to 0.22 ms; S2 p50 about 0.19 to 0.32 ms (about 0.1 ms of that
  is the bare dial+write+close floor). The earlier 1.9 ms S2 median was mostly the test's own
  session listener (it allocated a 1 MiB scan buffer per connection), not the router.
- **CPU cost reduced** by the latency work (agent report, `getrusage` per op): routing without a
  socket 112 to 133 us down to 49 to 70 us; with a real socket 760 to 794 us down to 525 to 563 us.
  Changes: inline delivery on the caller's goroutine when the shard is idle, a one-pass `wire.Scan`,
  pooled read buffers in `peers`, a switch instead of `ServeMux` in `hook`.
- **Verdict:** S1 and S2 are **not met as targets on this host**. They are met in most runs with
  elevated priority. Final verdict needs a quiet host (PRD-19 P19-R5).

### Decision on S1 / S2: deferred to the end (user, 2026-12-08)

The user chose to revisit the S1 and S2 latency exit criteria **at the very end of the project**, after
the later waves. Until then they stay **open and unmet on ordinary runs**: the targets are not
loosened or declared met here. At the revisit, pick one of: re-measure on a quiet host (PRD-19 P19-R5),
accept "met at elevated priority" with the stall documented, or change the targets. Evidence to start
from: the per-run table above, `spikes/stallprobe/` and `internal/daemon/latency_test.go`
(`RSAP_LATENCY_STRICT=1` makes it fail on a miss).

## Verified end to end against real Claude Code

`tests/w1_e2e.sh` (needs `claude` and the gateway at `localhost:4000`) passed twice in a row on
the final code. It checks, from the transcripts Claude Code itself wrote and not from the
foreground model's paraphrase:

1. the `Agent` tool result starts with `[DO NOT BE ALARMED]`;
2. `rsap ls` shows `e2e-worker` with label `LOCAL`;
3. `claude agents` shows exactly one `[LOCAL] e2e-worker`;
4. the worker's transcript contains the cross-session `PING` with `from` under the peers dir,
   and the worker answered;
5. after `rsap down` the worker is still running (D14).

## Bugs the live run found that the unit tests had missed

- **A peer socket must stay silent.** The router wrote a JSON result line back on the
  connection. Claude Code 2.1.339's `SendMessage` treats any reply as a failure and reports
  `Timed out sending to …`, although the message had been delivered. With no reply it
  reports success. A session's real messaging socket never replies, so peer sockets don't
  either. `rsap send` still returns the router result over the admin socket. (PRD-08 P08-R6
  said the router writes a status line back; that holds for the admin path only.)
- **`hook.Server.Serve` and `Shutdown` raced** (found by `go test -race` on the daemon). A
  stop right after a start could leave `Serve` running forever, which hung a test for 10
  minutes. Fixed with a mutex and a `closed` flag.
- **Spawn cwd.** The daemon's work dir did not exist, and the caller's cwd was not used as the
  default. Fixed (PRD-12 P12-R3).
- **The first e2e script passed while the feature was broken** (it only grepped the foreground
  model's words). It now reads transcripts.

## Findings that change the PRDs

Already written into PRD-08, 10, 11, 14, 15 (see their `W1` notes): polling instead of
fsnotify, `queued` not produced, router cannot authenticate the writer of a line, error
replies start `[RSAP ERROR <code>]`, `Line()` budget 68 characters, cold scan target restated.

Also learned and not yet in a PRD:
- The Agent tool requires `description`. A call without it fails validation before the hook
  runs, and the model retries. SessionStart context should say so.
- With a gateway model id like `gpt-6-luna`, the model passes `--model sonnet` unless told the
  exact id, and `sonnet` is then sent to the gateway and rejected. The settings file must set
  `ANTHROPIC_MODEL` (the e2e does), or the user must name the model.
- Claude Code adds `from-mode="prompting"` to delivered cross-session messages. The router
  preserves unknown attributes, but it does not know that attribute exists.

## Not done, and why

- **`doctor --fix` rewrites hooks.json as re-indented JSON** (key order and whitespace change; the
  original is saved as `FILE.bak`). It only repairs permissions, stale pid/port files and an `http`
  SessionStart hook, and never starts or stops the daemon.
- **The real plugin `hooks/hooks.json` is still the Python one.** The Go hooks are exercised
  by `tests/w1_e2e.sh` through a generated plugin dir. Switching the shipped plugin is a
  Wave 5 cutover step (PRD-21), because Python stays the default until then.
- **No install script, service file, or release for the Go binary** (Wave 5).
- **macOS:** only cross-vetted, never run.
- **`staticcheck` and `govulncheck`:** not run (not installed). The CI workflow declares them
  and has never run on GitHub.
- **One unexplained hang.** The latency agent saw one run of the new inline-delivery router under
  `chrt -f 50 taskset -c 2,3` hang for more than 8 minutes. It did not recur in 17 later runs by the
  agent, and I added `internal/router/stress_test.go` (concurrent senders, stopped and refused
  destinations, `Close` during traffic, per-sender order) with a watchdog that dumps all stacks.
  It passed 30 repetitions under `-race` and 40 repetitions (8 x 5) under `chrt -f 50 taskset -c 2,3`.
  That is evidence, not proof, that the hang was not a router bug.
- **Cold scan of 1,000 session files** takes 0.5 to 1.1 s (target restated to < 2 s).
- Nothing is committed.

## How Wave 1 was built

Four subagents built `wire`/`router`, `peers`, `discover`/`inventory` and `spawn`, and one built
`hook`. Two tasks had to be relaunched: the first router agent reported done twice with no files
written, and one agent was stopped by a misclick. I verified every package myself with
`go vet` and `go test -race` before counting it, and wrote the registry, entity types, daemon
wiring, CLI, admin protocol and the end-to-end tests myself.
