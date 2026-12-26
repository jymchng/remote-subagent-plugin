# PRD-26: Session lifecycle policies: time limits, idle stop and clean-up

Status: built (2026-12-25), see "As built". Builds on PRD-11 (stop, wake), PRD-24 (turn state) and PRD-25 (work dirs).

## Summary

Sessions started through RSAP run until someone stops them, and their work dirs, transcripts and registry
entries stay forever. A busy mesh piles up idle `claude` processes holding RAM, and stopped sessions crowd
`rsap ls` and the SessionStart context. This PRD adds per-session and per-machine policies: a maximum run time,
stop-when-idle, a cap on concurrent sessions, and garbage collection of what stopped sessions leave behind.

## Motivation

- Each idle `claude --bg` process holds hundreds of MiB. The resource guard (P11-R12) refuses new spawns once a
  machine is full, so forgotten sessions block new work.
- A runaway session (a loop of tool calls in auto mode) has no stop other than a human noticing.
- `~/rsap-work/` grows without bound; PRD-25 hand-offs make it grow faster.

## Requirements

- P26-R1. **`--timeout <dur>`** on a spawn: the session is stopped when it has existed this long (wall clock),
  whatever it is doing. Default none (`session.default_timeout`).
- P26-R2. **`--idle-stop <dur>`** on a spawn: the session is stopped after it has been idle (PRD-24 `turn_state`)
  this long. Default none (`session.default_idle_stop`, D35). A stopped session is still woken by a message (P11-R7),
  so idle stop frees memory without losing the session: this is the main lever.
- P26-R3. **Turn budget.** `--max-turns <n>`: after the nth finished turn, further messages are refused with a
  drop notice (`turn_budget_exhausted`, PRD-23) and the session is stopped. Default none.
- P26-R4. **Per-machine cap.** `session.max_running` (default 0, no cap; D35) bounds the
  running RSAP-started sessions on a machine. A spawn or wake beyond it first idle-stops the longest-idle session;
  if none is idle, the spawn fails with `machine_full` (auto placement then tries the next machine, PRD-13).
