# Recorded Claude Code formats (PRD-20 P20-R5)

Recorded from Claude Code 2.1.352 on 2026-12-18 against the test gateway, in a throwaway `HOME`:
a `claude --bg` session and an interactive session (in tmux) were each asked to
`SendMessage` to `uds:<socket>`, where a listener that never replies recorded the line.

| File | What | Used by |
|---|---|---|
| `internal/wire/testdata/golden/cross-session-{bg,fg}-2.1.352.json` | the line each session wrote to the socket | `wire` (Parse, RewriteFrom, Scan) |
| `internal/discover/testdata/golden/session-{bg,fg}-2.1.352.json` | `~/.claude/sessions/<pid>.json` of each session | `discover` (parseSessionFile, roleOf) |
| `internal/spawn/testdata/golden/agents-json-2.1.352.json` | `claude agents --json --all` with both sessions | `spawn` (fetchAgents) |
| `internal/spawn/testdata/golden/bg-stdout-2.1.352.txt` | what `claude --bg` printed | `spawn` (parseBackgrounded) |
| `internal/spawn/testdata/golden/transcript-bg-2.1.352.jsonl` | the bg session's transcript, trimmed to user, assistant and system records | `spawn` (tailer) |

Redacted: the throwaway home became `/home/user`, the listener socket a peer-socket path, the
machine hash in `pidDomain` and `config_dir_id` zeros, thinking text and signatures `redacted`.
Nothing else was edited.

The `*.golden` files next to them are what the current parsers make of each recording. A Claude
upgrade that changes a format makes a golden test fail; after checking the change, regenerate with
`go test ./internal/wire ./internal/discover ./internal/spawn -run Golden -update-golden`.

Formats seen in 2.1.352 that differ from the facts first written down in `AGENTS.md` (2.1.337 to 2.1.339):
the tag carries a third attribute `from-mode="prompting"`; the line has a top-level `config_dir_id`;
the body is wrapped in newlines; a background session file says `"kind":"bg"` while
`claude agents` says `"background"`, and `claude agents` now gives `pid` and `status` for background
sessions; `claude --bg` prints `backgrounded · <id> · <name>`.
