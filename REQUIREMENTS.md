# Requirements

Every requirement given for this plugin, in the order it was given.

## Purpose and transport

1. The plugin is a **proxy**. It uses Claude Code tool hooks and a
   **UDS <-> HTTPS/TLS (TCP) <-> UDS** transport.
2. An interactive Claude session on the local machine **A** (which may itself be
   backgrounded) can **spawn a new backgrounded Claude session on a remote machine B**.
3. The foreground session on A can **communicate back and forth** with the backgrounded
   remote session on B.

## How the model uses it

4. The foreground agent **decides for itself** when to use a remote session. The hook
   activates when the agent calls the Agent tool with **`subagent_type: "remote"`**.
5. A **SessionStart hook** tells the model that this `remote` subagent type exists.
6. **No intermediate agent:** no local subagent runs. The hook answers the call itself.
7. The reply arriving as a hook/tool **error is acceptable**. It must start with
   **`[DO NOT BE ALARMED]`** and explain why the error is unavoidable.
8. The foreground agent can **choose which remote machine** to start a session on,
   based on each machine's **RAM and storage**.
9. The tool call is shown as **`RemoteClaudeSession(...)`** (renamed from
   `RemoteSession`). Claude Code labels an Agent call by its `subagent_type`, so the
   model is taught `subagent_type: "RemoteClaudeSession"`; the hook also accepts `"remote"`.

## Remote sessions

10. Remote sessions run in **auto mode** (`--permission-mode auto`) and are
    **backgrounded** (`claude --bg`).
11. Their names have a **`[REMOTE]` prefix**.
12. The remote machine's **Agents Hub** (`claude agents`) can see the `[REMOTE]`
    background sessions.

## Setup

13. There are **two bash setup scripts**: one for the local machine, one for the remote.
14. The scripts **make sure `claude` is installed** (with install instructions if it
    is not) and that the folders it runs in are **trusted**.
15. The scripts can be run via **`curl -fsSL ... | bash`**, and they **install the
    Python files** themselves.
16. The scripts are **interactive** by default, with an option to run **silently with
    default values**.
17. The remote script **prints the values** to copy into the local script.

## Packaging and docs

18. The plugin author is **Jim Chng <jimchng@outlook.com>**.
19. The README is **concise and to the point**: how to set up the local and remote
    machines.
20. The README has **badges**.
21. The README shows the **`curl -fsSL` commands** for both scripts.

## Testing

22. Test with Claude Code against **`localhost:4000`** with model **`gpt-6-luna`**.
23. End-to-end test: the foreground agent asks the remote agent to **build a FastAPI
    URL shortener with at least 50% test coverage**.
24. Test that the **foreground agent itself can send messages to and receive replies
    from** the remote session: start it, read its reply, send a follow-up to the same
    session, and get that answer back.

## Additions

25. A remote background session is addressed as **`@[REMOTE]<machine>/<id>`**.
26. The foreground agent can choose the remote session's **model** and **agent type**
    (e.g. `model:claude-sonnet-5-5 agent:Explore`). They are passed to the remote
    `claude --bg` as `--model` and `--agent`, and are **verified**: each reply reports
    the model and agent read back from the session's own transcript. (`claude --bg`
    refuses `-p`/`--print`, so it runs without `-p`.)
27. Publish as a new **public GitHub repository under `jymchng`**, created with `gh`:
    <https://github.com/jymchng/remote-subagent-plugin>. When a test fails, fix it,
    commit and push.
28. Keep **`CHANGELOG.md`, `REQUIREMENTS.md`, `AGENTS.md`, `CLAUDE.md` and `README.md`**
    up to date with the code.
29. The README has its own section on **installing the plugin in Claude Code**:
    `/plugin marketplace add jymchng/remote-subagent-plugin` and
    `/plugin install rsap@rsap` inside Claude Code, the same with `claude plugin …` from a
    shell, plus how to update, disable or enable, uninstall, and try a checkout with
    `--plugin-dir`. Every command in it is tested.
30. **Screenshots** of the flow are kept in `evidences/` and shown in the README. They
    show the `RemoteClaudeSession(...)` call, B's Agents Hub with the `[REMOTE]`
    session, `SendMessage` both ways seen from A and from B, and the FastAPI URL
    shortener built with over 50% coverage.
31. The foreground agent and a remote background session talk with Claude Code's own
    **`SendMessage`, in both directions**:
    - every reply (and `/list`) tells the model which **UDS address** the remote
      session listens on (`uds:~/.rsap/peers/<machine>-<id>.sock`), and the foreground
      sends to it with `SendMessage(to="uds:…")`;
    - RSAP proxies the message over UDS ⇄ TLS ⇄ UDS into the remote session's own
      messaging socket on B;
    - the remote session replies with `SendMessage` to the `from` address it was given
      (a return socket on B), and the reply arrives on A as a
      `<cross-session-message from="uds:…">` in the foreground session;
    - it works without changing any Claude Code setting (`crossSessionInbound` is left
      alone);
    - the proxy delivers each message into the receiving session's own UDS: on B the
      remote session's messaging socket, and on A the foreground session's;
    - tested both ways, with screenshots in `evidences/`.
32. The README's **title and badges sit in a centered `<div align="center">`**.
33. The SendMessage screenshots come from the **FastAPI URL shortener example, in the
    interactive TUI** on A. They show the remote session sending its results, the
    foreground answering with a follow-up task, and the remote session's second
    reply. A matching screenshot shows the same exchange from B.
34. **Stale screenshots are removed** from `evidences/` and the README. Every image in
    `evidences/` is shown in the README, and every image the README shows exists.
35. **Commit and push** to the public repo after every change.

## v2 (Go mesh) additions

These come from the user's brief for v2; v1 requirements 1 to 35 still describe the shipped Python version.

36. **Many to many.** Any foreground session can spawn a `RemoteClaudeSession` or a `LocalClaudeSession`, and any
    entities (foreground, background, local, remote) can `SendMessage` each other.
37. The implementation is **Go**, highly concurrent and performant, shipped as static binaries for Linux and
    macOS (amd64, arm64) from GitHub Releases.
38. **Install by one command** (`scripts/install.sh`), checksum-verified, cosign-verified when cosign exists;
    the `setup-*.sh` scripts remain as shims that say so.
39. A **tag builds the release** on CI runners (no local cross-compiling), reproducibly, signed with cosign
    keyless, with an SBOM; a suffixed tag is a pre-release.
40. **v1 users can move**: `rsap migrate` (with `--dry-run` and `--rollback`), `rsap upgrade`, `rsap uninstall`.
41. Design decisions are recorded in `prds/DECISIONS.md`; the PRDs are in `prds/`.
