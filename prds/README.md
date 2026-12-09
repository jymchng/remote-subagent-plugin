# PRDs: RSAP v2, the many-to-many Claude session mesh (Go)

Product requirements for turning RSAP from a point-to-point Python proxy (A → B) into a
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
| 21 | [Python migration](21-python-migration.md) | Parity gate, cutover, deletion |
| 22 | [Security model](22-security-model.md) | Threats, trust boundaries, hardening |

Also: [`WAVES.md`](WAVES.md) (delivery order, W0 to W5, with exit criteria),
[`DECISIONS.md`](DECISIONS.md) (D1–D27, every user decision) and
[`parity.md`](parity.md) (v1 requirement → v2 PRD matrix).

## PRD template

Every PRD has: **Summary**, **Motivation**, **Requirements** (numbered, `Pnn-Rm`),
**Design**, **Interfaces**, **Acceptance criteria**, **Risks**, **Open questions**.
Requirement IDs are stable, so other PRDs and tests can cite them.
