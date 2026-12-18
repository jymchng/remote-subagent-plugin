# Performance

Where RSAP stands against the service-level objectives of PRD-19, how each number was measured,
and how to measure again. Every number here comes from a recorded run; nothing is estimated.
The nightly job (`.github/workflows/nightly-load.yml`) prints the same S3 to S12 table for each
run in its job summary (`loadtest report`) and keeps the profiles as artifacts; update the table
below from it.

## Where the numbers come from

| Name | Machine | Notes |
|---|---|---|
| **Codespace** | GitHub Codespace, 4 vCPU AMD EPYC 7763, 16 GiB, SSD | Quiet: load average under 2 before each run. Half the PRD's reference (8 vCPU). |
| **Shared host** | The development host, 8 vCPU Broadwell, 24 GiB, a disk 88% full | Shared with other projects: load average 7 to 68 during these runs, fsync p50 1.4 ms and p99 74 to 100 ms. Its numbers are upper bounds for latency, lower bounds for throughput. |
| **CI** | GitHub-hosted `ubuntu-latest`, 4 vCPU | The benchmark gate and the nightly load test. |

Every mesh number is from `tools/loadtest`: N real daemons (`internal/daemon`, one process
each) on one machine, joined with the real `rsap mesh init|token|join` code, their links
dialled through an in-process network shaper. Sessions are played by session-host processes
(see "Load test" below). P19-R5 allows this for the 50-machine run ("containers sharing one
host, a lower bound for latency"); it is not a substitute for real machines.

## S3 to S12

Measured 2026-12-18 on branch `w4-perf`.

| ID | Objective | Target | Codespace | Shared host | Verdict |
|---|---|---|---|---|---|
| S3 | Cross-machine message overhead over RTT (p99) | < 10 ms | p50 4.6 ms, **p99 786 ms** (5 machines, 50 msg/s); shaped RTT 20 ms ± 2 ms, 1% loss: p50 overhead 4.3 ms, **p99 219 ms** | p50 82 ms, p99 328 ms | **missed** (p50 met; the tail, see finding 2) |
| S4 | Sessions in the mesh | 10,000 | 10,000 (2 machines x 5,000), registered on both in 6.2 s | 10,000, registered in 140 s | met (registration); see S10 |
| S5 | Machines in the mesh | 50 | 50 daemons on the one 4-vCPU Codespace (load average 64): all joined in 22 s, but the full mesh of links (2,450 directed) was not complete after 2 min | not run | **not shown**: needs the 32-core host P19-R5 names, or real machines |
| S6 | Aggregate throughput | 100,000 msg/s | **1,588 msg/s** (5 machines, 2,000 offered, all delivered) | 307 msg/s | **missed** (finding 1) |
| S7 | Registry lookup p99 | < 1 µs, 0 allocs | 78 ns p99 (10,000 entities), 0 allocs | - | met |
| S8 | Membership convergence | <= 5 s | rejoin 2.5 s, heal after a 30 s partition 0.01 s | rejoin 5.0 and 8.8 s, heal 11.7 s | met (Codespace) |
| S9 | Spool appends, 1,024 in flight | >= 10k/s; p99 <= 4 x fsync p99 | 208k appends/s; at 10k/s p99 4.0 ms (median of 6) against fsync p99 1.0 ms | 13.0k appends/s; at 10k/s p99 149 ms against fsync p99 78 ms | met (Codespace on the edge of the p99 bound) |
| S10 | Idle footprint, 10k entities | < 150 MiB, < 1% CPU | 127 MiB, **12% CPU** (5,000 of them local sessions); 1,000 entities / 200 local: 41 MiB, 1.05% | 118 MiB at 10k | RSS met, **CPU missed** (finding 3) |
| S11 | Start to ready | < 1 s (1M-message spool < 10 s) | 0.07 s with 1,000 entities; **1.0 to 1.2 s** with 10,000; 1M-message spool opens in 0.98 s | 0.7 to 1.2 s with 1,000 entities | met at 1,000, **missed at 10,000** (finding 4) |
| S12 | Spawn overhead added by RSAP | < 100 ms | p50 18 ms, p99 75 ms at 20 spawns/s over 5 machines | saturated: 9.6 spawns/s achieved of 20 | met (Codespace) |

How each column was produced (the Codespace column; the shared-host runs used the same
commands):

```
loadtest run -machines 5 -sessions 200 -scenarios idle,startup,latency,fanin,chatter,spawn,churn,partition \
    -seconds 30 -rate 2000 -fanin-rate 1000 -spawn-rate 20 -latency-rate 50 -split 30
loadtest run -machines 5 -sessions 200 -scenarios latency,chatter -seconds 30 -rate 2000 \
    -latency-rate 50 -rtt 20ms -jitter 2ms -loss 0.01
loadtest run -machines 2 -sessions 5000 -scenarios idle,startup,latency -seconds 30 -latency-rate 20
go test -bench 'BenchmarkLookupP99' ./internal/registry
go test -bench 'BenchmarkSpoolAppend1024|BenchmarkFsync' -benchtime 20000x ./internal/spool
RSAP_SPOOL_BIG=1 go test -run TestBigReplay -v ./internal/spool
```

### Other scenarios (Codespace, 5 machines x 200 sessions)

| Scenario | Offered | Delivered | p50 | p99 | Notes |
|---|---|---|---|---|---|
| Fan-in to one session | 1,000 msg/s | 993 msg/s, 100% | 3.8 ms | 41 ms | four senders' machines into one |
| All-pairs chatter | 2,000 msg/s | 1,588 msg/s, 100% | 7.3 s | 18.9 s | over capacity: queues grow, nothing lost |
| Churn (5 leave and rejoin a minute) | 500 msg/s | 497 msg/s, 100% | 2.3 ms | 5.8 s | messages to a machine that is away wait in the spool |
| Partition 30 s, then heal | 1,000 msg/s | 955 msg/s, 100% of accepted | 3.3 ms | 24.6 ms | 1,596 sends refused at the senders' peer sockets during the split |
| Shaped (20 ms RTT, 1% loss) chatter | 2,000 msg/s | 585 msg/s, 100% | 37.7 s | 83.9 s | the serial path pays the RTT once per message |

## The three Wave 2 misses

`prds/WAVE2.md` recorded three missed targets. Before is `dev` at the fork point
(`a7f0378`), after is this branch; 6 interleaved runs each, compared with `benchstat`.

| Target | Before | After | Verdict |
|---|---|---|---|
| S9 spool appends, 1,024 in flight (Codespace) | 97.8k/s, p99 27.7 ms | **208k/s**, p99 8.2 ms | met (it was met on this disk before too; the W2 miss was the shared host) |
| S9 (shared host) | 6.7k/s, p99 349 ms | **13.0k/s**, p99 150 ms (fsync p99 78 ms) | met |
| P06-R5 CTRL ping under saturated MSG, p99 < 20 ms (Codespace) | 1.6 to 2.4 ms | 1.0 to 2.2 ms | met: the W2 miss (93 to 113 ms) is the shared host, which still shows 67 to 95 ms after (79 to 185 before) |
| Link throughput 200k frames/s (Codespace) | 1.40M one-way frames/s; 336k round trips/s; 652k 1 KiB msgs/s | **2.34M** frames/s (+67%); 338k round trips/s; 605k 1 KiB msgs/s (-7%, p=0.041) | met |
| Link (shared host) | 85k frames/s, 22.8k round trips/s | 164k frames/s, 44.3k round trips/s | below 200k on the shared host only |

What changed:

- **spool**: an in-memory index of pending messages (a seeded hash of the destination and
  message id) replaces the two pebble reads per append and per ack; the encoded size is
  computed instead of encoding twice. Append allocations 12 to 10, CPU per append+ack pair
  -28%.
- **spool**: a batch of deletes only (Ack, Expire) is committed without fsync, and the
  receiver's dedup "seen" record is not synced; appends and the dedup "delivered" record still
  are. A lost delete brings a message back after a power cut, it is delivered again and the
  receiver answers "duplicate"; a lost "seen" reads as "new", which the receiver treats the same
  way. This took two of the three fsyncs off each message's serial delivery path (cross-machine
  throughput on the shared host, two runs each: chatter +62% and +66%, fan-in +23% and +58%). Power-cut tests on pebble's strict in-memory
  filesystem pin all three rules.
