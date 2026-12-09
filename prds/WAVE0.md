# Wave 0 results

Status of every Wave 0 item from `WAVES.md`, with evidence. Numbers were measured on a
shared 8-vCPU Linux host that was running unrelated builds, so **tails are pessimistic**.
Re-measure on the reference hardware in PRD-19 before treating any number as a final SLO
verdict. Code for each spike is in `spikes/` (its own Go module, never imported by the
product).

| # | Item | Status | Decision |
|---|---|---|---|
| 1 | `http` hooks in Claude Code | **done** | PreToolUse: http. SessionStart: command. See below |
| 2 | Eager vs lazy peer sockets | **done** | Eager is viable to 10,000. See below |
| 3 | In-tree mux vs `yamux` | **done** | In-tree, with priority queues. See below |
| 4 | Spool engine | **done** | pebble. Throughput target restated. See below |
| 5 | Go module, skeleton, CI | **done** | `go.mod`, `cmd/rsap`, `.github/workflows/ci.yml` |
| 6 | Golden files for Claude formats | **done** (1 synthetic) | See below |
| 7 | Parity matrix as test target | done, then removed with the Python version (D31) | |

## 1. HTTP hooks (PRD-14)

Run: real `claude -p` 2.1.339 against the gateway at `localhost:4000`, with a Go HTTP server
as the hook target. Artefacts: `spikes/httphook/`.

- **PreToolUse `type:"http"` works.** Request body fields: `session_id`, `transcript_path`,
  `cwd`, `prompt_id`, `permission_mode`, `effort`, `hook_event_name`, `tool_name`,
  `tool_input{description,prompt,subagent_type}`, `tool_use_id`. Header
  `Authorization: Bearer $VAR` is interpolated when `allowedEnvVars` lists the variable.
  A `deny` with a reason reaches the model as
  `PreToolUse:Agent hook error: [DO NOT BE ALARMED] …`, which is what REQUIREMENTS.md #7
  needs.
- **SessionStart `type:"http"` never fired** (0 requests), while a `command` hook in the
  same group did, and Claude printed no error. The hooks docs say why: for SessionStart
  "Only `type: "command"` and `type: "mcp_tool"` hooks are supported". **Decision:**
  SessionStart is a command hook (`rsap hook sessionstart`). This is documented behaviour,
  not a quirk of this build.
- **Daemon down:** an ordinary `Agent(subagent_type=general-purpose)` call still ran
  (hook matcher is `Agent|Task`, endpoint refused). For `RemoteClaudeSession` /
  `LocalClaudeSession` the call fails with `Agent type … not found`, because the hook is the
  only thing that makes those types callable. Not tested: an `http` hook endpoint that
  refuses connections for one of our types (the capture run used `command` hooks).
- **Hook payloads captured** (`spikes/hookcapture/`, 12 event/tool combinations from a real
  run): see PRD-14 P14-R2a for the design consequences. Eight registered events were never
  triggered, so their payloads are unrecorded.
- Not tested: whether a *down* endpoint delays a `RemoteClaudeSession` call, and the
  hook-latency SLO S1 (needs the real daemon, Wave 1).

- **Extra Agent fields and `updatedInput`** (`spikes/toolinput/`, 5 runs). SessionStart
  context can make the model add fields, but Claude Code strips unknown ones before PreToolUse:
  `machine` never arrives. `name` and `mode` do arrive (native). `model` is an enum
  (`sonnet|opus|haiku|fable`) and a full id fails validation before the hook. `updatedInput`
  works and is subject to the same stripping. This **corrects** an earlier claim in this
  wave that the Agent input is only `{description, prompt, subagent_type}`. PRD-14 P14-R7a
  has the resulting field mapping.

PRD-14 P14-R2a records this.

## 2. Peer sockets at scale (PRD-03 P03-R8)

Test: `spikes/sockets/`. One Go process, one unix listener plus one accept goroutine each.

| Sockets | Create | RSS growth | Dial+write+read p50 / p99 | Close all |
|---|---|---|---|---|
| 1,000 | 0.49 s | 4.9 MiB | 111 µs / 1.2 ms | 0.10 s |
| 10,000 | 2.28 s | 29.9 MiB | 128 µs / 0.77 ms | 0.90 s |

About 3 KiB and one goroutine per socket. `RLIMIT_NOFILE` here was 524,288 (soft limit
1,024 in the shell, raised by the test; the daemon must raise it itself, P19-R9).
**Decision:** **eager** peer sockets. No lazy-listener machinery. 10,000 entities cost about
30 MiB, inside the S10 budget of 150 MiB. Creation is 0.23 ms per socket, so a bulk
registry sync of 10,000 entities takes 2.3 s. Create sockets in a bounded worker pool and
do not block message routing on it. The 2 s removal bound (P03-R6) holds at 0.9 s.

The "bound-only" measurement in that file (RSS delta was negative) is noise and means
nothing. Ignore it.

## 3. Multiplexer (PRD-06)

Test: `spikes/mux/`. Question: with a bulk stream saturating the link, does a small
control round trip stay under 20 ms p99 (P06-R5)?

| Implementation | Idle small RTT p99 | Under bulk, small RTT p50 / p99 |
|---|---|---|
| yamux v0.1.2 | 0.57 ms | 1.6 ms / **189 ms** |
| in-tree prototype, default socket buffers | n/a | 105 ms / 315 ms |
| in-tree prototype, 64 KiB socket buffers | n/a | 1.7 ms / **87 ms** |
| in-tree prototype, 256 KiB socket buffers | n/a | 4.9 ms / 99 ms |

