# PRD-09: Delivery and spool

## Summary

At-least-once delivery between machines with exactly-once observation at the receiver,
per-pair ordering, and a durable on-disk spool (D10). A message is persisted before it is
acknowledged to the sender. It survives daemon restarts and partitions (D14).

## Motivation

`SendMessage` between agents is conversational and mid-task. A lost message strands a
session waiting for an answer. A duplicate makes a model repeat work.

## Requirements

- P09-R1. **Persist before ack.** The origin daemon appends the message to its spool and
  group-commits (fsync) before reporting `queued` or `delivered` to the sender. Group
  commit window ≤ 1 ms, so throughput is not one fsync per message.
- P09-R2. **Per-destination queues.** The spool is organised as one ordered log per
  destination entity, with sequence numbers assigned per (sender, destination) pair at
  the origin.
- P09-R3. **Send and ack.** The origin streams queued messages to the owner machine. The
  owner delivers into the session socket (PRD-08 P08-R5), then returns `Ack{msg_id}`. Only
  then is the entry deleted at the origin. Delivery order follows P09-R2.
- P09-R4. **Dedup at the receiver.** The owner keeps a persistent set of the last
  `dedup_window` (default 1 h or 100k ids per sender) delivered `msg_id`s. A repeated
  `msg_id` is acked without redelivery. A crash between socket write and ack therefore
  redelivers at most once, and the dedup catches it. A crash between write and *recording
  the id* can still duplicate. The receiver writes the id before the socket write and
  accepts that a crash in between loses delivery. Which side of the trade to pick is the
  open question below.
- P09-R5. **Retry.** Unacked messages retry with backoff (100 ms → 30 s) while the target
  machine is reachable, and are held (no retry traffic) while it is `unreachable`, flushed
  on `alive` events in sequence order.
- P09-R6. **Head-of-line.** One stuck destination (e.g. a session that refuses
  connections) must not block others. Queues are per destination and independent.
- P09-R7. **Limits and expiry.** Per-destination cap 10,000 messages or 256 MiB, default
  TTL 24 h. Over cap: reject new messages with `queue_full` to the sender. Expired
  messages are dropped and the sender is notified by a system message line
  (`delivery_failed`, `msg_id`, reason).
- P09-R8. **Delivery receipts.** The sender can see status via `rsap msg <msg_id>`. By
  default a `queued` result is the only feedback. If a message is dropped (expired,
  session gone) the sender's session is told through a cross-session message from
  `uds:~/.rsap/peers/@rsap.sock`.
- P09-R9. **Storage engine: `pebble`** (decided in W0, `prds/WAVE0.md` section 4). Embedded,
  no cgo, one `Sync` commit per append (its WAL pipeline does the group commit). Target per
  daemon: sustained ≥ 10k appends/s (5x the ~2k/s share of the 100k msg/s mesh target, D26)
  with 1,024 appends in flight. p99 append is bounded by the disk's fsync tail, so it is
  stated against the disk: p99 ≤ 4 x the disk's measured fsync p99 (`rsap doctor --disk`).
  `bbolt` is rejected (3.4k appends/s). A hand-rolled segment log is the fallback if pebble's
  build cost or size becomes a problem (12.5k appends/s in the spike).
- P09-R10. **Recovery.** On start the daemon replays the spool, rebuilds queues and
  resumes. Startup with 1M queued messages completes in < 10 s.
- P09-R11. **Local deliveries skip the spool** when destination is on the same machine and
  the delivery succeeds immediately, since the call is synchronous. If the local session is
  not accepting (waking, busy), it is spooled like any other.
- P09-R12. **Disk safety.** Below `min_free_disk` (default 512 MiB) the daemon stops
  accepting spooled messages (`queue_full`) and raises an alert metric.
- P09-R13. **Ordering across wake.** Messages queued for a stopped session are delivered
  in order inside a single resume prompt (PRD-08 P08-R8).

## Design

```
accept -> assign seq -> append(spool) -> group fsync -> result=queued
                                         |
                              sender goroutine per destination
                                         v
                 link MSG stream -> owner -> dedup check -> deliver -> Ack
```

- The owner's dedup record and the delivery are ordered: record id, deliver, ack. A
  crash after record but before delivery loses the message at the receiver. The origin
  retries it anyway because it never saw an ack, and the owner treats a retry of a
  *recorded but undelivered* id as deliverable, tracked by a two-phase state
  (`seen` ⇒ `delivered`). This makes the pipeline exactly-once observable on the socket
  except across a crash mid-write into the session socket, which is documented.
  Since PRD-39 the delivery path writes only the second record, `delivered`: `seen` and "not recorded" were
  answered alike.

## Interfaces

Spool Go interface: `Append(msg) (seq, error)`, `Pending(dest) iterator`, `Ack(id)`,
`Compact()`. CLI: `rsap spool ls|stats|purge --dest X`.

## Acceptance criteria

- Kill -9 the origin during a 10k-message burst: after restart, all messages are
  delivered once, in order (fault-injection test, PRD-20).
- Partition the owner for 5 minutes under load: no loss, queues drain in order on heal.
- Dedup test: replay the same `msg_id` 1,000 times ⇒ 1 delivery.
- Sustained 10k appends/s per daemon with 1,024 in flight meets P09-R9 (100k msg/s is the
  aggregate mesh target, not per daemon).

## Risks

- Disk I/O on slow machines. Group commit and per-machine caps limit blast radius.
- Duplicate delivery is possible only in the documented crash window.

## Open questions

- In the crash-in-the-window case, prefer a rare duplicate or a rare loss? Recommend
  duplicate (at-least-once, as decided), with the receiver's two-phase state keeping it
  rare.
