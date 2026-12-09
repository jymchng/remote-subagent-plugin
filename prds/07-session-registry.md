# PRD-07: Session registry

## Summary

A replicated, eventually-consistent map of every entity in the mesh (PRD-03), readable
lock-free on every machine. Each machine is the **sole writer** for its own entities.
Aliases are the one globally unique resource and get a stronger rule.

## Motivation

The router, peer sockets, SessionStart context and `claude agents`-style listings all
need a fast, local answer to "where is this entity, and is it alive".

## Requirements

- P07-R1. **Ownership.** Entity records are written only by the owning machine. Others
  never edit them. This removes write conflicts for everything except aliases.
- P07-R2. **Replication.** Each machine keeps a full replica (10,000 entities × ~300 B
  ≈ 3 MB). Updates flow as versioned deltas on `REG` streams. Version is
  `(machine, incarnation, seq)`. Anti-entropy sync uses a Merkle-ish digest per machine
  to find differences (PRD-05 P05-R9).
- P07-R3. **Reads.** Lookup by ID, alias, machine, status or role is lock-free, using a
  copy-on-write snapshot published by one writer goroutine (`atomic.Pointer`). Lookup
  p99 < 1 µs for ID and alias.
- P07-R4. **Alias uniqueness.** Alias claims are arbitrated by a deterministic rule that
  needs no consensus: the claim with the lowest `(claim_time_hlc, machine)` wins. A loser
  that already returned success to a caller (partition case) is renamed `<alias>-<4hex>`
  and the owner's session is told by message. In normal operation (no partition) the
  spawner does a **synchronous alias reservation round** with a quorum of reachable
  members (majority of alive members, minimum 1) before returning success, so a
  collision is rejected with `alias_taken` (D18).
- P07-R5. **Hybrid logical clock** for ordering claim times across machines with skewed
  clocks.
- P07-R6. **Status.** `starting | idle | busy | stopped | unreachable | orphaned`. A
  machine going `dead`/`left` flips all its entities to `unreachable` locally (derived,
  not replicated per entity). Revoked machine ⇒ `orphaned`.
- P07-R7. **Tombstones** for removed entities, kept 24 h so deletes win over stale
  deltas, then garbage collected.
- P07-R8. **Persistence.** Own-entity records persist to disk (`registry.db`) so a
  restarted daemon re-announces with a bumped incarnation and reconciles with live
  `claude agents` (PRD-10, PRD-11).
- P07-R9. **Watch API.** Subscribers get a stream of changes, coalesced to at most one
  event per entity per 50 ms.
- P07-R10. **Size cap.** More than `max_entities` (default 20,000) is rejected at spawn
  time with a clear error.

## Design

- Data: `map[EntityID]*Entity`, indexes `byAlias`, `byMachine`. Immutable snapshots
  rebuilt incrementally (persistent maps or path copying) so publication cost is
  proportional to the change.
- Delta log per machine: ring buffer of the last 64k deltas. A peer further behind gets
  a full snapshot stream instead.

## Interfaces

Go: `registry.Snapshot()`, `registry.Watch(ctx, filter)`, `registry.ReserveAlias(ctx, alias)`.
CLI: `rsap ls [--machine M] [--role fg|bg] [--json]`, `rsap resolve <addr>`.

## Acceptance criteria

- Jepsen-style simulation (random partitions and restarts, 20 nodes): replicas converge
  after heal, and no alias maps to two live entities after convergence.
- Alias race test: 100 concurrent spawns of the same name across 5 machines ⇒ exactly one
  succeeds when connected.
- Lookup benchmark < 1 µs p99, zero allocations.

## Risks

- Quorum reservation adds spawn latency (one RTT). Acceptable (spawn is seconds).
- Partition-time alias duplicates are renamed, which may surprise a model. The rename
  message explains it.

## Open questions

- Whether a majority quorum should block alias creation when fewer than half the
  machines are reachable. Default: fall back to local claim plus rename on heal.
