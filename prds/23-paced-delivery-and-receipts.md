# PRD-23: Paced delivery and delivery receipts

Status: built (2026-12-22), except P23-R4, which waits for the PRD-24 spike. See "As built". Builds on PRD-08 and PRD-09.

## Summary

Claude Code drops cross-session messages that reach a session faster than it takes them (P08-R7a: 42 of 200
kept when sent back to back, 60 of 60 when sent 1 s apart). Today RSAP reports such a message as `delivered`
and leaves pacing to the sender. This PRD moves pacing into the daemon that owns the session: each session gets
an inbox that writes to its messaging socket no faster than it can absorb, merges bursts into one message, and
tells the sender what happened to each message (`rsap msg <id>`, the P09-R8 receipt that was never built).

## Motivation

- A model cannot pace itself reliably: it does not know how fast its own `SendMessage` calls leave, and several
  senders writing to one session cannot coordinate. Broadcasts (`@all`, `@machine:<name>`) make bursts certain.
- "Delivered" now means "written to a socket", which hides loss. A fan-in pattern (ten workers report to one
  coordinator) loses most reports with no error anywhere.
- P09-R8 (`rsap msg <msg_id>`, drop notices from `@rsap`) is specified but not implemented.

## Requirements

- P23-R1. **Per-session inbox.** The owner daemon keeps one ordered inbox per local destination session. Every
  line for that session, local or from the mesh, passes through it. Order per (sender, destination) is kept
  (P08-R7).
- P23-R2. **Pacing.** The inbox writes to the session's messaging socket at most once per `delivery.interval`
  (default 1.2 s, reloadable, 0 turns pacing off). The first message to an idle inbox goes at once.
- P23-R3. **Coalescing.** When more than one message waits at the moment of a write, the inbox writes one line
  whose body joins them in order, each part headed by its sender and `msg_id`:
  `[rsap: 3 messages]` then `--- from uds:… (msg 0193…) ---` and the text. A merged line is at most
  `delivery.max_batch_bytes` (default 64 KiB); the rest waits for the next slot. The `from` of a merged line is
  the first sender's; the text names every sender so the receiver can answer each one.
- P23-R4. **Busy-aware slots (optional, after the PRD-24 spike).** When the session's state is known (transcript
  turn markers, PRD-24), the inbox may hold writes while a turn is running and flush them as one line when the
  turn ends. Off by default until measured.
- P23-R5. **States of a message.** Each message has a state the sender can read: `accepted` (spooled or in an
  inbox), `queued` (waiting for a machine or a wake), `written` (on the session's socket), `seen` (the session's
  transcript shows the message, PRD-24), `dropped` (expired, session gone, inbox overflow) with a reason.
- P23-R6. **Receipts.** `rsap msg <msg_id>` prints the state, times and machine path; `rsap msg --from <addr>`
  lists recent messages of a sender (`--json`). The owner reports state changes back to the origin over the
  link (one small control frame per change, batched), kept for `delivery.receipt_ttl` (default 24 h).
- P23-R7. **Drop notices.** When a message is dropped, its sender session receives a cross-session message
  from `uds:~/.rsap/peers/@rsap.sock` naming the destination, the `msg_id`, the reason and the first 200
  characters of the text (P09-R8). Drop notices are themselves paced and never generate further notices.
- P23-R8. **Bounds.** An inbox holds at most `delivery.inbox_max` messages (default 1,000) or 8 MiB; beyond that
  new messages are refused with `busy` and a drop notice. Inbox contents are not persisted locally: lines from
  the mesh stay un-acked in the origin's spool until written (P09-R1 still holds), and local lines carry the
  same guarantee as today.
- P23-R9. **Broadcast fairness.** A broadcast fans out to inboxes, so it never writes faster than R2 to any
  session.

## Design

- `internal/router` gains `inbox.go`: a goroutine-free inbox per session driven by one timer wheel per shard,
  so 10,000 idle sessions cost no goroutines (S10 budget).
- Cross-machine: the owner acks a spooled message to the origin only once the inbox has written it, so a daemon
  crash between ack and write cannot lose it. The existing receiver dedup (P09-R4) handles the replay.
- `seen` detection reuses the transcript reader of `internal/spawn/transcript.go`: a user record whose text
  contains the message's `msg_id` marker. The marker is a short trailer RSAP already owns in the line
  (`<!-- rsap:msg 0193… -->`), so detection needs no fuzzy matching.

## As built

Where the code differs from the requirements and design above:

- **No control frame for receipts (R6).** The owner acknowledges a message only once it has been written, so the
  acknowledgement itself tells the origin `written`. A new message is `accepted` only while it waits in an inbox of
  its own machine; for another machine it is `queued` until it is written.
- **`seen` is looked up when `rsap msg` asks** (link kind `seen`, answered by the owner from the transcript), not
  tracked. A message in Claude Code's own queue, not yet given to the model, is still `written`.
- **Separators are unpredictable (R3).** Each merged line has a random token in its separators, so the text of one
  message cannot fake the header of another sender's.
- **Timers, not a wheel.** An inbox has one timer while it is in use and is deleted after an idle interval.
- **A failure keeps the order.** When a write fails, the later messages of the same batch are refused too, because
  the origin will retry the failed one. A message sent again while its first copy still waits joins it.
- **Peer sockets do not wait.** A session's connection closes at once; `rsap send` waits for the write.
- **Notices (R7)** go to live sessions only (a stopped one is not woken), at most 20 a minute per session.
- **Receipts are in memory:** at most 20,000, lost when the daemon restarts, except for messages still in the spool.
- **Cost:** a paced session holds up its delivery lane (one of eight per machine) for up to one interval.

Measured with Claude Code 2.1.355 (`tests/w7_pacing_e2e.sh`): 200 messages from ten senders within 0.1 s, 200 seen
with pacing, 51 without.

## Interfaces

- Config: `[delivery] interval`, `max_batch_bytes`, `inbox_max`, `receipt_ttl` (all reloadable).
- CLI: `rsap msg <id>`, `rsap msg --from <addr> [-n N] [--json]`; `rsap tail` shows `written`, `seen`, `dropped`.
- Metrics: `rsap_inbox_depth`, `rsap_inbox_coalesced_total`, `rsap_msg_dropped_total{reason}`.

## Acceptance criteria

- The W2 burst probe (`spikes/burstprobe/`) through RSAP: 200 messages sent back to back to one real session,
  all 200 texts appear in its transcript (merged), against 42 without pacing.
- Ten senders each send 20 messages to one session at once: every message is `seen`, order per sender holds.
- A message to a session that is stopped and then deleted ends `dropped` and its sender gets the notice.
- Pacing off (`interval = 0`) reproduces today's behaviour byte for byte (golden test).
- Idle CPU at 10,000 sessions stays within the S10 budget (`docs/PERFORMANCE.md`).

## Risks

- Merged lines change what the receiving model sees; a model could answer only the first sender. Mitigation:
  the header says how many messages and from whom, and the reply note (P14, `hook.ReplyNote`) asks it to answer
  each.
- The `seen` marker relies on Claude Code keeping the message text in the transcript verbatim (true for 2.1.332
  to 2.1.352); `rsap doctor --wire` checks it.

## Open questions

- Should merging be per sender only (never mix senders in one line)? Proposed default: mix, because one line per
  sender per slot would still exceed the absorb rate under fan-in.