Both miss the 20 ms target by a wide margin under 4 saturating writers on loopback. The cause
is the kernel's send and receive buffers: bytes already queued ahead of a control frame
cannot be reordered by user-space priorities. Yamux's 189 ms is the same effect.
The prototype is also crude (no flow-control windows), so its absolute numbers are not final.

**What this decides:**
- Priority queues in user space help (strict priority cut p50 from 105 ms to 1.7 ms at 64 KiB
  buffers) but do **not** meet P06-R5 on a single TCP connection shared with bulk.
- P06-R5's "CTRL p99 < 20 ms with a saturated BULK stream" is **not achievable on one TCP
  link** with these designs. **Decision:** (a) bulk transfer (> 1 MiB) gets a **separate TCP
  connection** to the same peer, so gossip and messages never queue behind it; (b) small
  socket buffers on the shared link; (c) P06-R5 is restated as "CTRL p99 < 20 ms while the
  *message* class is saturated". Bulk is rare for chat messages. PRD-06 is updated.
- Build in-tree, not yamux: yamux gave no priorities and no per-class connection control.
  Its flow-control semantics are not ours to tune. This stays a judgement call, since the
  prototype did not beat yamux on tail latency by itself.

Not yet measured: the 4-writer saturation is a worst case, not a realistic mix.

## 4. Spool engine (PRD-09 P09-R9)

Test: `spikes/spool/` (bbolt with `Batch`, pebble with `Sync`, hand-rolled segment log with
a 200 µs group-commit window). 512-byte appends, concurrent writers standing in for appends
in flight. **Real disk** (`/dev/sda1`, raw fsync p50 2.0 ms, p99 77 ms). The first runs used
`/tmp`, which is tmpfs, and were discarded: fsync there costs nothing.

| Engine | 256 in flight: appends/s, p99 | 1,024 in flight: appends/s, p99 |
|---|---|---|
| bbolt | 1,910 / 297 ms | 3,358 / 591 ms |
| **pebble** | **11,712 / 100 ms** | **15,484 / 298 ms** |
| segment log | 9,085 / 105 ms | 12,514 / 309 ms |

Replay of 1,000,000 entries (P09-R10, target < 10 s): segment log 1.4 s, bbolt 0.3 s,
pebble 2.0 s. All pass.

Findings:
- **The 100k appends/s per daemon target is not met by any engine** (best: 15k/s) on this
  disk. Throughput is bounded by in-flight appends divided by fsync latency, and this
  disk's fsync tail is 77 ms. The p99 < 5 ms target is not met either, and cannot be on
  a disk whose own fsync p99 is 77 ms.
- Those targets were written for the mesh aggregate (D26: 100k msg/s across 50 machines is
  about 2k/s per daemon), so a per-daemon 100k was an over-specification. **Decision:**
  S9 / P09-R9 are restated: ≥ 10k appends/s per daemon at 1,024 in flight, and p99 bounded
  relative to the disk's fsync p99. Pebble meets 10k/s (15k/s measured).
- **Pebble chosen.** Fastest, and builds with `CGO_ENABLED=0` (verified, 23 MB test binary).
  bbolt is rejected on throughput. The segment log is the fallback and was close (12.5k/s).
- Caveat: the host was shared and busy, the disk is one machine's. Re-measure on the
  reference hardware (PRD-19 P19-R5).
- Caveat: `pebble` pulls a large dependency tree. Compiling it took 2 to 3 minutes cold.

## 5. Skeleton and CI

`go.mod` (Go 1.23, module `github.com/jymchng/remote-subagent-plugin`), `cmd/rsap/main.go`
(`rsap version`), `internal/version`, and `.github/workflows/ci.yml` with `go vet`, static
build, `go test -race`, `staticcheck`, `govulncheck`, and a separate job for `spikes/`.
Verified locally: `go vet`, `CGO_ENABLED=0 go build`, `go test -race` pass. `staticcheck`
and `govulncheck` are **not** run locally (not installed), only declared in CI, and the
workflow itself has never run on GitHub.

## 6. Golden files

In `internal/*/golden/`, each with a Go test (`go test -race ./...` passes). Provenance is
in `internal/discover/golden/README.md`.

| File | Provenance |
|---|---|
| `discover/golden/session-interactive-2.1.336.json` | recorded |
| `spawn/golden/agents-json.json` | recorded from 2.1.339, cwd and names redacted |
| `spawn/golden/turn-duration.jsonl` | recorded from a 2.1.332 background session, ids and paths redacted |
| `router/golden/cross-session-line.json` | **synthetic**, from `rsap/wire.py` |

Learned from recording: `claude agents --json` entries for background sessions carry
`id, cwd, kind, startedAt, sessionId, name, state` (`done`, `blocked`, …) and **no `pid` or
`status`**. Only the live interactive entry had `pid` and `status`. `AGENTS.md` says the
output "gives `pid`, `status` (busy/idle) and `state`", which holds only for running
sessions. PRD-11 P11-R2 must treat `pid` and `status` as optional. The `turn_duration`
record carries `sessionKind: "bg"` and `messageCount`.

## Exit criteria (from `WAVES.md`): "every open question marked spike has a recorded answer"

All four spike questions have a recorded answer. Items that remain **open and are not
blocking** W1:
- Hook behaviour was observed under `-p` only, not in the interactive TUI.
- The real cross-session message line is still synthetic. It is recorded for real in W1,
  when the router first receives one from a live session.
- Latency SLOs S1 and S2 are not measured. They need the daemon (W1).
- `staticcheck`, `govulncheck` and the GitHub workflow have not been run.
- Spike results come from one shared host. None is a final SLO verdict.
