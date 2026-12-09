# PRD-12: LocalClaudeSession

## Summary

A foreground session calls the Agent tool with `subagent_type: "LocalClaudeSession"` and
the hook starts a `claude --bg` session named `[LOCAL] <alias>` on the caller's own
machine (D6, D13). The session outlives the foreground one, is visible in the local
`claude agents` hub, and can message and be messaged by any entity.

## Motivation

Claude Code's own subagents die with the foreground session and cannot talk to other
sessions. A Local session is a durable peer that other sessions can reach.

## Requirements

- P12-R1. **Trigger.** PreToolUse on `Agent|Task` with `subagent_type` equal to
  `LocalClaudeSession` (case-insensitive, also `local`). Any other type is left alone
  (PRD-14).
- P12-R2. **Flags** (D13, D17, D18, D19), written in the call's `prompt` first lines or
  `description`, in a grammar PRD-14 defines:
  `--name <alias>`, `--model <m>`, `--mode <permission-mode>`, `--agent <type>`,
  `--cwd <dir>`. All optional. There is no `--machine`: a Local session always runs on the
  caller's machine, and `--machine` on a Local call is an error naming this rule.
- P12-R3. **Defaults.** `--mode auto`, no `--model` (the machine default), no `--agent`,
  cwd = the foreground session's cwd. `--name` defaults to
  `<machine>-local-<4hex>`.
- P12-R4. **Caller identity.** The hook knows the caller's `session_id` from the hook
  payload and sets the new session's `parent` to that entity (PRD-03). The new session's
  preamble tells it the parent's alias and `uds:` address, so it can report back
  (D7: background → foreground unsolicited).
- P12-R5. **Result.** The hook's deny reason starts with `[DO NOT BE ALARMED]` (existing
  requirement #7) and then states: alias, id, label, model/agent read back, the session's
  `uds:` peer address, how to `SendMessage` it, and the first reply if the session
  answers within `first_reply_wait` (default 20 s, configurable per call with
  `--wait <s>`, 0 = return at once).
- P12-R6. **Asynchronous by default for long tasks.** The foreground is not blocked past
  `first_reply_wait`. Later results arrive as `<cross-session-message>`.
- P12-R7. **Display.** The call shows as `LocalClaudeSession(...)` in the TUI because the
  label comes from `subagent_type` (existing constraint in `AGENTS.md`).
- P12-R8. **Isolation.** `RSAP_DISABLE=1` is set for the new session's *hooks*, so it does
  not proxy its own Agent calls onward as a foreground would. A Local session that wants
  cannot spawn peers in v2 (D24). It can still message every entity.
- P12-R9. **Resource cost.** A Local spawn takes < 3 s to return the `backgrounded` result
  on an idle machine, excluding model latency.
- P12-R10. **Cleanup.** `rsap stop <alias>` and the model-facing `stop` message
  (`/stop`) end it. Sessions are never auto-killed on the foreground's exit.

## Design

Shares `spawn.Spawn` (PRD-11) with `Label=LOCAL`. The hook handler in PRD-14 only parses
the call and formats the reply.

## Interfaces

Agent tool call:
```
Agent(subagent_type="LocalClaudeSession",
      description="builder",
      prompt="--name builder --model claude-sonnet-5-5 --mode auto\nBuild X …")
```
CLI: `rsap spawn local [--name … --model … --mode … --agent … --cwd …] "<prompt>"`.

## Acceptance criteria

- The Agent call returns `[DO NOT BE ALARMED]` with alias, `uds:` address and model
  read back. `claude agents` lists `[LOCAL] builder`.
- The foreground sends a follow-up with `SendMessage` and gets a reply.
- The Local session sends a message to the foreground unprompted and it arrives.
- The Local session survives the foreground's exit and is reachable afterwards.
- `--machine x` on a Local call fails with a clear error.

## Risks

- Models may confuse Local and Remote. SessionStart context (PRD-14) states the
  difference in one line each.

## Open questions

- None. Resolved by D24: background sessions do not spawn in v2. A later PRD may add
  depth-limited recursion.
