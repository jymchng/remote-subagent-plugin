# PRD-41: What RSAP costs a Claude Code session: hook time and context

Status: scheduled (Wave 8). Extends PRD-14.

## Summary

Every session pays for the plugin twice: the SessionStart hook delays its start, and the text it adds stays in the model's context for
the whole conversation. Both grow with the mesh. This PRD bounds them.

## Requirements

- P41-R1. **A budget for the context.** The SessionStart text is at most `hook.context_budget` characters (default 6,000), whatever the
  number of machines and sessions. What does not fit is summarised as counts and the command that lists it. The rules for calling
  RSAP are never cut.
- P41-R2. **Most useful first.** Machines that are up come before the others; sessions of this project directory, then those with an
  alias, then the rest by last activity.
- P41-R3. **Shorter replies.** A spawn reply states each fact once. Its fixed text is at least 25% shorter than at the fork point, and
  still starts with `[DO NOT BE ALARMED]` and says why.
- P41-R4. **Fast start.** The SessionStart hook, run as Claude Code runs it, answers in under 50 ms p95 with 10,000 sessions known, and in
  under 300 ms with a clear one-line text when the daemon is down or hangs.
- P41-R5. **Other tools pay nothing.** A PreToolUse call that is not RSAP's is let through in under 5 ms p99 at the daemon.
- P41-R6. **Visible.** `rsap doctor` prints the size of the context and the time of the hook, and warns above the limits.

## Interfaces

Config `[hook] context_budget`. `rsap doctor` lines.

## Acceptance criteria

- Golden files of the text for an empty mesh, 3 machines with 10 sessions, and 50 machines with 10,000 sessions; the last is within
  budget. Benchmarks for R4 and R5. The model still finds the right call: the existing hook tests pass, and one live run spawns.

## Risks

- A model may miss a session that was cut. The text names the count and `rsap ls`.

## Open questions

- None.