- **link**: handler workers per class instead of a goroutine per received frame (newproc was
  14% of link CPU), the length prefix read into a field and kind strings interned: one
  allocation per received frame instead of three.
- **router**: a sender's first message found its session by sorting the whole registry; now
  a socket-path index is built once per registry snapshot. 53.8 ms to 3.6 µs per lookup at
  10,000 sessions on the shared host (335 ns on the Codespace).

## Microbenchmarks (P19-R1, Codespace, median of 5)

| Benchmark | ns/op | allocs/op | Note |
|---|---|---|---|
| link FrameEncode (1 KiB) | 34.8 | 0 | hot path, 0 allocs |
| link FrameDecode (1 KiB) | 263 | 1 | the payload: the receiver owns it, so it cannot be pooled |
| router ShardIndex | 6.97 | 0 | |
| router ShardDispatch | 813 | 5 | 1 is the job; 4 are the test dial seam's timeout context (production dials a unix socket per message, finding 5) |
| router SenderFirstMessage10k | 335 | 0 | |
| registry Lookup | 24.8 | 0 | |
| registry LookupP99 (10,000 entities) | p99 78 ns | 0 | S7 |
| wire Parse | 3,960 | 15 | not a perf-owned package |
| wire RewriteFrom | 2,755 | 16 | not a perf-owned package |
| rpc Place50 | 24,860 | 51 | placement over 50 machines |
| link LinkMsg1KiB max, no BULK / 10% BULK | 605k / 554k msgs/s | 1 | P19-R2 |
| link LinkMsg1KiB paced 20k/s, no BULK / 10% BULK | p50 75 µs, p99 135 µs / p50 76 µs, p99 159 µs | 1 | P19-R2 |

