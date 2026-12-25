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
