# PRD-08: Message router

## Summary

The router turns a `SendMessage` written to a peer socket into a delivery into the
destination session's own messaging socket, on whatever machine hosts it. It resolves
the destination, rewrites `from`, hands the message to the delivery layer (PRD-09), and
returns a clear result to the sender. It supports all four pairings in D7.

## Motivation

Today only A↔B foreground-to-background works, with a hand-built peer socket per
session. The mesh needs any-to-any with correct reply addresses at every hop.

## Requirements

- P08-R1. **Ingress.** Each peer socket (PRD-03) accepts NDJSON lines in Claude's
  cross-session format. Multiple lines per connection are allowed. The connection may
  stay open. Max line 1 MiB (configurable up to 16 MiB).
- P08-R2. **Sender identification.** The sender is the `from` in the line. The router maps
  it to an entity by socket path (a session's own messaging socket is known from
  discovery, PRD-10). Unknown `from` is accepted and gets an auto-registered `ext:`
  entity (so non-RSAP senders can reply) with TTL 1 h.
- P08-R3. **Destination** is the peer socket the line was written to. Resolved through the
  registry to an entity and an owner machine.
- P08-R4. **`from` rewriting.** The delivered line's `from` (and `from-name`) are rewritten
  to the peer socket, on the destination machine, that stands for the sender (PRD-03
  P03-R5). A `from-name` is the sender's alias, or `[LABEL] machine/id`. Rewriting is
  done once at the destination router, so intermediate relays pass bytes unmodified.
- P08-R5. **Egress.** Delivery into a local session = open its messaging socket, write the
  line, close, within `deliver_timeout` (5 s). Connection refused ⇒ session is not
  running ⇒ see P08-R8.
- P08-R6. **Result to sender.** The router writes a one-line JSON status back on the
  sender's connection where the protocol allows, and always records it:
  `delivered | queued | unreachable_queued | unknown_destination | busy | too_large`.
  `queued` means durably accepted, not yet delivered.
- P08-R7. **Ordering.** Per (sender, destination) pair, messages are delivered in the order
  accepted. Across pairs, no ordering is guaranteed. Implementation: router shards by
  destination ID (PRD-02) and the spool preserves per-pair sequence numbers (PRD-09).
- P08-R6a. **W1 notes.** `queued` is defined but never produced (the spool is W2). An entity on
  another machine returns `unreachable`, and `@rsap` returns `unknown_destination` (W3). The
  router cannot prove who wrote a line: it has no peer credentials, trusts the top-level
  `from`, and always overwrites the `from=`/`from-name=` attributes from the registry, so a body
  cannot smuggle a different return address. A `from` that matches no entity becomes an `ext`
  entity named after a hash of the claimed path. Lines that arrive while a wake is in flight
  are delivered over the socket afterwards, in order, instead of joining that wake. Peer
  sockets resolve alias symlinks in the kernel, so the router receives the entity ID, never
  `@alias`. Delivered lines carry `from="uds:<peer socket path>"`, with the `uds:` prefix.
- P08-R7a. **W2 finding: Claude Code drops cross-session messages that arrive faster than it takes
  them.** A plain local session with no mesh kept 42 of 200 numbered messages sent back to back, 37 of 60
  sent 0.2 s apart and 60 of 60 sent 1 s apart (`spikes/burstprobe/`), and the socket write succeeds either
  way. "Delivered" therefore means "written to the session's socket", not "the model saw it". The
  per-sender default of 200 msg/s is far above what a session absorbs; a sender that needs every message to
  reach the model must pace itself (about 1/s) or batch.
- P08-R8. **Stopped/idle recipient.** A `claude --bg` session that is stopped (not
  running) cannot take a socket write. The router asks the spawner to wake it
  (PRD-11: `stop`, wait for pid exit, `claude --bg --resume <uuid> "<msg>"`) and then
  delivers. Wake-ups for one destination are coalesced: messages that arrive while
  waking are batched into one resume prompt in order.
- P08-R9. **Loop and storm protection.** Each line gets a hop-count and a
  `rsap_trace_id`. A message that has crossed more than 8 router hops is dropped with
  `loop_detected`. Per-sender token bucket (default 200 msg/s, burst 400) returns `busy`
  rather than letting one session flood the mesh. This limits rates only, not who can talk
  (D15).
- P08-R10. **Broadcast.** `uds:~/.rsap/peers/@all.sock` and `@machine:<name>.sock` deliver
  to every live session, or every session on a machine, fanned out by the router. Each
  recipient gets its own spooled copy, and the sender gets one aggregate result.
  Broadcast to `@all` requires 1 token per recipient from the sender's bucket.
- P08-R11. **Content integrity.** The body is never altered, apart from the `from` and
  `from-name` attributes. Bytes beyond that are relayed verbatim.
- P08-R12. **Idempotency key.** Every accepted message gets `msg_id` (UUIDv7). If the line
  already has a `msg_id`, it is kept. Dedup uses it (PRD-09).
- P08-R13. **Local fast path.** Sender and destination on the same machine: skip the
  link and the double socket hop, deliver directly. p99 < 2 ms (D21).
- P08-R14. **Self message** is allowed, delivered normally.

## Design

- `Router.Accept(line, ingressPeer) Result`. A shard goroutine per destination ID range
  owns: pending queue, sequence counters and the wake coalescer.
- Parsing is minimal. Only `from`, `msg_id` and the `<cross-session-message …>` attributes
  are touched, using a hand-written scanner (no full JSON decode on the hot path),
  `fastjson`-style, zero-alloc.
- Router metrics: `rsap_router_messages_total{result}`, `rsap_router_latency_seconds`.

## Interfaces

Peer socket (PRD-03). Inter-machine `MSG` stream: `Deliver{msg_id, seq, from_id,
to_id, hops, line}` and `Ack{msg_id}`. CLI: `rsap send <addr> <text>`, `rsap tail`.

## Acceptance criteria

- All four pairings in D7 pass an e2e test (PRD-20), including fg↔fg across machines
  where neither session was spawned by RSAP.
- A reply to a delivered `from` returns to the original sender, including when the reply
  goes through a different machine than the request.
- 1,000 messages sent 1→2 arrive in order, with no duplicates, with link flaps injected.
- Waking a stopped session while 20 messages arrive yields one resume with all 20 in
  order.
- Same-machine p99 < 2 ms; cross-machine overhead < 10 ms + RTT at 10k msg/s.

## Risks

- Claude Code's messaging socket format is undocumented (PRD-01 Risks). Mitigation: pin
  a tested version range, golden tests on the line format, and a canary
  `rsap doctor --wire` check.
- Waking sessions via stop/resume (D6 facts in `AGENTS.md`) is slow (seconds). The
  `queued` status tells the sender.

## Open questions

- None. `@all` and `@machine:<name>` are in v2 by D25.
