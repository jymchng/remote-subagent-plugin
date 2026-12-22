# PRD-36: What to take from T3 Code

Status: built (2026-12-22), together with most of PRD-24.

## Summary

[T3 Code](https://github.com/pingdotgg/t3code) (MIT) is an open-source control plane for coding agents. This document
compares it with RSAP, says which of its ideas RSAP takes over and which not, and why. The ideas were taken from its
public documentation; no code was copied.

## The two side by side

| | T3 Code | RSAP |
|---|---|---|
| what it is | a server with a desktop, web and mobile interface | a plugin and a daemon inside Claude Code; no interface of its own |
| agents | Claude Code, Codex, OpenCode, Grok and others | Claude Code only |
| unit of work | a thread, kept in T3's own store | an ordinary `claude --bg` session, visible in `claude agents` |
| several machines | linked environments, reached over a tunnel, the LAN, Tailscale or SSH | one mesh of equal daemons over mTLS, with a durable queue; hosts with only SSH too |
| who talks to whom | a thread and the subagents it started | any session to any other, on any machine, by `SendMessage` |
| delegation | `delegate_task`; the parent is woken when the work is done | an Agent call; **until 2.9.0 the parent heard nothing unless the session chose to report** |
| reading and waiting | `t3_thread_read`, `t3_thread_wait`, `t3 thread send --wait` | **nothing until 2.9.0** |
| parallel edits | a Git worktree per thread | **nothing until 2.9.0**: sessions in one repository shared a checkout |
| needs-input state | shown in lists, with push messages to a phone | **nothing until 2.9.0** |
| limits on delegation | a subagent never has more rights than its parent | rights, depth and number per tree (PRD-29) |

RSAP was ahead in messaging and in what survives a failure. It was behind in the loop around delegated work: start,
wait, read, be told, keep the edits apart. That loop is what this PRD takes over.

## Requirements

- P36-R1. **The parent is told** when the work it did not wait for is done: PRD-24 R3.
- P36-R2. **Read** the answer of any background session, on any machine: PRD-24 R4.
- P36-R3. **Wait** for one, all or any of several sessions, from a shell and from Claude: PRD-24 R5.
- P36-R4. **`rsap send --wait`** sends a message and prints the answer to it.
- P36-R5. **Needs input** is a state of its own, apart from done and working, with its own exit code (9).
- P36-R6. **`--worktree <base>`** gives a session a Git worktree and branch of its own. The machine that runs the session
  makes it, under `.claude/worktrees/` of the repository at `--cwd`, on a new branch `rsap/<alias>`. It inherits the
  repository's trust and never adds any. A spawn that fails removes both; stopping the session removes neither, because they
  hold its work. A machine whose rsap is too old to know the flag is refused before anything starts there.
- P36-R7. **A prompt of `-`** is read from standard input.

## Not taken

| T3 Code has | why RSAP does not take it |
|---|---|
| a graphical and a mobile interface, a browser preview, diffs and pull requests on screen | another product; RSAP's interface is Claude Code |
| other agents | RSAP rests on Claude Code's session sockets and hooks |
| a hosted relay with accounts | the mesh needs no third party; SSH and outbound-only machines cover the cases (PRD-32, PRD-35) |
| workflows and scheduled tasks | Claude Code has its own; a session of RSAP can use them |
| moving a thread to another machine | needs the files to move as well: PRD-25 |
| tools over MCP for outside agents | planned as PRD-28; the prompts `/wait` and `/result` cover Claude Code itself |
| answering a permission prompt from elsewhere | Claude Code offers no way in for a background session; RSAP reports the state, and `claude attach` answers it |

## As built

- `internal/spawn/result.go` reads the state and the answer from the transcript, on the machine of the session.
- `internal/spawn/worktree.go` makes the worktree. `internal/daemon/results.go` has the wait and the notices.
- Tests: `tests/results_e2e.sh` (two daemons, a fake claude, in CI) and `tests/w9_results_e2e.sh` (Claude Code 2.1.355
  with `gpt-6-luna`: a coordinator got the answer of a worker in a worktree without asking for it).

## Sources

- T3 Code's [repository](https://github.com/pingdotgg/t3code) and, in it, `docs/user/`: `subagents.md`, `outside-agents.md`,
  `cli.md`, `remote-access.md`, `workflows.md`, `mobile-notifications.md`
- [Release notes of T3 Code v0.1.0](https://newreleases.io/project/github/pingdotgg/t3code/release/v0.1.0)
