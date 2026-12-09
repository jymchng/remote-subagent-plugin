# Delivery waves

Status: W0 done (`WAVE0.md`). W1 built (`WAVE1.md`): every functional exit criterion is met against
real Claude Code, including an unrelated interactive session and background-to-foreground messages.
The S1/S2 latency targets are met only at elevated priority on the shared test host, not on an
ordinary run, and have not been measured on a quiet host.
W2 built (`WAVE2.md`): the v1 scenario runs on Go with real Claude Code and two real daemons, and a
daemon killed mid-burst loses nothing. Missed on this host: spool append rate, link CTRL latency and
throughput. The FastAPI shortener scenario passed (97% coverage, verified by our own pytest run).

Order of work for RSAP v2, by dependency. Each wave ends in something that runs and is
tested, and no wave needs a later one. Work inside a wave can run in parallel. PRD
requirement IDs (`Pnn-Rm`) show what each wave covers. `DECISIONS.md` still governs.

```
W0 spikes ─▶ W1 one machine ─▶ W2 two machines ─▶ W3 the mesh ─▶ W4 hardening ─▶ W5 release
```

## Wave 0: Spikes and skeleton

Settle the choices that could change the design, before building on them.

| Work | PRD | Output |
|---|---|---|
| `http` hook support in the installed Claude Code, and failure behaviour | 14 P14-R2 | Findings written into PRD-14. Fallback chosen if unsupported |
| Lazy vs eager peer sockets at 10,000 entities | 03 P03-R8, 19 | Benchmark and decision |
| In-tree multiplexer vs `yamux` | 06 | Tail-latency and allocation comparison |
| `bbolt` vs `pebble` vs segment log | 09 P09-R9 | 100k appends/s with group commit, or not |
| Go module, package skeleton, CI (`vet`, `staticcheck`, `-race`, `govulncheck`) | 02 | Green empty pipeline |
| Golden files for Claude formats (session JSON, message line, `claude agents --json`, transcript) | 20 P20-R5 | `internal/*/golden/` |
| Copy of the v1 test cases as the parity target | 21 P21-R1, `parity.md` | Matrix with empty Proof column |

**Exit:** every open question marked "spike" has a recorded answer.

## Wave 1: One machine, Local sessions

Everything that works without a network.

| Work | PRD |
|---|---|
| Identity, aliases, peer sockets, reserved names | 03 |
| Registry, single-node (no replication yet) | 07 P07-R1, R3, R6, R8, R9 |
| Session discovery from `~/.claude/sessions` | 10 |
| Spawner: spawn, resolve id, turn tracking, wake, stop | 11 |
| `LocalClaudeSession` | 12 |
| Hooks: HTTP listener, token, SessionStart, PreToolUse | 14 |
| Router, local fast path, `from` rewrite, ordering | 08 P08-R1 to R8, R11 to R14 |
| Local inventory | 15 P15-R1, R2, R5, R11 |
| CLI core: `up/down/status/ls/spawn local/send/stop/doctor` | 16 |

**Exit:** a foreground session spawns `[LOCAL]` sessions, messages them, and is messaged
back unprompted. An unrelated interactive session is discovered and reachable. Hook
p99 under 5 ms (S1) and same-machine message under 2 ms (S2).

## Wave 2: Two machines

The secure link and remote spawn, which matches v1's capability.

| Work | PRD |
|---|---|
| Mesh CA, join tokens, mTLS, cert renewal | 04 P04-R1 to R6, R9, R10 |
| Link, multiplexed streams, framing, backpressure | 06 |
| Static membership with seeds (no SWIM yet) | 05 P05-R3 |
| Spawn RPC to a named machine | 13 P13-R1 to R3, R7, R9 to R12, R14 |
| Cross-machine routing, return addresses | 08 P08-R3, R4, R6 |
| Spool with persist-before-ack and dedup | 09 |
| `rsap mesh init/token/join` | 16 |

