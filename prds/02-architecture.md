# PRD-02: Architecture

## Summary

Every machine runs one `rsapd` process (the `rsap` binary in daemon mode). It owns the
mesh links, the registry replica, the message router, the spool, the session spawner and
the local HTTP hook endpoint. All state-changing work happens in goroutines connected by
channels. Nothing is shared by a global lock.

## Motivation

Point-to-point bridges cannot form a mesh. A single daemon per machine gives one place
to enforce ordering, dedup and backpressure.

## Requirements

- P02-R1. One daemon per machine (per `RSAP_HOME`). A second start fails with a clear
  message and exit code 3.
- P02-R2. Go ≥ 1.23. Standard library first. Allowed dependencies, each justified in
  `go.mod` comments: `cockroachdb/pebble` for the spool (PRD-09, chosen in W0), the
  multiplexer is in-tree (PRD-06, chosen in W0, no yamux), `prometheus/client_golang`
  (PRD-18). No cgo. `CGO_ENABLED=0` builds must pass.
- P02-R3. Every long-lived component is a goroutine tree under one `context.Context`.
  Shutdown cancels the context and drains within 10 s (configurable).
- P02-R4. No unbounded queue. Each channel or buffer has a documented bound and a
  documented overflow policy (block, drop-oldest, or reject with an error to the sender).
- P02-R5. Hot paths (router, framing, registry lookup) allocate nothing per message in
  steady state, proven by `testing.AllocsPerRun` in benchmarks.
- P02-R6. Public interfaces between packages are small Go interfaces, so each package is
  testable with fakes and with `-race`.
- P02-R7. The daemon exposes only: the mesh listener (mTLS), a loopback HTTP hook
  listener, per-session UDS peer sockets and one admin UDS (`~/.rsap/rsapd.sock`, 0600).

## Design

### Package layout

```
cmd/rsap/            main: subcommands (PRD-16)
internal/daemon/     wiring, lifecycle, config
internal/mesh/       membership, SWIM, peer table        (PRD-05)
internal/pki/        CA, join tokens, cert issue/revoke  (PRD-04)
internal/link/       mTLS conns, mux streams, framing    (PRD-06)
internal/registry/   replicated session registry         (PRD-07)
internal/router/     SendMessage routing                 (PRD-08)
internal/spool/      durable queue, dedup                (PRD-09)
internal/discover/   ~/.claude/sessions scanner          (PRD-10)
internal/spawn/      claude --bg lifecycle               (PRD-11..13)
internal/hook/       HTTP hook handlers                  (PRD-14)
internal/inventory/  CPU/RAM/disk/load                   (PRD-15)
internal/obs/        logs, metrics, tracing              (PRD-18)
```

### Goroutine model

- **Per peer link:** one reader, one writer, and a bounded outbound queue. Streams are
  multiplexed so a slow message cannot block gossip.
- **Per local session socket:** one accept loop, and one short-lived goroutine per
  inbound connection (Claude writes a line and closes).
- **Router:** sharded by destination session ID (`hash % GOMAXPROCS*4` shards), each shard
  a single goroutine owning its ordering state. This gives per-pair ordering without
  locks.
- **Registry:** copy-on-write immutable snapshot read through `atomic.Pointer`, so lookups
  are lock-free. A single writer goroutine applies updates.
- **Spawner:** worker pool, `claude --bg` calls bounded by `max_concurrent_spawns`.

### Data flow (message)

```
session S1 --SendMessage--> peer socket (uds:…/S2.sock) on S1's machine
  -> router shard(S2) -> registry lookup -> owner machine M2
  -> spool.append (fsync batch) -> link to M2 (mux stream)
  -> M2 router -> rewrite from -> deliver_line into S2's messaging socket
  -> ack back -> spool.delete on M1
```

## Interfaces

Internal only. External surfaces are in PRD-06 (peer protocol), PRD-14 (hooks) and
PRD-16 (CLI).

## Acceptance criteria

- `go vet`, `staticcheck` and `go test -race ./...` pass.
- `CGO_ENABLED=0 go build` yields a static binary for the four targets.
- Killing the daemon with SIGKILL and restarting loses no acknowledged message (PRD-09).
- A goroutine leak test (`goleak`) passes after daemon shutdown.

## Risks

- A sharded router must not reorder across a shard-count change. The shard count is fixed
  at start and not changed live.
- Dependency creep. Each dependency needs a written reason.

## Open questions

- None. Spool engine (pebble) decided in W0, see PRD-09 P09-R9.
