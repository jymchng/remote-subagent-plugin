# PRD-39: Delivery between machines: less CPU per message, a shorter tail

Status: scheduled (Wave 6). Extends PRD-06, PRD-09 and PRD-19. Starts from the S6 redesign in `docs/PERFORMANCE.md`.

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

### What changed in the order of writes

Two orders changed. Everything else (group commit, unsynced deletes, one batch in flight per lane) is as in PRD-09.

1. **Origin.** The lane's worker sees a message as soon as it is in pebble's log buffer and memtable, before its fsync is done. The
   first message of a quiet lane is sent then. The sender's answer waits for the fsync as before.
2. **Owner.** The unsynced "seen" record of P09-R4 is gone from the delivery path. The synced "delivered" record, written after the session's
   socket took the line and before the origin is answered, is the only one. Its key is the origin, the destination and the message ID. Before, the
   destination was missing, so of a message ID sent to two sessions of one machine only the first was delivered.

### Crash points

"Before" is the build at the fork point.

| Crash or failure | What is on disk | What follows | Test |
|---|---|---|---|
| Origin, before the append is visible | nothing | Nothing was sent, the sender has no answer. As before. | `TestKillDurability` |
| Origin, message sent, append not synced | not the message, not its sequence number; every earlier accepted message | **New.** The session may have the message although its sender got no answer. Before, that was possible only for a crash between the fsync and the answer. Sent again under the same ID, the owner drops it as a duplicate; under a new ID the session gets it twice, as with any message whose answer was lost. Sent never again: the session has one message whose sender did not hear "queued". | `TestPowerCutBeforeTheFsyncForgetsOnlyTheUnanswered`, `TestOriginForgetsADeliveredMessage` |
| The same, and the messages after it | - | The log is written and synced in order, so what survives is a prefix. New messages go behind the survivors. The sequence number of a forgotten message can be used again: the owner does not order or filter by it, only by message ID, and order comes from the one batch in flight per lane. | the same two |
| Origin, delivered and deleted, append not synced | nothing, or the message without its deletion | Nothing, or it is sent again and dropped as a duplicate. The sender is still answered only after the fsync. | `TestAppendAnswersOnlyWhenDurable` |
| Append refused: queue full, disk low, invalid | nothing | The check comes before the write, so a refused message was never visible and "refused" is true. | `TestRefusedAppendIsNeverVisible` |
| The fsync of an append fails (I/O error, disk full) | unknown | The message may be out, so neither "queued" nor "refused" would be true. The daemon ends without an answer, as pebble ended it before for the same error. | `TestFailedFsyncEndsTheDaemonWithoutAnAnswer` |
| The same message ID appended again while the first is being synced | - | The second answer waits for the first one's fsync. | `TestAppendAnswersOnlyWhenDurable` |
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
