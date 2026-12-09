# Golden files for Claude Code formats

A Claude upgrade that changes a format must fail a test here, not in production
(PRD-20 P20-R5, PRD-10 P10-R8).

**Provenance matters.** Each file is marked `recorded` (captured from a real Claude Code
process) or `synthetic` (written by hand from `rsap/wire.py` comments and `AGENTS.md`).
A synthetic file proves nothing about Claude until it is replaced by a recorded one.

| File | Provenance | Claude version | Used by |
|---|---|---|---|
| `session-interactive-2.1.336.json` | **recorded** from a live interactive session's `~/.claude/sessions/<pid>.json` | 2.1.336 | discovery (PRD-10) |
| `../../router/golden/cross-session-line.json` | **synthetic** (shape from `rsap/wire.py`) | n/a | router (PRD-08) |
| `../../spawn/golden/agents-json.json` | **synthetic** (field names from `AGENTS.md`, values invented) | n/a | spawner (PRD-11) |
| `../../spawn/golden/turn-duration.jsonl` | **synthetic** (record shape from `AGENTS.md`) | n/a | spawner (PRD-11) |

Fields discovery relies on: `pid`, `sessionId`, `cwd`, `startedAt`, `procStart`, `kind`,
`messagingSocketPath`, `name`, `status`, `version`. Unknown fields must be ignored.

Observed `kind` value: `interactive`. Values for background sessions are not yet recorded.
Interactive sessions also have a `<pid>.<64 hex>.key` file next to the JSON, which RSAP
must never read or copy.

Wave 0 is not complete for this item until the three synthetic files are replaced by
recordings (tracked in `prds/WAVE0.md`).
