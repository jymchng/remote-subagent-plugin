# Wave 4: performance and load (PRD-19)

Results and evidence of the `perf` area of Wave 4 (branch `w4-perf`). Every number is from a
recorded run; the full table and the method are in `docs/PERFORMANCE.md`.

## Requirements

| ID | What was built | Where |
|---|---|---|
| P19-R1 | Microbenchmarks: frame encode/decode, shard index and dispatch, registry lookup p99, placement over 50 machines, spool append at 1,024 in flight, the disk's fsync, sender lookup at 10,000 sessions. `from` rewrite and parse already had benchmarks in `internal/wire`. | `internal/*/bench_*_test.go` |
| P19-R2 | Loopback link pair, 1 KiB messages, msgs/s and one-way p50/p99, with and without 10% BULK, at full rate and paced at 20k/s | `internal/link/bench_link_test.go` |
| P19-R3 | `tools/loadtest`: N daemons as processes, sessions as threads of session-host processes, a stub `claude`, the five scenarios plus idle, startup, latency and soak | `tools/loadtest` |
| P19-R4 | In-process network shaper: RTT, jitter, loss, bandwidth, partitions, through a new `link.Options.Dialer` | `tools/loadtest/shaper.go`, `internal/link/options.go` |
| P19-R6 | Benchmark gate on every pull request with a self-test that injects a 20% regression; nightly load test that files an issue on a miss | `.github/workflows/ci.yml` (`bench-gate`), `.github/workflows/nightly-load.yml` |
| P19-R7 | Every load-test daemon writes CPU, heap, mutex, block and goroutine profiles; the nightly keeps them as artifacts | `tools/loadtest/daemonproc.go` |
| P19-R8 | Standard-library goroutine-leak check after every test of `link`, `router`, `spool`; `GOMAXPROCS=1` race run of those packages in CI | `internal/leakcheck`, `ci.yml` (`gomaxprocs1`) |
| P19-R9 | `RaiseNoFile` (65,536 or the hard limit) and the `resource_exhausted` classifier | `internal/daemon/rlimit*.go` (the call at start is for the integration owner) |
| P19-R11 | `docs/PERFORMANCE.md` with the measured S3 to S12 table; `loadtest report` prints the table for each nightly | `docs/PERFORMANCE.md`, `tools/loadtest/report.go` |

## The three Wave 2 misses

Measured with `benchstat`, 6 interleaved runs of `dev` at the fork point and of this branch, on a
quiet 4-vCPU Codespace and on the shared development host.

- **Spool append rate (S9)**: 97.8k to 208k appends/s on the Codespace, 6.7k to 13.0k on the
  shared host; met on both. The in-memory pending index removed the two pebble reads per append
  and per ack that the W2 profile blamed.
- **CTRL ping under a saturated MSG class (P06-R5)**: p99 1.0 to 2.2 ms on the Codespace (target
  20 ms); met. The shared host still shows 67 to 95 ms (79 to 185 before): 10% of its pings wait
  over 50 ms, which is the host's scheduler, as W0's stall probe found, not the link.
- **Link throughput (200k frames/s)**: 1.40M to 2.34M one-way frames/s on the Codespace; met (and
  met before: the W2 figure of 81.6k was the shared host, now 164k there).

## Findings outside this area

Measured by the load test; each needs a change in a package this area does not own. Details and
profiles: `docs/PERFORMANCE.md`, "Findings".

1. Cross-machine delivery sends one message at a time per destination machine (`internal/mesh`),
   so S6 is missed: 1,588 msg/s on 5 machines.
2. A likely lost wake-up in `mesh.senderLoop` gives a p99 near 1 s at light load (S3 missed;
   p50 4.6 ms).
3. Discovery re-verifies every local session every 5 s: 12% idle CPU with 5,000 local sessions
   (S10 CPU missed; RSS met at 127 MiB).
4. Start to ready is 1.0 to 1.2 s with 10,000 entities (peer sockets and the first scan before
   the admin socket opens).
5. The observability sampling in `Registry.Get` (merged into `dev` from `w4-obs`) costs +23.65%
   on the Lookup benchmark; the gate caught it on its first run.

## Deviations

- The PRD's 24 h soak runs on demand, not nightly; GitHub-hosted runners stop a job after 6 h,
  so the soak there is capped at 5.5 h and the full 24 h needs a self-hosted runner (input
  `runner`).
- A labelled pull request soaks at 500 msg/s, not 10% of S6 (10,000 msg/s): 5 machines deliver
  about 1,600 msg/s today, so 10,000 would measure a growing backlog, not leaks.
- Spool deletes and the dedup "seen" record are no longer synced (see `docs/PERFORMANCE.md`).
  Appends and the dedup "delivered" record still are, so persist-before-ack and duplicate
  suppression after a crash hold.
- The 50-machine run shared one 4-vCPU Codespace (P19-R5 asks for a 32-core host): all 50 joined in
  22 s, but the links were not all up after 2 min at a load average of 64, so S5 is not shown.
