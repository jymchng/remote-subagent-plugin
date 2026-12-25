# PRDs: RSAP v2, the many-to-many Claude session mesh (Go)

Product requirements for turning RSAP from a point-to-point proxy (A → B) into a
**many-to-many mesh** written in **Go**. Read `DECISIONS.md` first. It records every
choice the user made, and the PRDs follow it.

## Goal

1. Any foreground Claude Code session can spawn a `RemoteClaudeSession` (on any mesh
   machine) and a `LocalClaudeSession` (on its own machine).
2. Any entity can message any other entity through Claude Code's own `SendMessage`,
   with no authorization policy beyond mesh membership.
3. One static Go binary, highly concurrent, with hard performance SLOs.

## Index

| # | PRD | Subject |
|---|---|---|
| 01 | [Vision and scope](01-vision-and-scope.md) | Problem, goals, non-goals, personas, success metrics |
| 02 | [Architecture](02-architecture.md) | Daemon, packages, goroutine model, data flow |
| 03 | [Identity and addressing](03-identity-and-addressing.md) | Entities, IDs, aliases, `uds:` peer sockets |
| 04 | [Mesh PKI and join](04-mesh-pki-and-join.md) | Mesh CA, join tokens, mTLS, revocation |
| 05 | [Membership and gossip](05-membership-and-gossip.md) | SWIM, seeds, liveness, state dissemination |
| 06 | [Transport](06-transport.md) | Peer links, multiplexing, framing, backpressure |
| 07 | [Session registry](07-session-registry.md) | Replicated registry of sessions and aliases |
| 08 | [Message router](08-message-router.md) | `SendMessage` routing, `from` rewriting, loops |
| 09 | [Delivery and spool](09-delivery-and-spool.md) | At-least-once, ordering, dedup, durable spool |
| 10 | [Session discovery](10-session-discovery.md) | Scanning `~/.claude/sessions`, peer sockets |
| 11 | [Session spawner](11-session-spawner.md) | Shared `claude --bg` lifecycle, stop/resume |
| 12 | [LocalClaudeSession](12-local-claude-session.md) | Local spawn |
| 13 | [RemoteClaudeSession](13-remote-claude-session.md) | Remote spawn, placement, `--machine` |
| 14 | [Hooks and SessionStart](14-hooks-and-sessionstart.md) | HTTP hooks, Agent interception, model context |
| 15 | [Resource inventory](15-resource-inventory.md) | CPU/RAM/disk/load, `auto` placement |
| 16 | [CLI and operations](16-cli-and-operations.md) | `rsap` commands, config, lifecycle |
| 17 | [Installers and release](17-installers-and-release.md) | Static binary, scripts, GitHub Releases |
| 18 | [Observability](18-observability.md) | Logs, metrics, tracing, `rsap top` |
| 19 | [Performance and benchmarks](19-performance-and-benchmarks.md) | SLOs, load tests, CI gates |
| 20 | [Testing and e2e](20-testing-and-e2e.md) | Unit, fault injection, multi-machine e2e |
| 22 | [Security model](22-security-model.md) | Threats, trust boundaries, hardening |

## Enhancement PRDs (proposed 2026-12-19)

Written after a review of the shipped 2.6.1 code, for what the plugin cannot do yet. Each is `proposed` until it
is scheduled; PRD-29 (D33, revising D24) and PRD-35 (D32) were agreed on 2026-12-22. 23, 24
(most of it), 25, 28, 29, 32, 35 and 36 are built, and of 27 the peek.

| # | PRD | Subject | Depends on |
|---|---|---|---|
| 23 | [Paced delivery and receipts](23-paced-delivery-and-receipts.md) | Per-session inbox that paces and merges messages so Claude Code drops none; `rsap msg`, drop notices (P09-R8) | |
| 24 | [Turn results and waiting](24-turn-results-and-waiting.md) | Turn watcher, `--notify`, `rsap result`, `rsap wait`, idle subscription spike | 23 |
| 25 | [Workspaces and file transfer](25-workspaces-and-file-transfer.md) | `--repo` hands the caller's repository to a remote session, `rsap fetch` brings changes back, `rsap cp`, `rsap move` | |
| 26 | [Lifecycle policies](26-session-lifecycle-policies.md) | `--timeout`, `--idle-stop`, `--max-turns`, per-machine cap, `rsap gc` | 24 |
| 27 | [Session inspection](27-session-inspection.md) | `rsap peek`, `rsap log -f`, `rsap attach`, stuck detection | 24 |
| 28 | [MCP interface](28-mcp-interface.md) | `rsap mcp`: typed tools for listing, results, waiting, inspection; usable by spawned sessions | 23, 24, 27 |
| 29 | [Nested spawning](29-nested-spawning.md) | Spawned sessions spawn, bounded by depth and tree budgets (D33) | 24, 26 |
| 30 | [Fan-out and groups](30-fan-out-and-groups.md) | `--count`, `--each`, `@group:<name>`, group wait and stop | 23, 24 |
| 31 | [Placement v2](31-placement-v2.md) | GPU inventory, labels, queueing for capacity, affinity, `rsap place --dry-run` | 25 (affinity) |
| 32 | [Reachability and tunnels](32-reachability-and-tunnels.md) | Outbound-only members, reach probes, SSH carrier for links and joins | |
| 33 | [macOS sessions](33-macos-sessions.md) | Darwin process identity, kqueue, inventory, cross-OS end-to-end in CI | 32 (CI mesh) |
| 34 | [Environment and secrets](34-session-environment-and-secrets.md) | `--env` forwarding by name, secret files, machine profiles | |
| 35 | [SSH spawn](35-ssh-spawn.md) | Spawn on any machine reachable by `ssh` with no install or join: a guest daemon started over SSH, sponsored by the caller's daemon; `rsap ssh add|test|promote|rm` (adds D32) | 32 (SSH carrier) |
| 36 | [What to take from T3 Code](36-what-to-take-from-t3-code.md) | Comparison with T3 Code; `rsap send --wait`, needs-input state, `--worktree` | 24 |
| 37 | [Other coding agents](37-other-coding-agents.md) | Built: sessions of Codex, fdx, onlybash and OpenCode in the mesh, one driver each | 24, 28 |
| 38 | [Test coverage](38-test-coverage.md) | Coverage of the whole module measured in CI, above 80% | |
| 39 | [Delivery cost](39-delivery-cost.md) | Less CPU per message between machines, a shorter tail (S3, S6) | |
| 40 | [Idle cost](40-idle-cost.md) | No periodic work that finds nothing new (S10) | |
| 41 | [Hook time and context](41-context-and-hook-cost.md) | A budget for the SessionStart text, faster hooks | |
| 42 | [Usage](42-usage-accounting.md) | Tokens and time per session, tree and machine; `--max-tokens` | 26, 27 |
| 43 | [Spawn templates](43-spawn-templates.md) | A name for a combination of spawn flags | 26, 30, 31, 34 |

What is left is scheduled in Waves 6 to 9: see [`WAVES.md`](WAVES.md).

Also: [`DECISIONS.md`](DECISIONS.md) (every user decision) and [`PARITY.md`](PARITY.md) (what shipped in
`v2.0.0-rc2` and what is still open).

## PRD template

Every PRD has: **Summary**, **Motivation**, **Requirements** (numbered, `Pnn-Rm`),
**Design**, **Interfaces**, **Acceptance criteria**, **Risks**, **Open questions**.
Requirement IDs are stable, so other PRDs and tests can cite them.