## Findings that need work outside the perf-owned packages

1. **Cross-machine delivery is one message at a time per destination machine**
   (`internal/mesh/deliver.go`, `machineWorker`/`deliverOne`). Each message waits for the round
   trip, the receiver's synced dedup "delivered" record and the sender's spool commit before the
   next leaves. Throughput is therefore about (machine pairs) / (per-message time): 5 machines
   (20 directed pairs) give 1,588 msg/s on the Codespace, 1/(12 ms) per pair, and a shaped
   20 ms RTT cuts it to 585 msg/s. The block profile puts the receiver's `Dedup.Done` fsync and
   the sender's `link.Call` on that path. S6 needs a window of messages in flight per
   destination machine (order kept per sender and destination pair, as P09-R2 asks, by the
   receiver applying them in sequence), so the receiver's dedup writes and the sender's acks
   group-commit. The CPU profile also shows `mesh.pendingFor` re-reading up to 256 messages of
   every destination from pebble on every loop (8% of daemon CPU under load).
2. **The latency tail is a lost wake-up, most likely.** p50 is 4.6 ms but p99 is 786 ms at
   50 msg/s, a tail capped just under 1 s. In `senderLoop` a destination machine's worker that
   finds nothing pending returns, and only then leaves the `workers` map; a message spooled in
   between notifies `senderLoop`, which sees the worker still listed and starts none, so the
   message waits for the 1 s poll. A worker that re-checks the spool after removing itself
   (the fix `internal/link`'s handler workers use) would close it.
3. **Idle CPU at many local sessions is discovery** (`internal/discover`): with 5,000 local
   sessions each is fully re-verified every 5 s, a `/proc/<pid>/stat` read and a connect to its
   messaging socket, 1,000 of each per second: 12% CPU on the Codespace. Meeting < 1% there
   needs change-driven discovery (inotify on the sessions directory, pidfd or netlink for exits)
   and a much longer probe interval.
4. **Start to ready with 10,000 entities is 1.0 to 1.2 s** on the Codespace: the first scan
   and creating 10,000 peer sockets happen before the admin socket opens. Creating peer sockets
   lazily (PRD-19's risk note, P03-R8) or after ready would meet S11.
5. **Local delivery dials the session's socket for every message** (`router.write`); a
   connection kept per session would remove a connect and an accept per message, if Claude Code
   keeps reading a connection after its first line (not verified).

## Load test

`tools/loadtest` (P19-R3, R4):

- `loadtest run` builds the mesh, then runs scenarios: `idle` (S10), `startup` (S11),
  `latency` (S3, light load), `fanin`, `chatter` (S6), `spawn` (S12), `churn` (S8), `partition`
  (S8), `soak` (24 h). Results go to `<out>/results.json`; `loadtest report results.json
  [bench.txt]` prints the S3 to S12 table.
- **Daemons** are `loadtest daemon`: the real daemon code with two additions, its mesh links
  dialled through the shaper (`link.Options.Dialer`) and CPU, heap, mutex, block and goroutine
  profiles written at exit (P19-R7).
- **Sessions** are threads of `claude loadtest-host` processes: Linux gives each thread its
  own id, `/proc/<tid>/stat` answers for it, and the binary is named `claude`, so discovery
  registers each one like a real session with its own session file and messaging socket. Reading
  `/proc/<tid>/stat` costs time linear in the process's thread count (2.2 ms at 5,000 threads,
  10 µs at 10), so each host process plays at most 100 sessions (`-per-host`), which keeps
  discovery's cost that of real sessions.
- **The stub `claude`** is the same binary under that name: `--version`, `--bg` (asks the
  machine's session host for a new session thread and prints `backgrounded · <id>`), `agents`,
  `stop`.
- **The shaper** (P19-R4) applies RTT, jitter, loss (a lost chunk arrives one RTO late, as TCP
  retransmission makes it) and bandwidth to both directions of every link on the dialling
  side, and partitions, from a JSON file the orchestrator rewrites.
- One-way latency is measured from the sender's write to the receiving session's read, on one
  clock.

## CI gates

- **Benchmark gate** (`ci.yml`, job `bench-gate`, P19-R6): every pull request runs the hot-path
  benchmarks (`FrameEncode`, `FrameDecode`, `ShardIndex`, `Lookup`, `Parse`, `RewriteFrom`,
  `Place50`) on its base and on itself, interleaved 8 times, and compares them with `benchstat`.
  More than +10% sec/op (at p < 0.05) or any allocs/op increase fails (`loadtest benchgate`).
  The job's second step injects a 20% slowdown into `FrameEncode` (`RSAP_BENCH_INJECT`) and
  fails if the gate lets it through: its first run reported `+19.59%` and failed as it must. Its
  first real comparison also caught the observability sampling added to `Registry.Get`:
  Lookup 13.4 to 16.6 ns (+23.65%) on the runner.
- **GOMAXPROCS=1** (`ci.yml`, job `gomaxprocs1`, P19-R8): the perf-owned packages run under the
  race detector with one P.
- **Goroutine leaks** (P19-R8): `internal/leakcheck` (standard library only) runs after every
  test of `link`, `router` and `spool` (`leakcheck.Main`); `leakcheck.Check(t)` does the same
  for one test. It found a drain goroutine a router test never stopped.
- **Nightly** (`nightly-load.yml`): 10 machines x 1,000 sessions, every scenario, shaped
  2 ms RTT; the table in the job summary, profiles as artifacts, an issue on a miss. **Soak**
  on demand: chatter for 24 h (5.5 h on GitHub-hosted runners, which stop a job at 6 h; the
  full 24 h needs a self-hosted runner), passing when RSS stays within 5% and goroutines do not
  grow.

## Resource ceilings (P19-R9)

`daemon.RaiseNoFile` lifts the soft `RLIMIT_NOFILE` to 65,536 or the hard limit (macOS: at most
`OPEN_MAX`, 10,240) and reports the result; `daemon.IsResourceExhausted` classifies EMFILE,
ENFILE, ENOBUFS and ENOMEM as `resource_exhausted`.
