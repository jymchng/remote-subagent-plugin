# PRD-40: Idle cost: a daemon nobody uses costs nothing

Status: scheduled (Wave 7). Extends PRD-10, PRD-05 and PRD-19 (S10).

## Summary

With 10,000 sessions in the mesh a daemon that delivers nothing uses 2.9% of a CPU against a target of 1%, and with 1,000 it uses
0.5%. RSAP runs on laptops all day. This PRD removes periodic work that finds nothing new.

## Requirements

- P40-R1. **Inventory of timers.** `docs/PERFORMANCE.md` lists every periodic job of the daemon with its period and its measured cost at
  10 and at 10,000 sessions.
- P40-R2. **Under 1% CPU** at 10,000 sessions of which 5,000 are local, or at least 60% less than at the fork point on the same machine.
- P40-R3. **Quiet when small.** With 10 sessions and two linked machines, the daemon wakes at most 5 times a second on average.
- P40-R4. **Nothing gets slower to notice.** A session that starts or ends shows within the times PRD-10 promises, a dead machine within
  those of PRD-05, on Linux with inotify and with the polling fallback.
- P40-R5. **Memory.** The footprint of S10 does not grow.

## Design

Work happens on a change (inotify, a link event, a registry version) with a slow safety pass behind it. Digests and session counts are
kept up to date by the registry's writes instead of computed per tick. Timers of one kind share one wheel.

## Interfaces

None. `rsap status --json` gains `wakeups_per_second` as measured by the daemon.

## Acceptance criteria

- `loadtest run -scenarios idle` before and after, interleaved, for R2 and R3; the discovery and membership tests pass unchanged.

## Risks

- A missed event would hide a session until the safety pass. The pass stays at 60 s or less, and a test drops events on purpose.

## Open questions

- None.