- P26-R5. **Clean-up.** `rsap gc [--dry-run] [--older-than 7d]` removes, for sessions stopped longer than the
  threshold: the work dir (unless kept, P25-R7), the registry entry and the alias reservation. Transcripts in
  `~/.claude/projects` are never deleted by RSAP (they are Claude Code's). The daemon runs the same clean-up daily
  with `session.gc_after` (default 0, never; D35). A work dir with changes that are in no commit or on no
  other machine is kept, and named.
- P26-R6. **Notice before stop.** A policy stop sends the parent a message (`[rsap] builder stopped: idle 2h`)
  through the paced inbox, and writes an audit record with the policy that fired.
- P26-R7. **Visibility.** `rsap ls` shows each session's remaining time and idle-stop deadline; SessionStart lists
  only running and idle sessions, as today.
- P26-R8. **Policies travel with the session.** They are stored with the entity (registry, PRD-07), so a daemon
  restart and a `rsap resume` keep them. `rsap policy set <addr> --idle-stop 30m` changes them on a live session.

## Design

- One timer wheel per daemon (shared with PRD-23's inbox wheel) holds every deadline; no goroutine per session.
- Idle stop uses the existing stop path (`claude stop`, wait for pid exit). A later message wakes the session
  through the existing `--resume` path, so the model sees no difference except latency.
- The cap in R4 counts only sessions this machine started for RSAP (`[LOCAL]`/`[REMOTE]` labels), never a user's
  foreground session.

## Interfaces

- Flags: `--timeout`, `--idle-stop`, `--max-turns`. CLI: `rsap gc`, `rsap policy set|show`.
- Config: `[session] default_timeout`, `default_idle_stop`, `max_running`, `gc_after` (reloadable).

## Acceptance criteria

- A session with `--idle-stop 1m` is stopped about a minute after its first turn ends; a message 5 minutes later
  wakes it and gets an answer.
- `--timeout 30s` on a session told to `sleep 300` stops it within 35 s and notifies the parent.
- With `max_running = 2` and two busy sessions, a third spawn fails with `machine_full`; with one of them idle, the
  third spawn succeeds and the idle one is stopped.
- `rsap gc --dry-run` lists exactly the stopped sessions older than the threshold, and `rsap gc` removes their work
  dirs and registry entries and nothing else.

## Risks

- Stopping an idle session loses its in-memory state (background shells, watchers it started). The parent notice
  says so; `--idle-stop 0` opts out.

## Open questions

- None. The defaults proposed first (2 h, 14 d, a cap by RAM) would have ended sessions and deleted files unasked (D35).

## As built

2026-12-25, R1 to R8. `daemon/policy.go` holds the policies and the loop, `daemon/gc.go` the clean-up, `spawn/policy.go` what a session is doing
and a stop that can be called off, `workspace/unsaved.go` the check for work that is nowhere else.

- **Where a policy lives.** On the session's machine, in `RSAP_HOME/policies.json`, not in the registry entry: machines with an older rsap
  reject signed registry frames with fields they do not know. Other machines ask for it (workspace request `policy`), which also tells
  whether a machine knows policies: one that does not refuses the flags. `rsap ls` asks all machines at once and waits a second at most.
- **One loop, no wheel.** One timer per daemon looks at the sessions with an idle stop or a turn budget twice a second, and sleeps until the
  next deadline otherwise, at most a minute. No goroutine per session.
- **Idle** is: the last turn has ended and Claude Code does not say busy or waiting. A turn that was broken off counts as over when the
  session says idle and its transcript has been quiet for a minute. A message that arrives during an idle stop calls the stop off or wakes
  the session. In the 300 ms before the last look only the daemon knows that a stop is under way, and holds messages back: the registry says
  `stopped` when the process has gone, so no waiter, budget or other machine takes a stop that is called off for a real one.
- **A crash** during a stop. The reason is written to `policies.json` before the stop. The next daemon tells the parent if the session has
  stopped, and otherwise looks at the policy again.
- **Clocks.** Deadlines are wall-clock times. A jump against the monotonic clock of more than 5 s is split, with the time since boot, into
  sleep and a clock that was set. Setting the clock moves all deadlines along. Sleep counts for `--timeout`, and not as idle time.
  Where the time since boot is not known (macOS), a jump forward counts as sleep.
- **After `--timeout` and `--max-turns`** messages are refused until `rsap policy set` gives more, with `time_limit_reached` (new) and
  `turn_budget_exhausted`. R1 did not say so; waking the session would have defeated the limit.
- **R4** counts a session that is being started. `--idle-stop 0` also exempts a session from making room. A move to a full machine follows the same rule.
- **R5** deletes only directories that RSAP recorded when it made them. `rsap fetch` tells the session's machine which commit has arrived. Files
  in a directory without a repository count as work that is nowhere else. So do files that Git ignores (`.env`, a local database), because
  `rsap fetch` does not bring them; `rsap gc --ignored` accepts the loss of those and of nothing else, and `session.gc_after` never does. This
  also holds for the worktree that `claude rm` deletes. An ignored directory such as `node_modules` is named and not walked. A session with such work keeps its entry too, so that it can still be
  fetched. A dry run and a real one use the same code.
- **Cost for everybody else.** The router asks `Config.Before` ahead of each write. For a session without a policy that is one lookup in a map that
  is never changed, without a lock (93 ns, no allocation, `BenchmarkBefore`). A message costs 85 allocations, as without policies
  (`BenchmarkPeerMessage`).
- **For later.** A token budget (PRD-42) is one more entry of the table `limits`; a queue (PRD-31) replaces the refusal in `makeRoom`.
- **Tests.** `daemon/policy_test.go`, `daemon/gc_test.go`, `spawn/policy_test.go`, `workspace/unsaved_test.go`, `tests/lifecycle_e2e.sh`.
  `tests/w11_lifecycle_e2e.sh` checks the first two acceptance criteria with real Claude Code. It has not passed yet: when it was written, the
  test model had reached its usage limit.
