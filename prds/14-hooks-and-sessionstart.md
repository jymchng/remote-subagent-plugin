# PRD-14: Hooks and SessionStart context

## Summary

Claude Code reaches RSAP through two hooks, delivered as **`http`-type hooks** to the
local daemon (D12): `SessionStart` (teaches the model what exists) and `PreToolUse` on
`Agent|Task` (intercepts `RemoteClaudeSession` and `LocalClaudeSession`). The PreToolUse
hook answers the call itself and always denies it, as today (REQUIREMENTS.md #6–7).

## Motivation

A command hook starts a process per tool call. An HTTP hook to an always-on Go daemon
has no process start, so the p99 < 5 ms target (D21) is reachable.

## Requirements

- P14-R1. `hooks/hooks.json` declares `{"type":"http","url":"http://127.0.0.1:<port>/v2/hook/<event>"}`
  for `SessionStart` and `PreToolUse` (matcher `Agent|Task`). The port is fixed per user
  (default 47318, from `RSAP_HOOK_PORT`, written to `~/.rsap/hook.port`). The plugin
  installer writes the final URL.
- P14-R2. **Verify support first (D12 open item).** Implementation starts with a spike:
  confirm the installed Claude Code supports `type: "http"` hooks for both events and what
  it does when the endpoint is down. Findings are recorded in this PRD. If unsupported:
  fall back to a `command` hook that is the same Go binary in `rsap hook` mode talking to
  the daemon over UDS (a ~5 ms Go start, no Python). The fallback is selected at install
  time by `rsap doctor --hooks`, never silently at runtime.
- P14-R2a. **Spike result (W0, Claude Code 2.1.339, `claude -p`, gateway `localhost:4000`).**
  Evidence: `spikes/httphook/` and `prds/WAVE0.md`. Supersedes P14-R1 for SessionStart.
  - **PreToolUse `type:"http"` works.** Claude POSTs the hook JSON
    (`session_id`, `transcript_path`, `cwd`, `permission_mode`, `hook_event_name`,
    `tool_name`, `tool_input{description,prompt,subagent_type}`, `tool_use_id`) with
    `Content-Type: application/json`. The `Authorization: Bearer $VAR` header is
    interpolated from the environment when the variable is listed in `allowedEnvVars`.
    A `deny` reply surfaces to the model as
    `PreToolUse:Agent hook error: <permissionDecisionReason>`.
  - **SessionStart `type:"http"` does not run, by design.** In the same hook group a
    `command` SessionStart hook fired and the `http` one received zero requests. The hooks
    docs (code.claude.com/docs/en/hooks) explain why: for SessionStart, "Only `type:
    "command"` and `type: "mcp_tool"` hooks are supported", and `Setup` is command-only.
    So SessionStart is `rsap hook sessionstart`, the Go binary talking to the daemon over
    the admin UDS (the fallback in P14-R2, mandatory for this event). Claude printed no
    error for the ignored http hook, so `rsap doctor --hooks` must lint our own
    `hooks.json` for it. Tested in `-p` mode only.
  - **SessionStart contract** (docs plus capture): input is `session_id`,
    `transcript_path`, `cwd`, `hook_event_name`, `source` (`startup|resume|clear|compact|fork`)
    and, when Claude sends them, `model`, `agent_type`, `session_title`. Output is
    `hookSpecificOutput{hookEventName:"SessionStart", additionalContext}`; other output
    fields: `initialUserMessage`, `sessionTitle`, `watchPaths`, `reloadSkills`. Because
    SessionStart fires again on `resume`, `clear` and `compact`, the context must be
    cheap to rebuild and idempotent.
  - **Captured payloads** for 12 event/tool combinations are in
    `spikes/hookcapture/captured/`. Facts that change the design:
    - `PreToolUse` carries **no `agent_id`** for a top-level call, but the docs say
      `agent_id`/`agent_type` appear when the hook fires inside a subagent. A `deny` from
      our hook therefore works for calls made by subagents too, which P12/P13 must expect.
    - `PostToolUse` for a *real* Agent call returns
      `tool_response{status:"async_launched", agentId, outputFile, …}`. The Agent tool
      launches subagents **asynchronously**, so a hook can pair `PreToolUse` and `PostToolUse`
      by `tool_use_id`. Our denied call produces `PostToolUseFailure` with `error`, not
      `PostToolUse`.
    - `SubagentStart` / `SubagentStop` exist (`agent_id`, `agent_type`,
      `last_assistant_message`). They never fire for our denied calls, since no subagent
      starts.
    - An unknown `subagent_type` fails with
      `Agent type 'X' not found. Available agents: claude, Explore, general-purpose…`
      when no hook intercepts it. The PreToolUse hook is the only thing that makes
      `RemoteClaudeSession` callable, so a daemon that is down gives the model that error
      (and P14-R5's "proceeds normally" is then an error, not a plain subagent). PRD-14
      README text and SessionStart context must say so.
    - `tool_input` for Agent in the plain capture was `{description, prompt, subagent_type}`,
      but that only shows what the model chose to send. **Corrected by the follow-up spike
      (`spikes/toolinput/`)**: the Agent tool also accepts `name`, `mode` and `model`
      (and `run_in_background`, `effort`, `isolation`); it does **not** accept `machine`.
  - **Extra Agent fields (W0 spike, 5 runs).**
    - A SessionStart `additionalContext` that tells the model to add fields works: the
      model emitted `machine`, `name`, `mode` and `model` as top-level arguments.
    - Claude Code **strips fields it does not know before PreToolUse runs.** The hook
      received `description, mode, model, name, prompt, subagent_type`, never `machine`.
    - `name` and `mode` are accepted and reach the hook, though the model describes the
      tool without them. They map directly onto D18 (`--name` is the alias) and D17
      (`--mode` is the permission mode).
    - `model` is an **enum**: `sonnet|opus|haiku|fable`. A full id such as
      `claude-sonnet-5-5` fails validation **before** the hook runs, and the model retries
      with an alias. The hook never sees a full id here, so a full model id must travel
      in the prompt flag block (P14-R7), and the native `model` alias is the fallback.
    - **`updatedInput` works** (`permissionDecision:"allow"` plus `updatedInput`): the call
      ran as the rewritten input and PostToolUse saw it. It is subject to the same
      stripping, so it can rewrite `name`, `mode`, `model`, `prompt`, `description`,
      `subagent_type`, but cannot add `machine`.
    - Consequence for RSAP: our hook still answers with `deny` and never needs
      `updatedInput`. It could be used to **normalise** a call (for example strip the flag
      block out of `prompt`), but that is not needed while the reply is a denial.
  - **P14-R7a. Field mapping (supersedes the all-in-prompt grammar of P14-R7).**
    Use the native fields where Claude Code keeps them, and the prompt flag block only
    for the rest:

    | Option | Carried in | Notes |
    |---|---|---|
    | alias (D18) | native `name` | validated by the hook, `alias_taken` on collision |
    | permission mode (D17) | native `mode` | default from payload `permission_mode` |
    | model | prompt flag `--model <full id>`, else native `model` alias | native is enum-limited |
    | machine (D16) | prompt flag `--machine`, or `description` `"<machine>: <title>"` | not a native field |
    | cwd, wait, min-ram, min-disk, tag, exclude, agent | prompt flag block | |

    The SessionStart context teaches exactly this table. It is the model's choice whether
    to obey it, so the hook must tolerate a missing `name` or `mode` and apply the D16-D19
    defaults. Untested: `subagent_type: "RemoteClaudeSession:<machine>"` as a carrier for
    the machine (the earlier code already split on `:`), and whether a model reliably emits `name`
    when the context says to.
    - `permission_mode` is in the PreToolUse payload (`default`, `acceptEdits`, …) and can
      seed the default for `--mode`.
  - **Events not triggered in the capture run**: `PermissionRequest`, `PermissionDenied`,
    `StopFailure`, `Notification`, `PreCompact`, `CwdChanged`, `TaskCreated`,
    `TaskCompleted`. Their payloads are not recorded.
  - **Hook events worth using beyond the two in D12** (docs list 34 events): `SessionEnd`
    (deregister a foreground session, PRD-10 P10-R7), `Stop` (turn finished, carries
    `last_assistant_message`, a cheap idle signal for foreground sessions), `UserPromptSubmit`
    (could inject pending cross-session notices). Not adopted here. Raise in review.
  - **Daemon down is safe for other tools.** With the endpoint refused, an ordinary
    `Agent(subagent_type="general-purpose")` call still ran and returned its result.
    For our own types the call fails as "type not found" (see capture notes above).
  - Root cannot use `--permission-mode bypassPermissions`. The hook fires without it.
- P14-R3. **Loopback only, authenticated.** The hook listener binds `127.0.0.1` only. Each
  request carries `Authorization: Bearer <token>` read from `~/.rsap/hook.token` (0600,
  random 256-bit), set in the hook's `headers` (with env interpolation if supported).
  Requests without it get 401. The listener refuses `Host` headers other than
  `127.0.0.1:<port>`/`localhost:<port>` (DNS-rebinding defence).
- P14-R4. **Do nothing when not ours.** Any tool call whose `subagent_type` is not one of
  ours returns `{}` (HTTP 200) so Claude proceeds untouched. A machine without
  `~/.rsap/local.json`/mesh config returns `{}` for everything. A session with
  `RSAP_DISABLE=1` returns `{}`.
- P14-R5. **Daemon down.** If the endpoint is unreachable, Claude Code's non-blocking
  hook failure lets the call through. For other subagent types that means a normal local
  subagent. For `RemoteClaudeSession` and `LocalClaudeSession` the call then fails with
  `Agent type '…' not found`, since only the hook makes those types callable (W0 capture).
  That is the safe failure, but the message does not say the daemon is down. `rsap status`
  and the README troubleshooting section must name this symptom, and `rsap up` should be
  the fix. A service file (PRD-16 P16-R7) keeps the daemon up across reboots.
- P14-R6a. **Error replies (W1).** A failed spawn is denied with a reason starting
  `[RSAP ERROR <code>]`, not `[DO NOT BE ALARMED]`, so the model can tell a failure from a
  success. `[DO NOT BE ALARMED]` (REQUIREMENTS.md #7) is kept for successful replies. The
  default permission mode is `auto`, except that a caller in `plan` mode keeps `plan`, so a
  background session does not escape a read-only request. `Matches` also requires
  `hook_event_name` to be `PreToolUse` (or empty), so a `PostToolUseFailure` for our subagent
  type is never answered. `/v2/hook/sessionstart` returns 404.
- P14-R6. **PreToolUse decision.** For our types the response is
  `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny",
  "permissionDecisionReason":"[DO NOT BE ALARMED] …"}}`. The reason explains why an error
  is unavoidable (no local subagent runs) and then carries the result.
- P14-R7. **Flag grammar.** In the Agent call's `prompt`, a leading block of lines
  beginning `--` are RSAP flags, then a blank line or the first non-flag line begins the
  task text:
  ```
  --machine auto --name builder --model claude-sonnet-5-5 --mode auto --agent Explore
  Build a FastAPI URL shortener …
  ```
  Flags: `--machine`, `--name`, `--model`, `--mode`, `--agent`, `--cwd`, `--wait`,
  `--min-ram`, `--min-disk`, `--tag`, `--exclude`. Flags can also be given in the
  `description` field. Unknown flags are an error that lists the valid ones. The legacy
  `model:… agent:…` syntax still works for one release.
- P14-R8. **SessionStart context** (`additionalContext`) is short (≤ 1,500 tokens) and
  contains: the two subagent types and when to use each; the flag list with defaults;
  the live machine table (name, RAM, disk, load, tags, RTT); the list of live named
  sessions with `uds:` addresses; how to message any entity (`SendMessage(to="uds:…")`,
  alias paths, reply to `from`); that sessions keep running when their machine leaves
  (messages queue); and the caller's own `uds:` address and alias.
- P14-R9. **Registers the caller.** SessionStart also tells the daemon the session's
  `session_id`, `cwd` and transcript path, so the daemon can attach the right entity
  and give it an alias (PRD-10, which works even without this).
- P14-R10. **Context refresh.** The machine table in SessionStart is a snapshot. Replies
  to spawn calls include a fresh one-line machine summary. The model can ask for the full
  table by sending any message to `uds:~/.rsap/peers/@rsap.sock` (the `@rsap`
  pseudo-entity), which replies with the table as a cross-session message.
- P14-R11. **Latency.** PreToolUse handling of a non-matching call p99 < 5 ms end to end.
  Matching calls hold the connection open for the spawn (up to the hook `timeout`,
  1,800 s).
- P14-R12. **Concurrency.** The handler is stateless per request. Hundreds of simultaneous
  hook calls are fine (goroutine per request, bounded by `max_inflight_hooks`).
- P14-R13. **Other matchers untouched.** No hooks on other tools. `SendMessage` is **not**
  intercepted: it works through the peer sockets (PRD-03, PRD-08).

## Design

- `internal/hook` serves `POST /v2/hook/sessionstart` and `/v2/hook/pretooluse` with
  `net/http` (`http.Server` with tuned timeouts, HTTP/1.1 keep-alive). Handlers decode
  with a pooled decoder, do the minimal work, and call into `spawn`/`registry`.
- The plugin `hooks.json` is generated by `rsap install-plugin` so the port and token
  reference are correct.

## Interfaces

HTTP: `POST /v2/hook/sessionstart`, `POST /v2/hook/pretooluse`, `GET /v2/healthz`.
CLI: `rsap doctor --hooks`, `rsap hook <event>` (fallback command mode).

## Acceptance criteria

- Non-matching Agent call: `{}` in < 5 ms p99 under 1,000 req/s.
- `RemoteClaudeSession` and `LocalClaudeSession` calls produce the `[DO NOT BE ALARMED]`
  reply with correct fields (golden tests).
- Request without bearer token or with a foreign `Host` is rejected.
- With the daemon stopped, a normal Agent call still runs.
- The TUI shows `RemoteClaudeSession(...)` and `LocalClaudeSession(...)`
  (screenshot in `evidences/`).

## Risks

- HTTP hook support and failure semantics differ by Claude Code version (P14-R2).
- A fixed loopback port can clash. The port is configurable and checked by `rsap up`.
- Any local process can reach the loopback port, which is why the bearer token exists.

## Open questions

- None. `@rsap` is in v2 by D25.
