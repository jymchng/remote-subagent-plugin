# Wave 4: simulation, fault injection, fuzzing, golden tests (PRD-20)

Results of P20-R2 to R5 and R9, measured on 2026-12-18. The development host is shared with other
work, so timings there are indicative; the nightly numbers come from GitHub-hosted runners.

## Deterministic simulation (P20-R2, R9)

`internal/sim` runs 3 to 6 nodes on a virtual clock and a fake network, driving the real
`registry`, `spool` and dedup code. Faults drawn from the seed: drop, duplicate, delay and reorder,
partitions with alias races on both sides, crashes (including inside the delivery handler, before
and after the write), stalls, full disks and, new at integration, clock jumps. After each run the
checker verifies: replicas converge, no alias has two live holders, every acknowledged message is
observed at least once, in per-pair order, and exactly once outside crash windows, and membership
converges within the PRD-05 bound. A failing seed prints itself and replays bit for bit
(`TestSimReplayBitForBit`, `RSAP_SIM_SEED`).

| Run | Result |
|---|---|
| PR tier, `go test ./internal/sim` (200 seeds, dev host) | pass in 65 s: 1,097,036 events, 6,948 acknowledged messages, 69 duplicates, all inside the 69 crash windows; membership p99 join 54 ms, heal 100 ms, failure known 2.65 s |
| Nightly, 10,000 seeds in 5 shards ([run 50250626164](https://github.com/jymchng/remote-subagent-plugin/actions/runs/50250626164)) | every seed passes; 77 to 96 s a shard |
| Checker self-test (`TestSimCatchesBugs`) | each planted bug is caught: `no-dedup` (seed 1), `ack-early` (seed 1), `no-frame-order` (seed 19) |
| Clock jumps (`TestSimClockJumps`, 40 seeds, 2 jumps each of 1 min to 2 h, forward or back) | every property holds |

The clock-jump runs show that nothing breaks; they do not show that the code's guards against a
clock that steps back are needed. Removing the monotonic guard of the simulated alias stamp, or of
the SWIM incarnation, was not caught by those 40 seeds, because the simulation keeps its own alias
stamps and a node rarely restarts during a backward jump. The real registry's hybrid clock is
covered by unit tests instead (`TestBackwardsWallClockDoesNotHideANewEntity`, and the restart test
in `persist_test.go`). A jump past the spool's 24 h TTL expires queued messages, by design.

## Fault injection on real processes (P20-R3)

`internal/faults` runs real `rsap serve` processes, one `HOME` and `RSAP_HOME` per machine, with
fake sessions (`testdata/sink`: a session file in Claude Code 2.1.352's format and a messaging
socket, started with argv[0] `claude` so discovery takes it for Claude Code). Messages are sent with
`rsap send`; acknowledged means `delivered` or `queued` and exit 0. The nine tests run in parallel
in 31 to 37 s under `-race`; after the port fix below, three consecutive runs passed.
Mesh ports come from below the kernel's ephemeral range in pairs (the founder's join port is the mesh
port + 1): a port taken with `:0` and released was once grabbed by another test's outgoing connection
in CI.

| Fault | Documented behaviour (what the test asserts) | Measured |
|---|---|---|
| SIGKILL of the receiving daemon mid-burst, restart 20 sends later | sends keep being acknowledged (queued); all delivered in order after the restart | 60 of 60, in order, 0 duplicates |
| SIGKILL of the sender with 40 messages queued for a machine that is down | what was acknowledged was persisted; all delivered after both restart | 40 of 40, in order, 0 duplicates |
| SIGSTOP of the receiver for 4 s mid-burst | no send hangs; backlog delivered in order after SIGCONT | slowest send 86 to 283 ms; delivered 100 to 200 ms after SIGCONT |
| Disk full (`RSAP_SPOOL_MIN_FREE` above the free space, the spool's own guard) | remote sends refused with `queue_full`, never acknowledged; earlier queue kept and delivered; local sends unaffected; sends accepted once space returns | 5 refused, 10 earlier delivered, local send ok |
| Spool log segment cut in half while the daemon is down | daemon starts; the intact prefix is delivered in order; no partial record; new sends work | 15 of 30 delivered as a prefix, 15 after the cut lost |
| Corrupt frames on a connection authenticated as a real member (oversize length, kind past the end, random bytes) | that connection is closed, nothing else: daemon up, real link up, all messages delivered | 3 connections closed; 20 of 20 delivered in order |
| Expired certificates (mesh founded 100 days ago) | the founder renews its own certificate at start; an expired member cannot link and reports `certificate=expired` and a critical `cert_expired` alert; revoke, `mesh token --replace`, `mesh join --replace` bring it back | as documented; after rejoining the member links and receives |
| Revoked certificate | links to it close on every member within seconds and stay refused after its restart; its sessions stay listed (orphaned) but sends to them are refused; the rest of the mesh is unaffected | as documented, after the fix below |
| Slow-reading receiver (does not read for 6 s, sent 20 x 64 KiB) | only its own messages wait; another session on that machine gets each message at once; the slow one gets all, in order, once it reads | fast session served throughout; slow one 20 of 20 in order |
| Clock jump | a real process's clock cannot be moved without root (CAP_SYS_TIME), and LD_PRELOAD time fakers do not reach a static Go binary: covered by the simulation and unit tests above, and by the expired-certificate test for the wall-clock checks | see above |

### Findings

1. **Fixed: a message for a revoked machine's session was acknowledged.** `Mesh.Send` queued it
   ("queued", exit 0) and it waited in the spool until it expired 24 h later. It is now refused
   as `unreachable`. `TestRevokedMachineIsCutOffMeshWide` fails without the fix.
2. **Accepted, documented: damage to the spool's log is not detected.** The records after a cut
   are lost, and health stays `ok`, because pebble reads a cut tail like the torn write of a crash.
   This is media damage, outside the crash model that "persisted before acknowledged" covers.
   Detecting it would take a separate high-water mark of acknowledged sequence numbers.
3. **Note: order at the session depends on the receiver.** The router writes each line on its own
   connection and closes it before writing the next, so a receiver that reads its connections in
   the order it accepts them sees the order RSAP sent. The first version of the test sink read
   connections concurrently and saw reordering under a backlog; RSAP's own order was correct.
4. **Note: a restarted daemon forgets other machines' sessions until they reconnect.** This is
   P07-R8 (only a machine's own sessions persist): a send to one of them answers
   `unknown_destination` until its machine is back.

## Fuzzing (P20-R4)

Twelve targets with checked-in corpora: the frame parser (`link`), the line parser and the `from`
rewrite (`wire`), the flag grammar (`hook`), socket names (`peers`), the join token (`pki`),
`mesh.json` (`daemon`), `registry.db` (`registry`), spool records (`spool`, decode and encode), the
session file (`discover`) and the transcript tail (`spawn`). The nightly workflow fuzzes each for
10 minutes.

The first nightly run found two bugs in `wire`, both fixed with the inputs checked in:

- `FuzzRewriteFrom`: a number that is not JSON (`00`) passed through the scanner, so the rewritten
  line was not JSON either. The scanner now checks numbers against the JSON grammar.
- `FuzzParse`: a raw invalid UTF-8 byte in `from` was returned as is, where `encoding/json` (and so
  Claude Code) reads U+FFFD. The fast path is now taken only for valid UTF-8.

The other ten targets ran 10 minutes each with no failure. After the fix, both `wire` targets ran
10 minutes each on the development host with no failure.

## Golden tests (P20-R5)

Recorded Claude Code 2.1.352 formats run through the real parsers: cross-session lines (from a
background and a foreground session: parse, keys, `from` rewrite), session files (background and
foreground), `claude agents --json`, `--bg` stdout, and a transcript with `turn_duration`. A Claude
Code upgrade that changes one of these fails a test. Personal data is stripped
(`internal/wire/testdata/golden/README.md`).
