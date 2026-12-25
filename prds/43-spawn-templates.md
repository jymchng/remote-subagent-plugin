# PRD-43: Spawn templates

Status: scheduled (Wave 9). Builds on PRD-13, PRD-26, PRD-30, PRD-31 and PRD-34.

## Summary

With Waves 6 to 8 a spawn has some thirty flags. A team uses few combinations of them. A template gives a combination a name:
`--template reviewer` instead of model, machine, limits, worktree and an opening text in every call.

## Requirements

- P43-R1. **Definition.** `[template.<name>]` in `config.toml` sets any spawn flag by its long name, and `prompt`, a text in which `{task}`
  stands for the task of the call. An unknown flag or a bad value fails `rsap config check` with the line.
- P43-R2. **Use.** `--template <name>` in an Agent prompt, in `rsap spawn` and in the MCP tool. A flag of the call wins over the template.
- P43-R3. **Project templates.** `.rsap/templates.toml` at the root of the caller's repository works too, once the user has allowed that
  file with `rsap template trust`; a changed file has to be allowed again. It may not set `mode`, `env`, `secret-file` or
  `allow-spawn`.
- P43-R4. **The model knows.** The SessionStart text lists each template's name and description, within the budget of PRD-41.
- P43-R5. **See it.** `rsap template ls` and `rsap template show <name>` print where a template comes from and the flags it gives.

## Interfaces

Flag `--template`; CLI `rsap template ls|show|trust`; config `[template.<name>]` with `description`, `prompt` and flags.

## Acceptance criteria

- A template with a worktree, a model and an idle stop starts a session with all three on another machine.
- A project file that nobody allowed is refused with the command to allow it; one with `mode` is refused always.

## Risks

- A cloned repository could steer spawns through its file. R3 answers it with trust per content and the forbidden flags.

## Open questions

- None.
