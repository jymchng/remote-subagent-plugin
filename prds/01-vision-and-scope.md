# PRD-01: Vision and scope

## Summary

RSAP today lets one foreground Claude Code session on machine A start and talk to
backgrounded sessions on machine B over a fixed UDS ⇄ TLS ⇄ UDS bridge. RSAP v2 makes
every machine an equal peer in a **mesh**. Any session can start sessions locally or on
any other machine, and any session can message any other session with `SendMessage`.
It is written in Go as a single static binary.

## Motivation

- The earlier bridge was point-to-point. With N machines it needs N² manual pairings, and
  sessions on two remote machines cannot talk to each other.
- Only the foreground can start sessions, and only remotely. Starting a local background
  session needs a separate mechanism.
- The earlier threads-and-`select` splice does not meet the latency or concurrency a busy
  mesh needs (see PRD-19).

## Personas

- **Foreground model.** A Claude Code session that decides, on its own, to fan work out
  to other sessions. Needs a small, learnable surface: two `subagent_type` values and
  `SendMessage`.
- **Background session.** A spawned session that must message its parent, its siblings
  and unrelated sessions, unprompted.
- **Operator.** Sets up and runs the mesh across a few to dozens of machines. Needs
  one-line install, join tokens, clear status and no surprise outages.

## Requirements

- P01-R1. Any foreground session with the plugin can spawn `RemoteClaudeSession` on any
  live mesh machine and `LocalClaudeSession` on its own machine (D1, D6, D16).
- P01-R2. Any entity can message any other entity with native `SendMessage`
  (`to="uds:…"` or by alias), across machines and across all four pairings in D7.
- P01-R3. Topology is a full mesh of identical peer daemons, with no central server (D4).
- P01-R4. Implementation language is Go. Standard library plus a short vetted dependency
  list (PRD-02 lists it). One static binary per OS/arch (D2, D23).
- P01-R5. The mesh meets the SLOs in PRD-19 (D21).
- P01-R6. Mesh membership is the only authorization gate (D15).
- P01-R7. (Removed 2026-12-09, D31: the Python version no longer exists, so there is nothing to keep working.)

## Non-goals

- Migrating or respawning sessions when their machine leaves (D14).
- Windows (D23).
- Replicating session transcripts, or a shared filesystem.
- Per-entity authorization, groups or ACLs (D15).
- Running or scheduling non-Claude workloads.
- A central control plane or UI.

## Success metrics

| Metric | Target |
|---|---|
| Time to add a machine (install and join) | < 2 minutes |
| Sessions spawnable per second per machine | ≥ 20 (bounded by `claude --bg`) |
| Message loss under daemon restart or partition < 5 min | 0 |
| Hook round trip p99 | < 5 ms |
| Mesh size supported | 50 machines, 10,000 sessions |

## Acceptance criteria

- A 3-machine e2e run (PRD-20): the foreground on X spawns a Remote session on Y and a
  Local session on X; the Y session messages a Z session; Z replies to the foreground;
  every message arrives exactly once from the receiver's point of view.
- No PRD requirement contradicts `DECISIONS.md`.

## Risks

- Claude Code's `--bg`, messaging socket and `~/.claude/sessions` layout are
  undocumented and can change. PRD-10 and PRD-11 pin a tested version range and fail soft.
- `http` hooks may not be available in every Claude Code version (D12). See PRD-14.

## Open questions

- None. Details are deferred to the subsystem PRDs.
