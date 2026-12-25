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

Re-measured 2026-12-18 on `dev` at `04597ec` (after #20 to #23), Codespace column; the CI column
is the nightly load job of #21 (run 50306884689) on a GitHub-hosted runner. The owner accepts a
result within a margin of its target (2026-12-18), which the owner set at 2x: an upper bound may
be exceeded up to 2x (S3 p99 under 20 ms, idle CPU under 2%), a lower bound must reach half (S5 at
least 25 machines, S6 at least 50,000 msg/s). Both verdicts are given. Release 2.2.0 ships with
the misses below as known gaps (owner decision, 2026-12-18). S6 has improved since, to about 10,000 msg/s: see
"S6 redesign" below.

| ID | Objective | Target | Codespace, `04597ec` | CI runner | Before (`w4-perf`) | Strict | Within 2x |
|---|---|---|---|---|---|---|---|
| S3 | Cross-machine overhead over RTT (p99) | < 10 ms | p50 6.1 ms, **p99 41 ms** (5 machines, 50 msg/s); 1% loss: p99 219 ms (a lost segment costs Linux's 200 ms minimum RTO) | p50 1.6 ms, p99 7.2 ms | p99 786 ms | missed (met on CI) | **missed on the Codespace** (41 against 20 ms), met on CI |
| S4 | Sessions in the mesh | 10,000 | 10,000 (2 x 5,000), registered on both | - | same | met | met |
| S5 | Machines in the mesh | 50 | 17 daemons on one 4-vCPU Codespace: full mesh of links in 1.5 s; 25: in 3.8 s; every session on every machine, all messages delivered | - | not shown | not shown (50) | **met** (25 shown, the least the margin allows) |
| S6 | Aggregate throughput | 100,000 msg/s | 6,082 msg/s delivered at 20,000 offered (5 machines; a backlog builds); 1,985 of 2,000 offered | 1,986 of 2,000 offered | 1,588 msg/s | **missed** | **missed** (needs 50,000) |
| S7 | Registry lookup p99 | < 1 µs, 0 allocs | 79 ns, 0 allocs | 31 ns, 0 allocs | 78 ns | met | met |
| S8 | Membership convergence | <= 5 s | 2.3 s (worst rejoin or heal) | 31.2 s (10 machines x 1,000 sessions, an overloaded runner, before #21's scale change) | 2.5 s | met | met |
| S9 | Spool appends, 1,024 in flight | >= 10k/s; p99 <= 4 x fsync p99 | 205k appends/s; at 10k/s p99 5.2 ms against fsync p99 1.1 ms (4.7x) | 159k/s; p99 16.9 ms against 0.4 ms | 208k/s, 4.0x | missed by a hair (4.7x) | met |
| S10 | Idle footprint, 10k entities | < 150 MiB, < 1% CPU | 118 MiB, **2.9% CPU** (5,000 of them local sessions); 1,000 entities: 51 MiB, 0.5% | 56 MiB, 0.5% (1,000) | 127 MiB, 12% | CPU missed | **CPU missed** (2.9% against 2%) |
| S11 | Start to ready | < 1 s | 0.32 s worst of 3 with 10,000 entities; 0.13 s with 1,000 | 0.07 s (1,000) | 1.0 to 1.2 s at 10,000 | met | met |
| S12 | Spawn overhead added by RSAP | < 100 ms | p50 22 ms, p99 81 ms at 20 spawns/s | p50 13 ms, p99 208 ms (shared runner) | p99 75 ms | met | met |

Soak (P19-R10): the 5.5 h soak on GitHub (run 50261614266, `w4-perf`, 500 msg/s over 5 machines)
delivered all 9.9 million messages with flat goroutines, but RSS grew from 2.4 to 9.6 GiB: every
machine worker of the mesh sender left its context registered with the mesh's (fixed in #23). The
soak on a Codespace on `04597ec` (same load) was stopped by the owner at 3.0 h to free the Codespace for the Wave 5
evidence run: 5,400,001 messages sent and all received, goroutines flat (13,514 to 13,522 over five daemons), summed
RSS 1,002 MiB at 1.1 h and 1,031 MiB at 3.0 h (+3%), heap in use between 600 and 680 MiB. No growth after warm-up. The
PRD asks for 24 h; the owner accepted the 3 h result (2026-12-18), so no 24 h run was made.

How the Codespace column was produced (each run waits for a load average under 2):

```
loadtest run -machines 5 -sessions 200 -scenarios idle,startup,latency,fanin,chatter,spawn,churn,partition \
    -seconds 30 -rate 2000 -fanin-rate 1000 -spawn-rate 20 -latency-rate 50 -split 30
loadtest run -machines 5 -sessions 200 -scenarios latency,chatter -seconds 30 -rate 2000 \
    -latency-rate 50 -rtt 20ms -jitter 2ms -loss 0.01
loadtest run -machines 2 -sessions 5000 -scenarios idle,startup,latency -seconds 30 -latency-rate 20
loadtest run -machines 5 -sessions 200 -scenarios chatter -seconds 30 -rate 20000      # S6 ceiling
loadtest run -machines 17 -sessions 20 -scenarios latency -seconds 30 -latency-rate 20  # S5; also 25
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

Status on `04597ec`: 1 is done in part (batches of up to 64 with one fsync, #20; about 900 msg/s
between two machines against 135, but S6 still misses), 2 is fixed (#20: S3's p99 786 to 41 ms),
3 is done (inotify-driven discovery and a 60 s re-verify, #21, plus cached registry digests, #22:
12% to 2.9% CPU), 4 is done (reconcile and the first scan beside the start, at most 200 ms of
waiting, #21 and #22: 1.12 to 0.32 s), 5 is open. What S6 still needs: the five daemons spend
about 390 µs of CPU per message in all, a fifth of it in pebble point reads (the ack's lookup of
the message and the receiver's dedup check) and a tenth in dialling the session's socket per
message; reaching 33,333 msg/s on 4 vCPU needs about 5.5 times less.

**S6 redesign (2026-12-19, after 2.4.0).** Measured on one 4-vCPU Codespace (`standardLinux32gb`) with the S6
command above, two runs each, `dev` at `d0cb7fb` (2.4.0) against the branch, on the same machine:

| | delivered msg/s | p50 / p99 latency | drain after the load | daemon CPU per message (5 daemons) |
|---|---|---|---|---|
| `dev` (2.4.0) | 8,097, 8,058 | 31.5 s / 62.9 s | 44 s | 305 µs |
| redesign | 10,030, 10,086 | 21.0 s / 46.1 s | 30 s | 231 µs |

Every run delivered all 600,000 messages. What changed, in the order measured (a local three-machine run first,
then the Codespace): a delivered batch leaves the spool in one commit (`Spool.AckMany`) instead of 64 trips through
the commit loop, each liable to wait for an append's fsync; each destination machine gets eight delivery lanes,
a session always in the same lane, so one slow session or fsync stalls only its lane and order per sender and
destination holds; the owner delivers a batch's sessions in parallel; acks delete by the position `Pending` read
(14% of daemon CPU went to reading records back); each lane lists only its own destinations. The probes behind
this: a batch of 64 took 60 to 125 ms on loopback because single deliveries and dedup checks had 70 to 170 ms tails
while their mean was about 1 ms.

S6 is still missed on one box: there, five daemons, their stub sessions and the load generator share four
vCPUs, and the daemons get about half a core each. S6 is aggregate across the mesh (D26), so the number that
carries to a real mesh is the CPU per message, 231 µs for both ends. What is left of it is mostly the
socket dial per message to the session (about 20%: Claude Code accepts a line per connection, and a session
takes about one message a second, so a pool of open connections would rarely be reused), link I/O and JSON, and
the two-phase dedup record (P09-R4).

**Delivery cost (PRD-39, 2026-12-25).** One Codespace (`standardLinux32gb`, 4 vCPU), the fork point `b9c48f3` against the branch, six
interleaved runs each, each started when the machine was idle, compared with `benchstat`:

| | fork point | PRD-39 | change |
|---|---|---|---|
| S6 command: daemon CPU per message, both ends (P39-R2, target -30%) | 303.3 µs | **133.0 µs** | **-56%** (p=0.002), met |
| S6 command: delivered msg/s at 20,000 offered | 8,226 | 15,852 | +93% (p=0.002) |
| S6 command: p99 with the backlog | 60.8 s | 19.9 s | -67% (p=0.002) |
| S3 at 50 msg/s: p99 (P39-R3, target -50%) | 3.71 ms | 3.58 ms | no difference (p=0.73), **missed** |
| S3 at 50 msg/s: p50 | 1.15 ms | 1.15 ms | no difference |

Raw values, in the order of the runs:

- CPU per message, µs: 307.0 303.2 303.4 300.0 303.7 302.2 against 134.5 135.8 132.1 132.7 132.8 133.3
- msg/s: 8,178 8,233 8,242 8,298 8,220 8,182 against 15,962 15,661 15,920 15,784 16,055 15,708
- S3 p99, ms: 4.61 4.10 3.58 3.07 3.58 3.84 against 3.84 3.84 3.58 3.58 3.58 3.58

```
loadtest run -machines 5 -sessions 200 -scenarios latency -seconds 30 -latency-rate 50
loadtest run -machines 5 -sessions 200 -scenarios chatter -seconds 30 -rate 20000
```

Every message of every run arrived. S6 (100,000 msg/s) is still missed on one box, and S3's own target (p99 under 10 ms) was already met on this
Codespace at the fork point; the 41 ms of the table above came from an older build and another Codespace.

What each step is worth, from builds that leave one out (four interleaved runs each, 8 s of load, 139.1 µs with all of them; p=0.029 for each):

| Step | CPU per message without it |
|---|---|
| The line to a session's socket is written with four system calls instead of through `net.Dial` (Linux) | 163.2 µs |
| One dedup record per message instead of two, and a filter in memory that answers "never seen" | 150.0 µs |
| Pending messages are kept in memory (up to 32 MiB) instead of read back from pebble | 148.8 µs |
| Batches in a binary form instead of JSON with base64 | 147.7 µs |

The rest of the gain was not measured step by step: no index record per message in the spool, an append starts its lane's worker without a scan
of the spool, and the dedup locks are not held during an fsync.

Built, measured and dropped: **delivering before the origin's fsync is done.** It took S3's p99 from 4.86 to 2.56 ms (-47%, four runs each,
p=0.029) and its p50 from 1.34 to 0.74 ms, with no effect on CPU. A trace then shows `link_sent` before `spooled`, which means "fsynced", and a
session can get a message that its sender was never told was accepted. What is left of the tail is that fsync.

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
- **Nightly** (`nightly-load.yml`): 5 machines x 200 sessions (the Codespace scale: 10 x 1,000
  starved the 4-vCPU runner until it lost contact with GitHub), every scenario, shaped 2 ms RTT,
  under `nice`; the table in the job summary, profiles as artifacts, an issue on a miss. **Soak**
  on demand: chatter for 24 h (5.5 h on GitHub-hosted runners, which stop a job at 6 h; the
  full 24 h needs a self-hosted runner), passing when RSS stays within 5% and goroutines do not
  grow.

## Resource ceilings (P19-R9)

`daemon.RaiseNoFile` lifts the soft `RLIMIT_NOFILE` to 65,536 or the hard limit (macOS: at most
`OPEN_MAX`, 10,240) and reports the result; `daemon.IsResourceExhausted` classifies EMFILE,
ENFILE, ENOBUFS and ENOMEM as `resource_exhausted`.
