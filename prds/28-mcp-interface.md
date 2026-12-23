# PRD-28: MCP interface to the mesh

Status: built in 2.10.0 (2026-12-23). Complements PRD-14; does not replace the Agent-hook path.

## Summary

The model reaches RSAP through two channels today: the PreToolUse hook on `Agent` (spawns, `/list`,
`/machines`, `@x /kill`), which always answers by denying the call (`[DO NOT BE ALARMED]`), and `SendMessage`.
Everything else (results, waiting, inspection, fetching a workspace) is a CLI command the model must run in a
shell. This PRD adds an MCP server shipped with the plugin (`rsap mcp`, stdio) that exposes the read and query
operations as ordinary tools with ordinary results, and is usable by spawned sessions too.

## Motivation

- A deny-as-reply is labelled an error. It works, and the SessionStart text explains it, but every new query
  operation (PRD-24 result and wait, PRD-27 peek, PRD-25 fetch) would add another overloaded Agent prompt form.
- Spawned sessions run with `RSAP_DISABLE=1`, so they get no hooks and cannot list sessions or read results:
  they can only `SendMessage` an address someone gave them.
- MCP tools have typed parameters, so the model needs no flag grammar for them.

## Requirements

- P28-R1. **Server.** `rsap mcp` speaks MCP over stdio and talks to the local daemon over the admin socket
  (P16-R3). The plugin declares it in its MCP server configuration so it starts with each session. If the daemon
  is down, every tool returns an error result naming `rsap up`.
- P28-R2. **Spawning stays on the Agent tool.** The `RemoteClaudeSession` / `LocalClaudeSession` display
  (REQUIREMENTS.md #6) only exists for Agent calls, so the MCP server has no spawn tool in this revision.
- P28-R3. **Tools.** `mesh_machines` (inventory table), `mesh_sessions` (filterable by machine, status, parent),
  `session_result` (PRD-24 R4), `session_wait` (PRD-24 R5, bounded by the MCP call timeout, returns partial
  results with `timed_out`), `session_peek` (PRD-27 R1), `session_stop` (only sessions the caller started,
  unless `force`), `message_status` (PRD-23 R6), `workspace_fetch` (PRD-25 R4). Each has a JSON schema and returns
  structured content plus a short text.
- P28-R4. **Available to spawned sessions.** The MCP server runs in spawned sessions too (it is not a hook, so
  `RSAP_DISABLE=1` does not silence it), giving them discovery and results. Spawning from them stays disabled
  (D24) unless PRD-29 is adopted.
- P28-R5. **Caller identity.** Each call carries the session id from the MCP client environment where Claude Code
  provides it; otherwise the server resolves the caller by its parent pid against `~/.claude/sessions/<pid>.json`
  (as discovery does, PRD-10). `session_stop` refuses when the caller cannot be identified.
- P28-R6. **Small context cost.** Tool descriptions total under 600 tokens; SessionStart mentions the tools in one
  line instead of listing them.
- P28-R7. **Off switch.** `mcp.enabled = false` in config (or `RSAP_MCP=0`) makes `rsap mcp` exit at once, so
  Claude Code shows the server as failed and offers no tools.

## Design

- A minimal MCP implementation in `internal/mcp` on the standard library (JSON-RPC 2.0 over stdio; `initialize`,
  `tools/list`, `tools/call`). No third-party MCP SDK, in line with the dependency rule.
- Every tool maps to an existing or PRD-23..27 admin operation, so the MCP server holds no state.

## Interfaces

- Plugin: an MCP server entry running `bin/rsap mcp`. CLI: `rsap mcp`. Config: `[mcp] enabled`.

## Acceptance criteria

- In a real session (Claude Code in the tested range), the model calls `mesh_sessions` and gets a non-error tool
  result listing the sessions `rsap ls` shows.
- A spawned Remote session calls `session_result` on a sibling and gets the sibling's last answer.
- With the daemon down, tools return an error result naming `rsap up`, and the session keeps working.
- Golden tests of `tools/list` keep the description budget.

## Risks

- MCP server start-up adds a process per session; `rsap mcp` must start in under 20 ms (P16-R11 budget) and idle
  at zero CPU.
- How Claude Code passes session identity to stdio MCP servers is not documented; R5's pid fallback covers it.

## Open questions

- Whether to move `/list` and `/machines` from the Agent control path to MCP only. Proposed: keep both for one
  release, then measure which the model uses.

## As built

- `internal/mcp` (protocol and tools) and `internal/cli/mcp.go`. The entry is `mcpServers` in `.claude-plugin/plugin.json`, not
  a `.mcp.json` file, which Claude Code would also read as the project's own in a checkout.
- The caller is found by the parent pid first (it stays right after `/clear`), then by `CLAUDE_CODE_SESSION_ID`.
- `session_wait` waits 60 seconds by default and 300 at most, then says `timed_out`. A cancelled call is not answered.
- `/list` and `/machines` stay as they are (open question above).
- Live: sessions started by RSAP called the tools with Claude Code 2.1.356, on one machine and from a Codespace.
