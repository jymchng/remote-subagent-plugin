# PRD-26: Session lifecycle policies: time limits, idle stop and clean-up

Status: scheduled (Wave 6). Builds on PRD-11 (stop, wake), PRD-24 (turn state) and PRD-25 (work dirs).

## Summary

Sessions started through RSAP run until someone stops them, and their work dirs, transcripts and registry
entries stay forever. A busy mesh piles up idle `claude` processes holding RAM, and stopped sessions crowd
`rsap ls` and the SessionStart context. This PRD adds per-session and per-machine policies: a maximum run time,
stop-when-idle, a cap on concurrent sessions, and garbage collection of what stopped sessions leave behind.

## Motivation

- Each idle `claude --bg` process holds hundreds of MiB. The resource guard (P11-R12) refuses new spawns once a
  machine is full, so forgotten sessions block new work.
- A runaway session (a loop of tool calls in auto mode) has no stop other than a human noticing.
- `~/rsap-work/` grows without bound; PRD-25 hand-offs make it grow faster.

## Requirements

- P26-R1. **`--timeout <dur>`** on a spawn: the session is stopped when it has existed this long (wall clock),
  whatever it is doing. Default none (`session.default_timeout`).
- P26-R2. **`--idle-stop <dur>`** on a spawn: the session is stopped after it has been idle (PRD-24 `turn_state`)
  this long. Default none (`session.default_idle_stop`, D35). A stopped session is still woken by a message (P11-R7),
  so idle stop frees memory without losing the session: this is the main lever.
- P26-R3. **Turn budget.** `--max-turns <n>`: after the nth finished turn, further messages are refused with a
  drop notice (`turn_budget_exhausted`, PRD-23) and the session is stopped. Default none.
- P26-R4. **Per-machine cap.** `session.max_running` (default 0, no cap; D35) bounds the
  running RSAP-started sessions on a machine. A spawn or wake beyond it first idle-stops the longest-idle session;
  if none is idle, the spawn fails with `machine_full` (auto placement then tries the next machine, PRD-13).
- P26-R5. **Clean-up.** `rsap gc [--dry-run] [--older-than 7d]` removes, for sessions stopped longer than the
  threshold: the work dir (unless kept, P25-R7), the registry entry and the alias reservation. Transcripts in
  `~/.claude/projects` are never deleted by RSAP (they are Claude Code's). The daemon runs the same clean-up daily
  with `session.gc_after` (default 0, never; D35). A work dir with changes that are in no commit or on no
  other machine is kept, and named.
- P26-R6. **Notice before stop.** A policy stop sends the parent a message (`[rsap] builder stopped: idle 2h`)
  through the paced inbox, and writes an audit record with the policy that fired.
- P26-R7. **Visibility.** `rsap ls` shows each session's remaining time and idle-stop deadline; SessionStart lists
  only running and idle sessions, as today.
- P26-R8. **Policies travel with the session.** They are stored with the entity (registry, PRD-07), so a daemon
  restart and a `rsap resume` keep them. `rsap policy set <addr> --idle-stop 30m` changes them on a live session.

## Design

- One timer wheel per daemon (shared with PRD-23's inbox wheel) holds every deadline; no goroutine per session.
- Idle stop uses the existing stop path (`claude stop`, wait for pid exit). A later message wakes the session
  through the existing `--resume` path, so the model sees no difference except latency.
- The cap in R4 counts only sessions this machine started for RSAP (`[LOCAL]`/`[REMOTE]` labels), never a user's
  foreground session.

## Interfaces

- Flags: `--timeout`, `--idle-stop`, `--max-turns`. CLI: `rsap gc`, `rsap policy set|show`.
- Config: `[session] default_timeout`, `default_idle_stop`, `max_running`, `gc_after` (reloadable).

## Acceptance criteria

- A session with `--idle-stop 1m` is stopped about a minute after its first turn ends; a message 5 minutes later
  wakes it and gets an answer.
- `--timeout 30s` on a session told to `sleep 300` stops it within 35 s and notifies the parent.
- With `max_running = 2` and two busy sessions, a third spawn fails with `machine_full`; with one of them idle, the
  third spawn succeeds and the idle one is stopped.
- `rsap gc --dry-run` lists exactly the stopped sessions older than the threshold, and `rsap gc` removes their work
  dirs and registry entries and nothing else.

## Risks

- Stopping an idle session loses its in-memory state (background shells, watchers it started). The parent notice
  says so; `--idle-stop 0` opts out.

## Open questions

- None. The defaults proposed first (2 h, 14 d, a cap by RAM) would have ended sessions and deleted files unasked (D35).
