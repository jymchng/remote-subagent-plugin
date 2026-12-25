# PRD-39: Delivery between machines: less CPU per message, a shorter tail

Status: built (2026-12-25) except P39-R3, which is missed; see "As built". Extends PRD-06, PRD-09 and PRD-19. Starts from the S6 redesign in `docs/PERFORMANCE.md`.

## Summary

Two objectives of PRD-19 are missed in the path a message takes between machines: S6 (about 10,000 of 100,000 msg/s; 231 µs of
daemon CPU per message, both ends) and S3 on a 4-vCPU machine (p99 41 ms against 10 ms). S9's p99 is a hair over. This PRD takes
work out of that path. It keeps every guarantee of PRD-09.

## Requirements

- P39-R1. **Profile first.** The change starts with CPU, block and mutex profiles of `loadtest run -scenarios latency,chatter`, and
  each step is kept only when an interleaved comparison shows that it helps.
- P39-R2. **CPU per message** falls by at least 30% from the value measured on the same machine at the fork point.
- P39-R3. **Tail.** S3's p99 at 50 msg/s falls by at least half from the value measured on the same machine at the fork point.
- P39-R4. **Guarantees stay.** Ordered per sender and destination, at least once, nothing acknowledged is lost in a crash or a power
  cut, a duplicate is dropped. The simulation, the fault tests and the strict-filesystem power-cut tests pass unchanged.
- P39-R5. **Old and new together.** A machine with the change and one without it exchange messages in both directions. A new frame
  is sent only to a peer that said it understands it.
- P39-R6. **Gate.** The benchmarks that show the gain join the benchmark gate of CI.

## Design

Candidates, to be confirmed by R1: the JSON envelope around each line of `deliver_batch` (a length-prefixed body avoids encoding
and escaping it); the two dedup records per message (P09-R4), written as one record per batch; records read back from pebble that
the spool's memory index could hold; allocations per message in the router and `wire`; the wait of a small message behind the
fsync of a batch.

## Interfaces

None for users. `docs/PERFORMANCE.md` gets the new table, with misses stated as misses.

## Acceptance criteria

- R2 and R3 by six interleaved runs each, compared with `benchstat`; the raw numbers are in `docs/PERFORMANCE.md`.
- A test exchanges messages between the new code and a peer that does not announce the new frame.

## Risks

- The machine that measures is shared and noisy. Only interleaved comparisons count, never one run against an old table.
- The full 100,000 msg/s is not promised here: one 4-vCPU machine cannot show it (`docs/PERFORMANCE.md`).

## Open questions

- None.

## As built

### The order of writes

- **Origin: as before.** A message is in the log and synced, then its sender is answered, then a delivery worker can see it. What changed is who
  waits: the commit loop goes on to the next batch while an earlier one is being synced, and `Spool.Pending` returns nothing that is not on
  disk yet. Delivering before the fsync was built and measured, and dropped: see `docs/PERFORMANCE.md`.
- **Owner: one record instead of two.** The unsynced "seen" record of P09-R4 is gone from the delivery path. The synced "delivered" record,
  written after the session's socket took the line and before the origin is answered, is the only one. Its key is the origin, the destination and
  the message ID. Before, the destination was missing, so of a message ID sent to two sessions of one machine only the first was delivered.

### Crash points

| Crash or failure | On disk | What follows | Test |
|---|---|---|---|
| Origin, while an append is being synced | every earlier accepted message, perhaps this one | The sender has no answer and nothing was sent. If the message did not survive, it is forgotten; the survivors are a prefix, and new messages go behind them. As before. | `TestPowerCutDuringTheFsyncForgetsOnlyTheUnanswered`, `TestAcceptedOnlyWhenDurable` |
| The same message ID appended again meanwhile | - | The second answer waits for the first one's fsync. | `TestAcceptedOnlyWhenDurable` |
| Append refused: queue full, disk low, invalid | nothing | The check comes before the write, so "refused" is true. | `TestRefusedAppendIsNeverVisible` |
| The fsync of an append fails | unknown | The daemon ends without an answer, as pebble ended it before for the same error; nothing was sent. | `TestFailedFsyncAnswersNobody` |
| Owner, before the session's socket took the line | before: "seen"; now nothing | Both mean "deliver": the message is delivered when the origin sends it again. | `TestNothingIsRecordedBeforeTheDelivery` |
| Owner, after the socket took the line, "delivered" not on disk | before: "seen" or nothing; now nothing | Delivered a second time, before and now: the window of at-least-once is the same. | `TestPowerCutBeforeTheRecordRedelivers`, `TestPowerCutDedupOnlyDoneIsDurable` |
| Owner, "delivered" on disk, answer lost | "delivered" | The repetition is dropped. As before. | `TestRetryAfterLostAckIsDeduplicated` |
| Owner answers "duplicate" while the "delivered" record behind it is being synced | - | The origin forgets a message after that answer, so the answer waits for the fsync. | `TestDuplicateAnswerWaitsForItsRecord` |

No path writes "delivered" before the session's socket took the line, so no message is dropped as delivered that the session never got.

### Old data

- The spool no longer writes an index record per message; the index is in memory. The records of an older build are removed when the spool is
  opened (`TestSpoolOfAnOlderBuild`).
- "Delivered" records of an older build, without the destination, still stop a repetition (`TestDedupRecordOfAnOlderBuild`). After a downgrade the
  older build does not know the new ones: a message whose answer was lost just before may be delivered twice.

### Requirements

| ID | Result |
|---|---|
| P39-R1 | CPU, block and mutex profiles came first; builds that leave one step out show what each kept step is worth (`docs/PERFORMANCE.md`). |
| P39-R2 | Met: 303.3 to 133.0 µs per message (-56%). |
| P39-R3 | **Missed**: S3's p99 is 3.71 ms at the fork point and 3.58 ms now, no measurable difference. Delivering before the origin's fsync gave -47% and was dropped, because a session could then get a message that was never accepted, and traces would show it sent before it was spooled. |
| P39-R4 | The simulation, the fault tests and the earlier power-cut tests pass unchanged; new ones are in the table above. |
| P39-R5 | `deliver_bin` (`meshproto/deliverbin.go`) goes only to a peer whose hello lists it under `features`: `TestBinaryBatchOnlyToAPeerThatKnowsIt`, both directions. |
| P39-R6 | `DeliverBin`, `WriteSocket`, `Pending` and `Delivered` are in `tools/benchgate.sh`. |
