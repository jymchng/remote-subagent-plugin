# PRD-06: Transport

## Summary

Machines are joined by long-lived mTLS TCP links (PRD-04), each carrying many
multiplexed streams. Control (gossip), registry sync, message delivery and spawn RPCs
use separate streams with separate priorities, so a slow or large message never delays
failure detection.

## Motivation

The earlier bridge opened one TLS connection per exchange and splices bytes. That costs a
handshake per message and has no flow control, priorities or backpressure.

## Requirements

- P06-R1. One link per machine pair, kept open. If both sides dial at once, the link
  initiated by the lexicographically smaller machine name wins and the other is closed.
- P06-R2. TLS 1.3, mutual auth, ALPN `rsap/2`. Session resumption on. TCP keepalive
  30 s/10 s/6, `TCP_NODELAY` on.
- P06-R3. **Multiplexing.** Streams over one link, each with its own receive window
  (default 256 KiB, auto-tuned up to 4 MiB). Stream types:
  `CTRL` (gossip, priority 0), `REG` (registry sync, 1), `MSG` (messages, 2),
  `RPC` (spawn/stop/inventory, 2), `BULK` (anything > 1 MiB, 3).
- P06-R4a. **W2 deviation:** frame bodies are JSON, not protobuf (the dependency list has no protobuf
  library); the envelope is binary. See `internal/meshproto` and `prds/WAVE2.md`.
- P06-R4. **Framing.** Length-prefixed binary frames: `u32 len | u8 type | u8 flags |
  payload`. Payload is Protocol Buffers (`proto3`), except relayed Claude message lines,
  which are carried as opaque bytes inside the envelope. Maximum frame 16 MiB, enforced.
- P06-R5. **Priority and fairness.** Strict priority for `CTRL`, weighted round-robin
  between the rest, so one chatty session cannot starve others. **W0 finding
  (`prds/WAVE0.md` section 3):** user-space priority cannot reorder bytes already in the
  kernel's socket buffers. With a bulk stream saturating one TCP connection, small-frame RTT
  p99 was 87 to 189 ms (yamux and in-tree), not under 20 ms. So: `BULK` (> 1 MiB) travels
  on a **second TCP connection** to the same peer, never on the shared link; the shared
  link sets small socket buffers (64 KiB); and the target is "CTRL p99 < 20 ms while the
  `MSG` class is saturated", re-measured in W2 on the real link.
- P06-R6. **Backpressure.** Windows propagate end-to-end. When a link's outbound queue for
  a class is full (default 8,192 frames), the router stops reading from the sending
  session's socket and returns `busy` to the sender if it exceeds `send_timeout`
  (default 2 s). No unbounded buffering.
- P06-R7. **Batching.** The writer coalesces frames into one TLS record per wakeup
  (up to 64 KiB, flush after ≤ 200 µs idle), so 100k msg/s is not 100k syscalls.
- P06-R8. **Reconnection.** Exponential backoff with jitter (100 ms → 30 s). Links to
  suspect peers are retried in parallel with the probe path.
- P06-R9. **Version negotiation.** The hello frame carries `proto_min`, `proto_max`,
  `build`, `machine`, `mesh_id`. A mismatch is reported in `rsap status`, not crashed on.
- P06-R10. **Zero-copy where possible.** Frame buffers come from a `sync.Pool`. Relayed
  payloads are not re-encoded by intermediate hops.
- P06-R11. **Relay.** If A cannot reach C directly but both reach B, B relays one hop
  (`RELAY` stream, hop count 1) for messages and RPCs. No multi-hop routing.

## Design

- In-tree stream multiplexer over a single `tls.Conn`, framing as above. Keeping it
  in-tree avoids a dependency whose flow-control semantics we do not control. The
  alternative is `yamux`, evaluated in a spike (open question).
- One reader goroutine demultiplexes into per-stream channels (bounded). One writer
  goroutine drains class queues in priority order.

## Interfaces

Go: `link.Conn.OpenStream(class) (Stream, error)`, `link.Handler` registered per stream
type. Wire schema in `proto/rsap/v2/*.proto`, checked with `buf breaking` in CI.

## Acceptance criteria

- Link throughput benchmark on loopback: ≥ 200k small messages/s per link, ≥ 1 GB/s bulk.
- With a saturated `BULK` stream, `CTRL` round-trip stays < 20 ms p99.
- Fuzz tests on the frame parser find no panics (10 min in CI nightly).
- A link killed mid-frame is repaired, and no frame is delivered twice at the transport
  level without the spool's dedup catching it (PRD-09).

## Risks

- Writing a multiplexer is bug-prone. Mitigated by fuzzing and a yamux fallback.
- TCP head-of-line blocking on lossy links. Accepted. Multiplexing over QUIC is a later
  option and not part of v2.

## Open questions

- Resolved in W0: build in-tree (no priorities or per-class connections in yamux). Judgement
  call, since the prototype did not beat yamux on tail latency alone. Revisit if the W2
  link misses its targets.
