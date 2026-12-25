# PRD-37: Sessions of other coding agents

Status: built (2026-12-23) for all four agents; see [As built](#as-built) for where it differs from the requirements. The findings come from the source and documentation of each agent and from
live probes on one Linux machine with onlybash 0.8.137, Codex CLI 0.180.0, OpenCode 1.19.6 and fdx 4.0 (built from
source), all with the model `gpt-6-luna`.

## Summary

RSAP can carry sessions of onlybash, Codex, OpenCode and fdx. All four can be started without a terminal, take a message from
another process, and say when a turn is done. The mesh (links, relays, queue, registry, SSH hosts) hardly changes. What
changes is the part that touches a session: about 4,100 lines in `spawn` and `discover`, plus `wire`, the hooks and the MCP server, which
know only Claude Code.

The work is one seam in RSAP, then one adapter per agent. Order: onlybash, Codex, OpenCode, fdx.

## What was measured

| | onlybash | Codex | OpenCode | fdx |
|---|---|---|---|---|
| start without a terminal | `onlybash --bg -n NAME` | `thread/start`, `turn/start` on the app-server | `POST /session` on `opencode serve` | `fdx session create --json` |
| way in | a socket per session, NDJSON | one Unix socket per user, JSON-RPC over WebSocket | HTTP with a password | a socket per session, JSON frames with a length |
| message to an idle session | starts a turn | starts a turn | starts a turn | starts a turn |
| message during a turn | read in the same turn | read in the same turn (`turn/steer`) | read in the same run | **waits until the turn ends** |
| result | returned to the sender (`"wait":true`) | `turn/completed` and the item events | `session.idle`, then the messages | `agent.completed`, then the history |
| session the user opened | yes, the daemon gives every session a socket (documented) | **yes**: a second client's turn appeared in the open terminal | only if its server is reachable: then yes, seen in the open terminal | same socket as a created one; not tested with an open terminal |
| who calls an MCP tool | not said | **said**: `thread_id` in `_meta` | not said | not said, and see below |

Other findings:

- **onlybash's `send_message` writes to any `uds:` address** and adds `reply_to`, its own socket. That is RSAP's model already. It
  expects an answer line (`{"ok":true,…}`). RSAP's peer sockets never write one to Claude Code, so they must answer
  only lines with `"op"`.
- onlybash marks messages with the same `<cross-session-message>` tag and tells the model that they are not from its user. In the probe its
  model refused to run a command that such a message asked for. Work to be done belongs in the first prompt.
- **fdx 4.0 connects to MCP servers but does not offer their tools to the model** (`tool_schema.c` has no MCP entry; the model
  said that it had no such tool). It dispatches only the PreToolUse, PostToolUse and Stop hooks, so no SessionStart.
- fdx accepted a second controller while one was connected.
- **OpenCode V2 breaks V1 integrations**: new paths (`/api/session/…`), a new plugin interface, and an explicit `delivery` of `steer` or
  `queue`. npm installed 1.19.6 while the documentation already describes V2. An adapter has to ask for the version first.
- Codex calls the app-server experimental, and its schema belongs to the version (`generate-json-schema`). `codex exec resume` works
  as a fallback without it, but cannot reach a running turn.
- Codex skips hooks that the user has not reviewed (documented), so nothing may depend on a hook there.

## Requirements

### The seam

- **P37-R1** An `agent` package with one interface; Claude Code becomes its first implementation, with no change in behaviour:
  detect (installed, version, tested range), list and watch sessions, start, deliver, state, result, stop.
  An adapter says what it can do (deliver during a turn, wake a stopped session, peek, move); a call it cannot serve
  fails with `not_supported`, naming the agent.
- **P37-R2** `Entity` gets the agent's name and the session's own ID. The short ID stays eight hex digits: for other agents
  it is a hash of their ID. The new field is empty for Claude Code. Older versions check a registry frame's signature over
  the fields they know, so a frame that names another agent fails there when it comes through a relay. This is the same
  limit as for spawn trees: upgrade every machine first.
- **P37-R3** The inventory lists every installed agent. Placement picks only machines that have the one asked for; the spawn
  request carries it. An older version would ignore the field and start Claude Code, so the caller sends such a request
  only to a machine whose inventory names the agent.

### Starting and messaging

- **P37-R4** From Claude Code: `RemoteCodexSession`, `LocalOnlybashSession` and so on, because the label of an Agent call is its
  `subagent_type`. In the CLI: `--with codex`. `--agent` is taken: it names a Claude Code agent.
- **P37-R5** Between machines a message stays the line it is today. The adapter on the receiver's machine turns it into what
  its agent takes, with the sender's peer address in the text, and into a Claude line on the way back.
- **P37-R6** The MCP server gets `session_spawn` and `session_send`. They are the way out for agents without a `SendMessage` that takes
  an address. The sender is taken from what the agent proves, never from an argument: Codex's `thread_id`, for
  onlybash its socket, for OpenCode a plugin tool that knows its session. Where none exists, the message is sent without a
  return address and says so.
- **P37-R7** One prompt text for every agent that explains the mesh, given at start as part of the first prompt. A SessionStart hook is
  used where there is one, but is not required.

### Safety

- **P37-R8** RSAP never answers another agent's permission request, although Codex, OpenCode and fdx let a connected client do
  so. The session is shown as needing input, like a Claude Code session.
- **P37-R9** A session keeps its agent's own permission mode. RSAP starts none with approvals switched off unless the user's
  configuration says so.
- **P37-R10** RSAP uses only sockets of its own user, starts `opencode serve` on loopback with a random password, and forwards
  each agent's credentials only where `--forward-settings` was asked for.

## As built

- R1: Claude Code's code was left as it is, and `spawn` sends calls for other agents to a driver (`internal/agent`, one file per agent).
  All drivers pass one contract test, against fakes in CI and against the real programs with `RSAP_LIVE_AGENTS`.
- R2: no new field. The session's own ID is `codex:<id>`, so an old version still verifies the signature of the record. It
  takes such a session for one without a socket.
- R3: a machine says that it knows of other agents at all (`any_agent`). One asked for by name then decides itself, since a program may
  have been installed a minute ago; `auto` goes by the list.
- R6: the sender is known by a key that RSAP gives to the MCP server of each session. OpenCode has one server for all sessions:
  there the caller is the session with a running call of that tool with the same input. No plugin was needed.
- R7: the text is in the first prompt; Codex, fdx and OpenCode are told to answer with `session_send`, onlybash with `send_message`.
- One Codex app-server per session, one OpenCode server per machine (it takes hundreds of MiB), onlybash's own daemon, one process per fdx session.
  They outlive the RSAP daemon, which finds them again.
- fdx since 4.0.121 offers MCP tools to its model. Its messages during a turn still wait for the end of the turn.
- OpenCode 1.19.6 with a new home can use a full CPU and stop answering after its first turn, also without RSAP. Its sessions can
  then still be stopped: RSAP ends the server. It did not happen with a home that had been used before.
- Sessions opened in a terminal: Codex 0.180 runs them on a server of its own with a socket in its home, fdx and onlybash give each a socket.
  OpenCode listens only with a port; RSAP looks its process up (`/proc`, `lsof` on macOS), and takes the sessions used since it started, because
  OpenCode does not tell which one the terminal shows.
- R10: `--forward-settings` gives an SSH host the login files of the agents it has. Hosts registered before 2.13.0 get none until they are added
  again, because the option meant less then. A login that RSAP did not write, or that changed since, is left alone.
- Since 2.13.1, after runs with a real model (fdx 4.0.146, onlybash 0.8.169): an fdx session gets its mode with `session.set_mode`, and what
  `acceptEdits` and `auto` allow as rules, because fdx leaves these two modes to the attached terminal. fdx has one writer per session, so an open
  terminal keeps messages out. onlybash queues the permission requests of a turn that a message started where only its API shows them; RSAP reads
  that list and answers nothing.
- Since 2.13.2: fdx answers for the mode itself when no terminal does (4.0.158), which allows `dontAsk`, and takes messages that name their sender
  while one is attached (4.0.157). The rules stay for older versions. onlybash 0.8.174 shows the requests above in the terminal.
- Not built, on purpose: moving (see below) and OpenCode 2, which is not what npm installs.

## Work, in order

1. **Seam** (R1 to R3). The largest step: `spawn` mixes the life of a session with Claude Code's files, and moving, results,
   peeking and waking read its transcript. The existing tests must pass unchanged.
2. **onlybash.** Smallest adapter: same tag, a socket per session, `--bg`, results in the answer. Peer sockets answer `op` lines.
3. **Codex**, with `session_spawn` and `session_send`. A WebSocket client over a Unix socket (`golang.org/x/net` has one).
4. **OpenCode**, V2 first if it is what npm installs by then, plus a small plugin for the way out.
5. **fdx.** Receiving works today. For the way out fdx should offer MCP tools to its model; a SessionStart hook and
   delivery during a turn would help. These are changes in fdx.

Each adapter gets a fake agent for CI, like `fakeclaude`, and a live script. Each is a release of its own.

`rsap move` stays Claude Code only: it carries a transcript that only the same agent can read. SSH hosts (PRD-35) work once
the probe looks for the other agents.

## Alternative: the Agent Client Protocol

ACP is one protocol for many agents, and OpenCode has `opencode acp`. It is made for an editor that owns the session it
started: it has no way to join a session the user opened. It fits as a later, generic adapter for agents without one of
their own, not as the base.

## Not tested

macOS; OpenCode V2; long queues; Codex and OpenCode on separate machines (fdx and onlybash were run between two in 2.13.1); the finished build of Codex and OpenCode with a real model
(the gateway had no quota left: a canned model answered instead).

For Codex the gateway needed a shim that drops three optional fields (`text`, `prompt_cache_key`, `service_tier`).

## Sources

[Codex app-server](https://developers.openai.com/codex/app-server) · [Codex hooks](https://developers.openai.com/codex/hooks) ·
[OpenCode server API](https://opencode.ai/docs/build/api) · [OpenCode migration from V1](https://opencode.ai/docs/migrate-v1/) ·
[onlybash control sockets](https://github.com/jymchng/onlybash/blob/main/docs/control-socket.md) ·
[fdx](https://github.com/jymchng/fdx-harness) · [ACP session setup](https://agentclientprotocol.com/protocol/v1/session-setup)
