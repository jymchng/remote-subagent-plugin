# PRD-11: Session spawner

## Summary

One component starts, stops, wakes and inspects `claude --bg` sessions on a machine. It
serves `LocalClaudeSession` (PRD-12) and `RemoteClaudeSession` (PRD-13) alike, so there
is one code path (D6). It encodes everything `AGENTS.md` records about `claude --bg`.

## Motivation

The earlier `Session` class mixed spawn, resume, transcript polling and transport. The
mesh needs it as a reusable, concurrent service with bounded resource use.

## Requirements

- P11-R1. **Spawn.** Run `claude --bg --name "[LABEL] <alias>" --permission-mode <mode>
  [--model M] [--agent A] --settings ~/.rsap/claude-settings.json "<prompt>"`, with
  `RSAP_DISABLE=1` in the environment (no onward proxying, as today). Parse
  `backgrounded · <8hex>`. `LABEL` is `LOCAL` or `REMOTE`, added by RSAP, and user input
  that already starts with a label is stripped (PRD-03).
- P11-R2. **Resolve id.** Map the 8-hex id to the full `sessionId`, `pid` and messaging
  socket via `~/.claude/sessions/*.json` (fast path, PRD-10) and fall back to
  `claude agents --json --all`. `claude agents` is cached for 2 s and shared between
  callers (single-flight), and is never called on health or ping paths. **W1 finding
  (`prds/WAVE0.md` section 6):** for background sessions `claude agents --json` entries carry
  `id, cwd, kind, startedAt, sessionId, name, state` and no `pid` or `status`, so those two
  are optional. Polling the transcript at 20 to 150 ms replaces fsnotify (not in the standard
  library). A first turn that ends with an API error counts as finished (as `rsap/remote.py`
  already does) and returns `model_rejected`. Extra stable error codes beyond the eight:
  `bad_request`, `spawn_failed`, `unknown_session`, `resume_failed`, `closed`.
- P11-R3. **Concurrency.** At most `max_concurrent_spawns` (default 4) spawns at once, queued
  fairly. A spawn that exceeds `spawn_timeout` (default 60 s) is killed and reported.
- P11-R4. **Initial prompt contract.** The first prompt is the model's task plus a preamble
  with the session's own address, the alias map, and how to reply with `SendMessage`
  (PRD-14). The preamble is short and versioned (`preamble_v`).
- P11-R5. **Turn tracking.** A turn is finished when its transcript
  (`~/.claude/projects/*/<uuid>.jsonl`) gains one more
  `{"type":"system","subtype":"turn_duration"}` record. The spawner tails the transcript
  with fsnotify (not polling) and reports `idle` to the registry.
- P11-R6. **Verification.** After spawn, read `requestedModel` and `agentSetting` back from
  the transcript and include them in the result, as required by REQUIREMENTS.md #26.
- P11-R7. **Wake.** Delivering to a stopped session (or one that cannot take a socket
  write): `claude stop <id>`, wait until the pid is gone (poll `kill -0`, up to 10 s),
  then `claude --bg --resume <full-uuid> "<msg>"` with **no other flags**. Never resume a
  running session (it makes a copy).
- P11-R8. **Stop.** `rsap stop <addr>` and the daemon on shutdown policy
  `sessions.on_daemon_exit = keep|stop` (default `keep`, since background sessions
  outlive the daemon).
- P11-R9. **Reconcile on start.** The daemon rebuilds its spawn table from the registry
  file and `~/.claude/sessions`. Sessions it finds with a `[LOCAL]`/`[REMOTE]` name are
  re-adopted. Duplicates by name are reported, never auto-killed.
- P11-R10. **Failure surface.** Every failure returns a stable error code and a short
  message the model can act on: `claude_missing`, `claude_unsupported_version`,
  `spawn_timeout`, `alias_taken`, `model_rejected`, `agent_unknown`, `not_trusted`
  (folder trust, per REQUIREMENTS.md #14), `resource_exhausted`.
- P11-R11. **Working directory.** `--cwd` is optional. Default is the caller's cwd for
  Local, and `~/rsap-work/<alias>` (created, trusted) for Remote.
- P11-R12. **Resource guard.** Refuse a spawn if free RAM < `min_free_ram` (default 512 MiB)
  or disk < `min_free_disk` (PRD-15).
- P11-R13. **No shell.** All commands are run with `exec.Command` and an argument vector.
  No string is ever passed through a shell (prompt injection into the shell is the main
  security risk of a spawner).

## Design

```
Spawn(req) -> reserve alias (PRD-07) -> resource guard -> queue
  -> exec claude --bg ... -> parse id -> resolve sessionId/pid/socket
  -> registry.Put -> transcript tail -> result{id, alias, model, agent, uds}
```

## Interfaces

Go: `spawn.Spawn(ctx, Request) (Session, error)`, `Wake(ctx, id, msg)`, `Stop(ctx, id)`.
`Request{label, alias, prompt, model, mode, agent, cwd}`.

## Acceptance criteria

- 20 concurrent spawns: all succeed or fail with a stable code, none hang. Concurrent
  count never exceeds `max_concurrent_spawns`.
- Waking a stopped session never produces a second session (assert one entry in
  `claude agents`).
- Model and agent read back equal those requested.
- A prompt with shell metacharacters, quotes and newlines arrives intact.

## Risks

- `claude --bg` behaviour changes. Covered by a canary e2e in CI against the pinned
  Claude version (PRD-20).
- A spawn storm exhausts a machine. Guarded by P11-R3 and P11-R12.

## Open questions

- Whether `claude --bg` can be given the preamble through `--append-system-prompt` for
  cleanliness. To be checked at implementation.
