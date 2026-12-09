# Wave 2 results

Wave 2 (`WAVES.md`): two machines. The secure link, the durable spool and remote spawn, so the v1
scenario runs on Go. Numbers come from one shared 8-vCPU host (load average 10 to 30), so tails are
pessimistic. Nothing here is committed.

## Status

| Item | PRD | Status |
|---|---|---|
| Mesh CA, join tokens, mTLS | 04 | done (`internal/pki`): `rsap mesh init/token/join`; renewal, revocation, signer copies are W3 |
| Link, multiplexed streams, framing, backpressure | 06 | done (`internal/link`), **CTRL-latency and throughput targets missed** (below) |
| Static membership with seeds | 05 | done (`internal/mesh`: dial the listed peers, accept others, no SWIM) |
| Spawn RPC to a named machine, `--machine auto` | 13 | done (`internal/rpc`, `internal/daemon/meshspawn.go`) |
| Cross-machine routing, return addresses | 08 | done (`router.Config.Remote`, `Envelope.Sender`) |
| Spool with persist-before-ack and dedup | 09 | done (`internal/spool`), **append-rate target missed** (below) |
| `rsap mesh init/token/join/ls`, `rsap spawn remote` | 16 | done (`internal/cli/mesh.go`) |

## Exit criteria (from `WAVES.md`)

> the v1 scenario runs on Go: foreground on A spawns `[REMOTE]` on B, two-way `SendMessage`,
> FastAPI shortener task. A daemon killed mid-burst loses nothing.

