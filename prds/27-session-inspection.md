# PRD-27: Session inspection: progress, transcript and attach

Status: built, except R4 for a session on another machine, which is refused with the `ssh` command instead (see "As built"). R1 in 2.10.1,
`rsap attach` for local sessions in 2.11.0, R2, R3 and R5 to R7 in Wave 7 (2026-12-25). Builds on PRD-24 (turn watcher) and PRD-18 (observability).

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
  refused to other machines unless the owner sets `inspect.raw = true`.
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

## As built

2026-12-25. `spawn/log.go` reads transcripts, `spawn/render.go` renders and redacts them, `daemon/inspect.go` serves and follows them,
`daemon/stuck.go` with `spawn/pulse.go` finds stuck sessions, `meshproto/inspect.go` has the types.

- **No push.** The reader asks for one part after the other (workspace request `log`) and names its place; the owner holds a request to follow for up to
  15 s until there is something new. So the owner has no queue for a slow reader, a lost answer is asked for again, and the place holds through a
  lost link, a restart of either daemon and `rsap move`. New records arrive as fast as with a push, one poll of the file later (150 ms).
- **The place** is an offset, a hash of the 1 KiB before it, and the same for the last 32 ends of records. When the hash does not fit, the file
  was replaced or cut. If it stays like that for a second, reading goes on after the last mark that fits, with a note. Records
  between that mark and the change are shown again only if the change is older than the marks.
- **Whole lines only.** A line without its newline waits, with `--raw` too.
- **Rights (R5).** As `rsap result` and `rsap peek`: every machine of the mesh, only background sessions. The owner redacts, writes the audit record
  (`inspect`, one for each reader and not for each part) and decides about `--raw`: other machines need
  `inspect.raw = true` on the owner (default `false`, so that an upgrade opens nothing), its own user, who can read the file anyway, never does. A request that came
  over a link counts as another machine's, whatever name it gives. The machine that asks writes one as well. The reader's
  `rsap` filters control characters once more, whatever the owner sent. Every line of a session's text is indented, so that it cannot look like a heading.
- **R7.** `-n` reads backwards from the end (500 MiB file: under 2 MiB read, `TestLogReadsOnlyTheEnd`). `--turn` has to count turns from the start,
  as a stream. A peek reads the last 1 MiB; the number of its turn comes from a count that the daemon keeps, and that reads the
  file once, as a stream, and afterwards only what is new. A place in `inspect.max_streams` is freed when the reader says so or its link goes
  down, and otherwise 30 s after its last request. At most 32 requests are held per daemon; readers beyond that ask once a second.
- **R6.** Looked at every 30 s at most: the session file and the size of the transcript, nothing else until a session is due. The clock is the monotonic
  one, which stands still while the machine sleeps, and counting begins when the daemon first sees the session like that. Stuck means that a
  turn is open, the process lives, and Claude Code does not say idle or waiting. The mark is not in the registry entry, for the reason given in
  PRD-26; `rsap ls` asks the owners. The parent's notice says which tool call is open and since when, and that a long command looks the same. The turn it
  was told of is in `policies.json`, so a restart does not repeat it. A parent that is stopped is not woken for it.
- **Other coding agents (PRD-37).** `rsap log` shows the tool calls and last texts that RSAP keeps of their turns; `--raw` and `-f` are refused with
  `not_supported`. Stuck detection compares those turns.
- **R4 across machines: left out, after a spike** (Claude Code 2.1.358, `claude attach` in a PTY). Carrying it would work: Ctrl-Z ends the program cleanly, and
  hanging up leaves the session running. What cannot be had is an attach to one session. The left arrow opens Claude Code's agent view:
  all background sessions of that user, starting and removing them, and answering their questions for permission. No option turns that off, and
  filtering the key would break editing a prompt. Mesh membership, which every session with a shell has, would then approve
  permission prompts, which RSAP leaves to a person (PRD-24, PRD-37 R8). SSH asks for a login on that machine, so `rsap attach` prints
  `ssh -t <host> '$SHELL -lc "rsap attach <alias>"'`, with the address the mesh knows, or the registered SSH host.
  Other machines choose that address, so only a plain host name or IP address gets into the line, and otherwise the machine's name.
- **Tests.** `spawn/log_test.go`, `daemon/inspect_test.go`, `cli/log_test.go`, `tests/inspect_e2e.sh`. With real Claude Code (2.1.358, two daemons on one host):
  `tests/w13_inspect_e2e.sh`.