**Exit:** the v1 scenario runs on Go: foreground on A spawns `[REMOTE]` on B, two-way
`SendMessage`, FastAPI shortener task. A daemon killed mid-burst loses nothing.

## Wave 3: The mesh

Many-to-many.

| Work | PRD |
|---|---|
| SWIM membership, gossip, suspicion, anti-entropy, graceful leave | 05 |
| Registry replication, alias quorum, tombstones, hybrid clocks | 07 |
| Any-to-any routing, bg to bg, fg to fg, relay through a third machine | 08, 06 P06-R11 |
| Inventory gossip, `--machine auto` placement, tags | 15, 13 P13-R4 to R6 |
| `@rsap`, `@all`, `@machine:<name>` | 03 P03-R4a, 08 P08-R10, 14 P14-R10 |
| Revocation | 04 P04-R7, R8 |
| Unreachable machines: queue, mark, resume | 05 P05-R5, R6, 09 P09-R5 |

**Exit:** the 3-machine e2e in PRD-01. Foreground on X spawns Remote on Y and Local on X,
the Y session messages a Z session, Z replies to the foreground, all four pairings work,
and an alias race across machines yields one winner.

## Wave 4: Hardening

Prove it holds under load and failure.

| Work | PRD |
|---|---|
| Deterministic simulation, fault injection, fuzzing | 20 P20-R2 to R4 |
| Load tests, S1 to S12 on reference hardware, PR benchmark gate | 19 |
| Metrics, tracing, `rsap trace`, `rsap top`, health | 18 |
| Security review, audit log, impersonation tests, `vulnerabilities-scan` | 22 |

**Exit:** all SLOs met in a recorded run. Simulation passes 10,000 seeds. 24 h soak is
flat. No finding of high severity open.

## Wave 5: Release and cutover

| Work | PRD |
|---|---|
| Release pipeline (`.github/workflows/release.yml`), cosign-signed checksums, SBOM, reproducible builds | 17 P17-R2, R9, R10; D28, D29 |
| Single installer with v1 shims, plugin install, service files, upgrade, uninstall | 17, 16 P16-R7, R8 |
| `rsap migrate` and rollback from v1 | 21 P21-R5 to R7 |
| Regenerate screenshots, update `README.md`, `AGENTS.md`, `CLAUDE.md`, `REQUIREMENTS.md`, `CHANGELOG.md` | 20 P20-R7, 21 P21-R8 |
| Parity matrix complete, then delete the Python code, tag `v1-final` and `2.0.0` | 21 P21-R3 |

**Exit:** the one-line install works on clean Linux and macOS, the parity matrix has no
empty rows, and Python is gone from the runtime path.

## Cross-wave rules

- A wave starts only when the previous exit criteria hold. Spikes in W0 may overlap
  with the first week of W1.
- Every wave leaves `go test -race ./...` green and updates `CHANGELOG.md`.
- The Python implementation stays the default for new installs until the end of W3, as
  PRD-21 P21-R3 phases 1 to 3 require.
- Tests for a wave's exit criteria are written at the start of that wave.

## PRD to wave

| PRD | Waves |
|---|---|
| 01 Vision | all (acceptance in W3) |
| 02 Architecture | W0, W1 |
| 03 Identity | W1, W3 |
| 04 PKI | W2, W3 |
| 05 Membership | W2, W3 |
| 06 Transport | W0, W2 |
| 07 Registry | W1, W3 |
| 08 Router | W1, W2, W3 |
| 09 Spool | W0, W2, W3 |
| 10 Discovery | W1 |
| 11 Spawner | W1 |
| 12 LocalClaudeSession | W1 |
| 13 RemoteClaudeSession | W2, W3 |
| 14 Hooks | W0, W1, W3 |
| 15 Inventory | W1, W3 |
| 16 CLI | W1, W2, W5 |
| 17 Installers | W5 |
| 18 Observability | W4 |
| 19 Performance | W0, W4 |
| 20 Testing | W0, W4, W5 |
| 21 Migration | W0, W5 |
| 22 Security | W4 |