| Criterion | Result |
|---|---|
| Foreground on A spawns `[REMOTE]` on B | **Met, real** (`tests/w2_e2e.sh`, two real `rsap` daemons, real Claude Code, the live gateway). A real `claude -p` on alpha called `RemoteClaudeSession` with `--machine beta`; the session ran on beta (`claude agents` on beta lists `[REMOTE] remote-worker`, alpha's lists none) and answered PONG. |
| Two-way `SendMessage` | **Met, real.** alpha foreground to the remote session: it received `PING-A2B` through a peer socket on beta. Remote session to alpha: alpha's transcript holds a message from the remote session that came through the mesh. |
| A daemon killed mid-burst loses nothing | **Met, with two stated limits.** At the Go level: `internal/mesh` `TestKill9MidBurstLosesNothing` SIGKILLs a process mid-burst; 400 acknowledged appends were all in the reopened spool and were delivered once, in order, to the owner. Live: `tests/w2_e2e.sh` SIGKILLs alpha's daemon after message 15 of 40 and restarts it; the 40 `rsap send` calls were all acknowledged and the 40 numbered messages each reached the remote session exactly once. Limits: (a) the live burst is paced at 1 s because of the Claude receive-side drops below; (b) sends made while the daemon is down fail to connect and are not acknowledged, by design; (c) **the live step does not prove replay of queued-but-undelivered messages**: at 1 s pacing every earlier message had already been delivered when the daemon was killed, and the restart finished before the next send, so it shows the restarted daemon resumes service and loses nothing acknowledged, not that a backlog survives. That backlog case is proved only at the Go level, against a counting fake receiver and not a real Claude session. |
| FastAPI URL shortener task (REQUIREMENTS #23) | **Met, real** (`tests/w2_shortener.sh`): a foreground `claude -p` on alpha started `[REMOTE] shortener` on beta over the mesh; the remote session built `main.py` and `test_main.py` in beta's default work dir. The script then ran `pytest --cov` itself on beta's disk, not trusting the model's report: 7 passed, TOTAL coverage 97% (requirement: at least 50%). The `evidences/` screenshots for this path were not regenerated (REQUIREMENTS #30, #33). |

## Verified against real Claude Code

`tests/w2_e2e.sh` passed on the final code. Steps it checks, from transcripts and `claude agents`, not
from the foreground model's words: the mesh forms and both sides list each other as up; a reused join
token is rejected; the Agent tool result begins `[DO NOT BE ALARMED]` and names the `[REMOTE]` session; the
session runs only on beta; alpha to remote and remote to alpha messages arrive through peer sockets; the
paced kill-9 burst loses and duplicates nothing.

## Bugs the live run found that the unit tests missed

- **`rsap up` reported ready before the daemon's mesh and join ports were listening.** `up` waits for the
  admin socket, and the daemon opened that first, so `rsap mesh join` straight after `rsap up` got
  "connection refused". My first fix (moving the join listener out of a goroutine) did not help; a
  regression test I wrote for it passed anyway because it waited for `Start` to return. The fix is to open the
  admin socket last; `TestAdminSocketAnswersOnlyAfterEveryListenerIsUp` probes the instant the admin
  socket answers, fails on round 0 with the old ordering and passes with the fix.
- **Placement used an inventory that did not exist yet.** A spawn right after a link came up failed with
  `no_machine_fits` (no inventory for the peer). The daemon now fetches the inventory synchronously before
  placing.
- **Test-script mistakes, not product bugs:** the second foreground `claude -p` ran without the per-machine
  environment (no gateway); the model was asked for a "named" session without a `--name` flag line, so it got
  an auto alias.

## Finding: Claude Code drops cross-session messages that arrive too fast

A plain local session, no mesh (`spikes/burstprobe/burst_local.sh`), kept 42 of 200 numbered messages sent
back to back, 37 of 60 sent 0.2 s apart, and 60 of 60 sent 1 s apart. The socket write succeeds either way, so
the sender (RSAP or anything else) cannot tell. The transcript's `queue-operation` records show what Claude
received. This is Claude Code's receive side, not RSAP, but it means **at-least-once delivery to the socket is
all RSAP can guarantee; delivery to the model needs the sender to pace itself**. PRD-08/09 need a note and
`@all`/broadcast and burst senders need a rate default (the router's 200 msg/s per sender is far above what a
session absorbs). Not changed in W2.

## Targets missed

- **Spool append rate (PRD-09 P09-R9, S9):** 3.2 to 4.6k append+ack pairs/s on a real disk against a 10k/s
  appends target; the bare engine does 11 to 13k pairs/s on the same workload, so the spool costs about 3x.
  Profile: `db.Get` is 30% (the duplicate check, then a second `Get` for the sequence) and skiplist insertion
  about 17%. I removed one syscall per append (the free-disk check, now once per batch), which did not move the
  number. Not optimised further. The raw disk's fsync p99 on this host is 75 ms.
- **CTRL ping latency under a saturated MSG class (PRD-06 P06-R5):** p99 93 to 113 ms on this host (target
  20 ms), 69 of 200 pings over 20 ms in the last race run. W0 already showed this host stalls blocked threads
  about 70 ms in roughly 1 wake-up in 1,000 (`spikes/stallprobe`), and a socket-buffer sweep did not recover
  it. The p50 is 2 to 80 ms between runs.
- **Link throughput (P06 acceptance):** 81.6k one-way frames/s and 24.9k round trips/s against 200k/s.
- Same caveat as Wave 1: no quiet host, so these are not final verdicts, but they are measured misses.

## Deviations from the PRDs

- **Frame bodies are JSON, not protobuf** (PRD-06 P06-R4): the dependency list has no protobuf library. See
  `internal/meshproto`.
- **Join secret travels inside the pinned TLS connection** instead of an HMAC proof (PRD-04 P04-R4): an HMAC
  would need the signer to store the secret. The signer stores only its sha256. Wrong, expired and used tokens
  give the identical error.
- **No second TCP connection for bulk traffic** (W0 decision), no relay, no TLS session resumption, no
  P06-R1 duplicate-connection resolution beyond keeping the link whose initiator has the smaller name.
- **Largest spawn prompt is 124 KiB** (`rpc.MaxPrompt`), not 1 MiB: Linux caps one argv element at 128 KiB, so
  anything larger failed in exec. A longer task has to be written to a file.
- **Registry exchange sends the full own-entity set** on change and every few seconds, with no deltas or
  anti-entropy (W3).
- **A `from` path from another machine is never matched against local sockets**: the mesh names the sender by
  entity ID (`router.Envelope.Sender`), because a remote path could equal a local session's path.

## Not done

- Cert auto-renewal, revocation, signer copies, SWIM, gossip, relay, alias quorum (W3).
- `rsap mesh revoke|unrevoke|signer|seeds`, `rsap machines`, `rsap spool`, `rsap resolve`.
- Regenerated `evidences/` screenshots for the Go mesh (REQUIREMENTS #30, #33, #34); the old ones show the Python version.
- `internal/spool.Expire` is O(pending); expired messages are logged, the sender is not notified (P09-R7).
- macOS: never run. `staticcheck`, `govulncheck` and the GitHub workflow: never run.
- Setup scripts and the installer for the Go binary (W5). The shipped plugin is still the Python one.

## How Wave 2 was built

Four subagents built `pki`, `link`, `spool` and `rpc` against `internal/meshproto`, which I wrote first. I
checked each one: tests, and the claims I could probe (uniform join rejection, the slow pipe test, the spool
append rate, the prompt-size limit, which I corrected). I wrote `internal/mesh`, the router's remote hand-off,
the registry's `ReplaceMachine`/`MarkMachine`, the daemon wiring, the CLI mesh commands and both end-to-end
tests myself.
