# PRD-24: Turn results, waiting and idle notifications

Status: built (2026-12-22) with PRD-36, except R1's history, R2 and R6; see "As built". Builds on PRD-11 (turn tracking),
PRD-12/13 (spawn reply) and PRD-23.

## Summary

A spawn waits up to `--wait` seconds (default 20) for the session's first reply; after that the caller learns
nothing unless the session decides to `SendMessage` back. This PRD makes results first-class: the daemon
watches every session it owns for finished turns, can push the final answer to the parent automatically,
answers "is it done, and what did it say?" on demand, and lets a caller block until a session (or a set of
sessions) goes idle. It also makes RSAP peer sockets support the idle subscription Claude Code tries to set up.

## Motivation

- Long tasks outlive `--wait`. Today the parent must remember to ask, or trust the child to report. When the
  child forgets, or its reply is lost (the 2.3.0 auto-mode bug), the work is invisible.
- The Wave 5 run saw Claude Code report that it cannot set up an "idle subscription" for an RSAP peer socket, so a
  parent is never told when a child goes idle, although it is for a plain local `--bg` session.
- Fan-out needs fan-in: "start five reviewers, then summarise when all are done" has no primitive.

## Requirements

- P24-R1. **Turn watcher.** The owner daemon follows the transcript of every session it owns (inotify on
  Linux, polling elsewhere) and records, per turn: start, end (`turn_duration` record, P11-R5), the last
  assistant text, tool-error count and token usage when present. Kept for the last `results.keep_turns`
  (default 20) turns per session.
- P24-R2. **State in the registry.** Each entity carries `turn_state` (`busy`, `idle`, `stopped`, `failed`) and
  `turns_done`, gossiped like status (PRD-07), so every machine can answer without asking the owner.
- P24-R3. **Notify on finish.** Spawn flag `--notify <off|final|every>` (default `final` for spawns that
  returned before their first turn ended, `off` otherwise). With `final`, when the session goes idle the daemon
  sends its parent one message from `uds:~/.rsap/peers/@rsap.sock`: `[rsap] builder (box2/ab12cd34) finished turn
  3 in 4m12s:` and the last assistant text (cut at 4 KiB, with the command that prints the rest). `every` sends
  one per turn. It goes through the paced inbox (PRD-23).
- P24-R4. **Result on demand.** `rsap result <addr> [--turn N] [--full] [--json]` prints the last (or Nth) turn's
  answer. The control command `@<alias> /result` does the same from inside Claude (PRD-14 control path).
- P24-R5. **Wait.** `rsap wait <addr>... [--all|--any] [--timeout D]` blocks until the sessions are idle (exit 0),
  the timeout passes (exit 8, P16-R5) or one fails (exit 1, naming it), and prints each result. From the model: an Agent call
  with `--wait-for <alias,alias>` and no task text waits inside the hook (bounded by `MaxWait`, P14-R11) and
  returns the results in the deny reason.
- P24-R6. **Idle subscription.** A spike first captures what Claude Code writes to a messaging socket to subscribe
  to idle events of a local `--bg` session (Claude Code 2.1.352), and what it expects back. If the protocol is a
  line exchange over the socket, peer sockets implement it by translating R2 state changes into the expected
  event, without ever writing a reply line to ordinary messages (the AGENTS.md rule stays). If it needs a reply
  line, the spike result is recorded and R6 is dropped; R3 covers the need.
- P24-R7. **Failure surface.** A session whose process exits without a final `turn_duration`, or whose last turn
  ended with a model error, is `failed`; `--notify` reports it with the error text.

## Design

- `internal/spawn/transcript.go` already parses `turn_duration` and the last assistant text for the first reply;
  it becomes a long-lived `turnwatch` package with one watcher per owned session, sharing one inotify instance.
- Results live in memory and in a small pebble keyspace next to the spool, so `rsap result` works after a daemon
  restart.
- Notifications ride the existing router as a control-origin message, so they are spooled, ordered and deduped
  like any other line.

## Interfaces

- Flags: `--notify`, `--wait-for`. CLI: `rsap result`, `rsap wait`. Control: `@x /result`.
- `rsap ls` gains `TURN` and `LAST` columns; `rsap status --json` schema version 2 adds `turn_state`.

## Acceptance criteria

- A Remote session given a 2-minute task with `--wait 0`: the parent's transcript receives the `[rsap] … finished`
  message with the session's final text, without the task asking the session to report.
- `rsap wait a b c --all` returns when the last of three sessions finishes, and prints three results.
- Killing a session mid-turn makes it `failed` and notifies the parent.
- The idle-subscription spike result is written to `prds/` either way.

## As built

- **R3** `--notify auto|every|off`, `auto` by default. The machine of the session decides: `auto` tells the parent at the end
  of the first turn, unless the reply to the spawn had the answer. The message comes from the session's own address, so the
  parent can answer it, and a parent on an older rsap receives it (`@rsap` as a sender is not accepted across the mesh).
  What is still to be told is kept in `RSAP_HOME/notify.json`. Stopping the session, or its parent on the same machine, ends it.
- **R4** `rsap result <addr> [--turn N] [--json]` and `@<alias> /result`. There is no `--full`: the answer is always whole.
- **R5** `rsap wait <addr>... [--any] [--timeout D] [--json]`; from Claude the prompt `/wait [any] [SECONDS] <alias>...`
  instead of `--wait-for`. A session that has stopped to ask something ends the wait with exit code 9.
- A request to another machine is the RPC kind `result`. The owner holds it for up to 15 s and the caller asks again.
- **Not built:** R1's record of the last 20 turns with durations and token counts (the transcript has every turn already), R2's
  `turn_state` in the registry (it would change frames that older versions sign and verify), and R6.

## Risks

- Transcript layout is undocumented (pinned and checked by `rsap doctor --wire`, as PRD-10 does).
- A chatty `--notify every` session could flood its parent; pacing (PRD-23) bounds the rate.

## Open questions

- Default for `--notify`: proposed `final` when the spawn returned early, because that is the case where the parent
  would otherwise hear nothing.
