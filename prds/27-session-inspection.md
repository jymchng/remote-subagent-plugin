# PRD-27: Session inspection: progress, transcript and attach

Status: R1 (`rsap peek`, `@x /peek`) built in 2.10.1 (2026-12-23); `rsap attach` for local sessions in 2.11.0; the rest scheduled (Wave 7). Builds on PRD-24 (turn watcher) and PRD-18 (observability).

## Summary

A session on another machine is a black box: `rsap ls` shows busy or idle, and the only way to see what it is
doing is to log in there and run `claude agents` or read `~/.claude/projects/…`. This PRD lets an operator and
a model look inside any session in the mesh from anywhere: a progress summary, the recent transcript, a live
follow, and an interactive attach.

## Motivation

- A parent waiting on a long task cannot tell "making progress" from "stuck on a permission prompt" or "looping".
- Debugging a failed remote session today needs a shell on that machine.
- `rsap tail` shows messages between sessions, not what happens inside one.

## Requirements

- P27-R1. **Progress.** `rsap peek <addr>` prints, from the owner's turn watcher: current turn number and
  duration, the last 5 tool calls (tool name, a one-line summary of the input, ok/error), the last assistant
  text (first 500 characters), token usage of the turn when present. `--json` for scripts. The control command
  `@<alias> /peek` returns the same text to a model.
- P27-R2. **Transcript.** `rsap log <addr> [-n N] [--turn N] [--raw]` prints the transcript records of the session
  rendered as plain text (user, assistant, tool use, tool result cut to 20 lines); `--raw` prints the JSONL
  records unchanged.
- P27-R3. **Follow.** `rsap log -f <addr>` streams new records as they are written, over the link (the owner
  pushes; at most one stream per (viewer, session)).
- P27-R4. **Attach.** `rsap attach <addr>` opens the session interactively on the owner machine through Claude
  Code's own attach path for background sessions, with the terminal carried over the mesh (a PTY stream on the
  bulk class). Detaching leaves the session running. If Claude Code offers no attach for `--bg` sessions in the
  tested range, R4 is replaced by a documented `ssh`-free fallback: stop, resume in the foreground on the owner
  inside a PTY, and background it again on detach (a spike decides which; both keep the session id).
- P27-R5. **Redaction.** Output passes through the existing log redaction (PRD-18: tokens, keys); `--raw` is
  refused for a session whose owner sets `inspect.raw = false`.
- P27-R6. **Stuck detection.** The turn watcher flags a session `stuck` when a turn has written no record for
  `inspect.stuck_after` (default 10 min) while its process is alive; `rsap ls` shows it and, with `--notify`
  (PRD-24), the parent is told once.
- P27-R7. **Bounded cost.** A peek reads at most the last 1 MiB of the transcript; follow streams are capped at
  `inspect.max_streams` per daemon (default 32).

## Design

- Reading the transcript is local to the owner; other machines ask with a new RPC `Inspect{entity, what, n}`.
- Tool-call summaries come from the `tool_use` records' `name` and the first scalar field of `input`.

## Interfaces

- CLI: `rsap peek`, `rsap log [-f]`, `rsap attach`. Control: `@x /peek`, `@x /log N`.
- Config: `[inspect] raw`, `stuck_after`, `max_streams`.

## Acceptance criteria

- From machine A, `rsap peek` of a busy session on B shows its latest tool call within 2 s of the call.
- `rsap log -f` follows a session through three turns without gaps or repeats (compared with the file on B).
- A session waiting on a tool that sleeps 15 minutes is flagged `stuck` after 10.
- `@<alias> /peek` from a foreground session returns the progress text as a `[DO NOT BE ALARMED]` reply.

## Risks

- The attach path depends on undocumented Claude Code behaviour; the spike result decides scope.
- Transcripts can be large and contain secrets the session read; redaction is best effort, and every inspection
  is written to the audit trail.

## Open questions

- None beyond the attach spike.
