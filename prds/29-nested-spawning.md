# PRD-29: Nested spawning with depth and fan-out limits

Status: proposed (2026-12-19). **Changes decision D24** ("no recursive spawning in v2"), so it needs the owner's
agreement before it is built; until then D24 stands and this PRD is a design on file.

## Summary

Only foreground sessions can spawn. A spawned session that discovers its task splits into parts (one reviewer
per package, one tester per platform) must do the parts itself, one after another, or ask its parent to spawn
for it. This PRD lets spawned sessions spawn, under limits that make runaway trees impossible: a maximum depth, a
maximum number of descendants per root, and a per-tree session budget, all enforced by the daemons, not by the
model.

## Motivation

- Coordinator patterns ("plan, then fan out to workers on several machines") must today be run from the
  foreground, which ties the user's terminal to the whole job.
- D24 chose no recursion for v2 to avoid storms. The mesh now has the pieces to bound them: parent links in the
  registry (P13-R11), audit, resource guards, and (PRD-26) per-machine caps.

## Requirements

- P29-R1. **Opt-in per spawn.** `--allow-spawn <depth>` (default 0, i.e. today's behaviour) on a spawn gives the new
  session spawn rights to that depth. A session spawned at depth d with `--allow-spawn k` may itself grant at most
  `k-1`. The absolute cap is `spawn.max_depth` (default 3).
- P29-R2. **Tree identity.** Every entity carries `root` (the foreground session at the top) and `depth`; both are
  set by the daemon from the caller's registry entry, never from the request.
- P29-R3. **Tree budget.** A tree may hold at most `spawn.max_tree` live sessions (default 16) and start at most
  `spawn.max_tree_total` over its life (default 64). Beyond either, spawns fail with `tree_budget`.
- P29-R4. **Hooks in spawned sessions.** A session with spawn rights runs with `RSAP_SPAWN_DEPTH=<n>` instead of
  `RSAP_DISABLE=1`: its PreToolUse hook handles only our two subagent types and refuses everything else as now;
  its SessionStart context is the short form (no machine table unless asked with `/machines`).
- P29-R5. **Stop a tree.** `rsap stop --tree <addr>` stops a session and all its descendants, leaves first.
  Stopping a root's foreground session does not stop its tree (sessions outlive their parent, as today).
- P29-R6. **Visibility.** `rsap ls --tree` prints sessions indented under their parents; `rsap tail` and the audit
  trail carry `root` and `depth`.
- P29-R7. **Results flow up.** PRD-24 `--notify` sends a child's results to its direct parent, so a coordinator
  receives its workers' answers without the root being flooded.

## Design

- The checks in R1 to R3 run in the caller's daemon and again in the target's (the target trusts only the
  registry's view of the caller), so a modified client cannot exceed them.
- Tree counters live in the registry entry of the root and are updated by the replicated registry (PRD-07); a
  brief over-count during a partition errs toward refusing.

## Interfaces

- Flag: `--allow-spawn <n>`. CLI: `rsap stop --tree`, `rsap ls --tree`.
- Config: `[spawn] max_depth`, `max_tree`, `max_tree_total`.

## Acceptance criteria

- A foreground session spawns a coordinator with `--allow-spawn 1`; the coordinator spawns three workers on two
  machines; their results reach the coordinator; a worker's own spawn attempt fails with `depth_exceeded`.
- A coordinator told to spawn 100 workers gets `tree_budget` after 16 live ones.
- `rsap stop --tree` on the coordinator leaves no session of the tree running.

## Risks

- Trees multiply cost (tokens, RAM). The budgets and per-machine caps bound it; defaults are conservative.
- Model prompts at depth > 0 grow (SessionStart context); the short form keeps it under 300 tokens.

## Open questions

- Owner decision: adopt this PRD (revising D24) or keep D24. Proposed: adopt, with the defaults above.
