# PRD-29: Nested spawning with depth and fan-out limits

Status: built (2026-12-22, D33), except R7; see "As built". It revises decision D24 ("no recursive spawning in v2").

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

## As built

- **D24 was not enforced before this.** `RSAP_DISABLE=1` in the environment of `claude --bg` does not reach the session:
  Claude Code's background service starts it with its own environment. Since the hooks became command hooks, any spawned
  session could start others, without limit. The rule is now the daemon's: it looks up the calling session in its
  registry (`Daemon.admit`, `internal/daemon/tree.go`).
- R1: a refused spawn answers `depth_exceeded`. `rsap spawn` sends `CLAUDE_CODE_SESSION_ID`, so a session that runs the
  command in its shell is held to the same limits. That is a guard against runaway trees, not a security boundary: a
  session can run any command its user can, and can unset the variable.
- R2: `root` and `depth` are derived for plain sessions and stored only for nested ones and for those with rights, so
  signed registry frames of a mesh that does not nest are unchanged. An older machine that relays the frame of a
  machine with nested sessions cannot verify it: upgrade every machine before using `--allow-spawn`.
- R3: the budgets count sessions that spawned sessions started (depth 2 and below). What a foreground session starts
  itself is not limited, as before. Each session's entry carries how many it has started (`Started`), instead of one
  counter in the root's entry: only the owner of an entry may write it, and the root may be on another machine.
  Machines that spawn into one tree at the same moment can each miss the other's newest session, so the limits can be
  passed by that many.
- R4: the variable reaches the hooks through the `--settings` file (`~/.rsap/claude-settings.spawn-<n>.json`), which
  Claude Code keeps when it resumes a session. It decides nothing by itself; it tells a session of ours that is not yet
  registered (`caller_unknown`, after 5 s) from one that is not ours.
- The target answers `caller_unknown` when the caller says it is nested and its entry has not arrived within 3 s.
- Sessions on SSH hosts (PRD-35) cannot be given rights: there is no plugin there. `--machine auto` skips those hosts
  when `--allow-spawn` is given.
- R5: on a foreground session, `stop --tree` stops everything below it and leaves the session itself.
- R7 waits for PRD-24. Until then a worker's first reply comes back with the spawn, and later ones by `SendMessage` to
  its direct parent, whose address its task names.
- Tests: `tests/nested_e2e.sh` (two daemons), `internal/daemon/tree_test.go`, `internal/hook/nested_test.go`; a live run
  with Claude Code 2.1.355 on one machine.

## Open questions

- None. The owner adopted this PRD on 2026-12-22 (D33), with the defaults above.
