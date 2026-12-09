# PRD-10: Session discovery

## Summary

The daemon finds every live Claude Code session on its machine by scanning
`~/.claude/sessions/*.json` (D20) and registers each one in the mesh registry, so
foreground sessions that RSAP did not spawn can be messaged and can message others
(D7: foreground ↔ foreground).

## Motivation

Only sessions RSAP spawned are known today. Interactive terminals, and sessions started
before the plugin was loaded, are invisible.

## Requirements

- P10-R1. **Scan.** The daemon watches `~/.claude/sessions/` (fsnotify, with a 5 s full
  rescan as a safety net). For each `<pid>.json` it reads `sessionId`, `pid`,
  `messagingSocketPath`, `status`, `name`, `cwd`, `kind` (fg/bg) and `startedAt`.
  Unknown fields are ignored.
- P10-R2. **Liveness.** An entry counts as live only if the pid exists, belongs to a
  `claude` process (checked via `/proc/<pid>/exe` or `ps`), its start time matches, and its
  messaging socket accepts a connection (a connect probe, no bytes written). Stale
  files from crashed sessions are ignored, never deleted by RSAP.
- P10-R3. **Register.** Live sessions become registry entities (PRD-07) owned by this
  machine, role `fg` or `bg`. Entity short id: the 8-hex `claude --bg` id for bg
  sessions, first 8 hex of the session UUID otherwise.
- P10-R4. **Plugin-independent.** Discovery does not need RSAP's hooks to be loaded in the
  session. If the hooks are present, SessionStart adds the alias and parent hint (PRD-14),
  but an entity exists either way.
- P10-R5. **Alias for discovered sessions.** An auto alias `<machine>-<cwd-basename>-<4hex>`
  is assigned, unique mesh-wide. The user or model can change it with `rsap alias set`.
  Sessions that carry a Claude `--name` use it as the *display* name, not as the alias,
  unless it is a valid, free alias and was set by RSAP.
- P10-R6. **Spawn reconciliation.** Sessions spawned by RSAP (PRD-11) are recognised by the
  `[REMOTE]`/`[LOCAL]` name prefix and the spawn record, and the two views are merged
  into one entity.
- P10-R7. **Removal.** A session that is no longer live is marked `stopped` (if it is a
  bg session that can be resumed) or removed after a 30 s grace (if a fg session ended).
- P10-R8. **Version guard.** On start the daemon runs `claude --version` and compares it with
  the tested range in the binary. Outside the range it logs a warning and keeps scanning
  (fail soft). `rsap doctor` explains how to verify.
- P10-R9. **Cost.** The scan of 1,000 session files completes in < 50 ms and an idle daemon
  uses < 1% of one core for discovery. **W1 result:** met only for a poll where nothing changed
  and no liveness probe runs (36 to 46 ms). A cold first scan of 1,000 files took 0.5 to 1.1 s
  (read, parse, probe, and 1,000 registry writes), on a host at load average ~51. Accepted: the
  cold scan happens once at daemon start. Restated target: warm poll < 50 ms, cold scan < 2 s.
- P10-R9a. **Polling, not fsnotify (W1).** The standard library has no fsnotify, so the scanner
  polls every 1 s with a full directory read. Full liveness checks (`/proc` start time, process
  identity, connect probe) run per file every 5 s, staggered by pid, with the cached verdict in
  between. A dead process is noticed within 5 s. Darwin has no `/proc`, so the start-time and
  "is claude" checks are skipped there. Adding fsnotify (a dependency) is an option if polling
  proves too slow.
- P10-R10. **Privacy.** Only the fields in P10-R1 leave the machine. Transcripts, prompts
  and file contents are never read or replicated.
- P10-R11. **Opt-out.** `discover.enabled=false`, or `discover.exclude_cwd` globs, hide
  sessions from the mesh.

## Design

- `discover.Scanner` emits `Event{Add|Update|Remove, Session}`. The registry writer
  consumes them. A small `Prober` pool does connect-probes concurrently with a 200 ms
  timeout per socket.
- Process identity is `(pid, start_time)` to avoid pid reuse mistakes.

## Interfaces

Reads `~/.claude/sessions/*.json` (Claude Code 2.1.x layout, pinned in
`internal/discover/golden/`). CLI: `rsap ls --discovered`.

## Acceptance criteria

- Start an unrelated interactive `claude` (no plugin): within 2 s it appears in
  `rsap ls` on every machine, and a message sent to it arrives.
- Kill that session: it is removed within 35 s.
- A `<pid>.json` that names a dead pid or a reused pid is ignored.
- Golden-file tests against recorded session JSONs from the supported Claude versions.

## Risks

- The file layout is internal to Claude Code and may change. Mitigated by the version
  guard, golden tests and fail-soft behaviour (discovery degrades, spawning and routing for
  known sessions keep working).
- Messaging a foreground session mid-keystroke is a UX concern for the user, and is out of
  scope (D15).

## Open questions

- Whether the daemon should also watch `claude agents --json` for bg state, or rely on the
  session files alone. PRD-11 uses `claude agents` only for spawn bookkeeping.
