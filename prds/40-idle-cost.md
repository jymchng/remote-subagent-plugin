# PRD-40: Idle cost: a daemon nobody uses costs nothing

Status: in progress (2026-12-25). P40-R3 is missed; the timer inventory of P40-R1 is not in `docs/PERFORMANCE.md` yet; see "As built". Extends PRD-10, PRD-05 and PRD-19 (S10).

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

## As built

- **One timer wheel** (`internal/wheel`). Every job that runs for the daemon's whole life uses `wheel.NewTicker` or `wheel.Every` instead of a
  ticker of its own. Jobs that are due at about the same time share a wake-up. A job may run early, by a tenth of its period (a fifth from 5 s
  on), and never later than a ticker would have let it. A machine that receives a probe sends its own if that is nearly due.
- **Discovery** (`internal/discover`) makes a pass when something is due, not every second: at an inotify event, a change to one of our own
  entities, the 5 s look at the processes, the 30 s read of the directory, and the end of a grace. A process is looked for with `kill(pid, 0)`. A
  pass in which no verdict changed does not go through the registry. Full checks run in one goroutine, and others help after 20 ms.
- **Registry sums** (`registry.Tally`): digest and session counts per machine, kept per bucket. A write costs the hashing of one bucket out of 64.
- **Peer sockets** had a 250 ms poll. Now the loop wakes for registry events, for a retry while something has failed, and every 30 s.
- **The spool** no longer lets pebble add its disk-health tickers (3 wake-ups a second), whose warnings nothing read.
- **Policy loop** (PRD-26): still every 500 ms while a session with an idle stop or a turn budget runs. It reads the transcript and the session file
  only when they have changed, and the clock without opening `/proc/uptime` for each session.

### What an event can miss, and what catches it

| What goes wrong | What catches it, and when | Test |
|---|---|---|
| inotify loses or never sends an event (a new, changed or removed session file) | the directory is read every 30 s, as before | `TestLostEvents` |
| The inotify queue overflows | the directory is read at once | `TestOverflowReadsTheDirectory` |
| The sessions directory does not exist yet, or is replaced by another one | without a watch the daemon polls every second; each pass, at most 5 s apart with sessions and 30 s without, compares the inode | `TestDirectoryThatAppearsAndIsReplaced` |
| A filesystem without inotify, or macOS | a pass every second, as before | `TestPollingFindsASessionInASecond` |
| A process dies without touching its file | `kill(pid, 0)` for every session within 5 s, as before | `TestProcessThatDiesSilently` |
| A PID is used again, or a socket is dead while the process lives | the full check within 60 s, as before | `TestDeadSocketFoundByTheFullCheck` |
| Somebody removes the entity of a live session | the registry's version has changed: a pass within a second | `TestRemovedEntityComesBack`, `TestUnchanged` |
| A registry event for a peer socket is dropped, or making the socket fails | a full channel still wakes the loop, which compares everything; a failure is tried again every 250 ms after its 2 s backoff; a pass every 30 s | `TestWatcherOverflowResyncs`, `TestFailedSocketIsRetriedWithoutAnEvent` |
| A message is spooled and nobody wakes the sender | the look at the spool once a second, as before | `TestMessageWithoutAWakeUpLeaves` |
| A registry frame between machines is lost | digests every 5 s, with unchanged frames | `TestLostRegistryFrameRepairedByDigest` (existing) |
| A session file is rewritten with the same length within the filesystem's clock tick (policy loop) | a file counts as unchanged only once its last change is 3 s old | `TestFollowerReadsOnlyWhatChanged` |
| The machine is suspended | monotonic time stands still, so every job runs after what was left of its period, as with a ticker | - (Go's timers, unchanged) |
| The clock is set | the wheel and discovery use monotonic time; the policy loop shifts its deadlines | `TestClockJumps` (existing) |

SWIM's probes are not thinned out. A machine whose daemon was stopped with SIGSTOP was shown as dead after 6.66 s on average at the fork point and
6.42 s now (12 times each, interleaved; at most 7.30 and 6.77 s). A machine with the fork point's build and one with this one stayed linked for 75 s
without a suspicion.
