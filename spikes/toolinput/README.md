# Spike: extra Agent fields via SessionStart, and `updatedInput`

`plugin/` has a SessionStart hook telling the model to add `machine`, `name`, `mode` and
`model` as top-level Agent arguments, and a PreToolUse hook (`TI_MODE=deny|rewrite`) that logs
`tool_input` and either denies or rewrites the call with `updatedInput`. Real `claude -p`
2.1.339 against the gateway, 5 runs.

Results (details and consequences: PRD-14 P14-R2a, `prds/WAVE0.md` section 1):

| Question | Result |
|---|---|
| Does SessionStart make the model add extra fields? | **Yes.** The transcript shows `machine`, `name`, `mode`, `model` on the model's Agent call. |
| Does the hook receive `machine`? | **No.** Claude Code strips unknown fields. The hook saw `description, mode, model, name, prompt, subagent_type`. |
| `name` and `mode`? | **Pass through.** They are accepted by the Agent tool in 2.1.339 although the model describes the schema without them. |
| `model`? | **Enum only:** `sonnet\|opus\|haiku\|fable`. `claude-sonnet-5-5` and `claude-opus-5-5` fail `InputValidationError` **before PreToolUse runs**. The model retried with an alias. |
| Does `updatedInput` work? | **Yes**, with `permissionDecision:"allow"`. The call ran as the rewritten `general-purpose` subagent. PostToolUse saw the rewritten input. |
| Can `updatedInput` add `machine`? | **No.** Same stripping. A rewritten `name` was kept. |

The model's self-reported Agent schema: `description, effort, isolation(worktree|remote),
model(enum), prompt, run_in_background, subagent_type`. It omits `name` and `mode`, yet they
survive, so the schema list the model reports is not the full validator.
