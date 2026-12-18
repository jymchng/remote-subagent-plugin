# Requirements

What RSAP must do. (Requirements about the retired Python version were removed with it; its history is in git.)

## What it does

1. **Many to many.** Any foreground session can spawn a `RemoteClaudeSession` (on any machine of the mesh) or a
   `LocalClaudeSession`, and any entities (foreground, background, local, remote) can `SendMessage` each other.
2. It is a **proxy**: Claude Code tool hooks answer the Agent call, and messages travel
   **UDS <-> mTLS (TCP) <-> UDS** between machines.
3. The hook **answers the call itself**; no local subagent runs. The reply arrives as a hook/tool error that starts
   with **`[DO NOT BE ALARMED]`** and says why the error is unavoidable.
4. A **SessionStart hook** tells the model what exists (machines, their RAM and disk, live sessions) and how to call it.
5. The model can **choose the machine** from each machine's RAM and storage, or name one.
6. The call is shown as **`RemoteClaudeSession(...)`** or **`LocalClaudeSession(...)`**: Claude Code labels an Agent
   call by its `subagent_type`.

## Sessions

7. Background sessions run in **auto mode** (`--permission-mode auto`) with `claude --bg`, are named with a
   **`[REMOTE]`** or **`[LOCAL]`** prefix, and are visible in the Agents Hub (`claude agents`) of the machine they run on.
8. The model can choose a session's **model** and **agent type**; both are verified against its transcript.
9. Foreground and background sessions talk with Claude Code's own **`SendMessage`, both ways**, using
   `uds:` addresses that the spawn reply and `/list` give out. No Claude Code setting is changed.
10. Delivery between machines is **ordered**, survives restarts and **loses nothing that was acknowledged**.

## Install and operate

11. **One command installs it** (`scripts/install.sh`, `curl -fsSL … | bash`): a signed GitHub release binary,
    checksum-verified, cosign-verified when cosign exists; it makes sure `claude` is installed and the folders are
    trusted, creates or joins a mesh, installs the plugin and a service, and **prints the command for the next machine**.
12. The installer is **interactive** by default and can run **silently with defaults** (`--yes`).
13. `rsap upgrade` updates the binary and `rsap uninstall` removes it; both are tested against a local release.
14. A **tag builds the release** on CI runners (no local cross-compiling), reproducibly, signed with cosign keyless,
    with an SBOM; a suffixed tag is a pre-release.
15. The binary is **Go**, static, for Linux (amd64, arm64).

## Packaging, docs, tests

16. The README is **short**: how to install (a first machine, then the printed command for the others), how to use,
    evidence. It has a centered title and badges. Every command in it is tested (`tests/readme_test.sh`).
17. **Screenshots** of the flow are kept in `evidences/` and shown in the README; every image in `evidences/` is
    shown, and every image the README shows exists. Anything tested but not recorded is **said so** in the README.
18. Test with real Claude Code against a gateway (the environment is in `PRIVATE_RULES.md`).
19. **No personal data** in the repository: no real names, email addresses, hostnames, home paths or keys. The
    author is the GitHub handle `jymchng`; commits use a `users.noreply.github.com` address.
20. Keep `CHANGELOG.md`, `REQUIREMENTS.md`, `AGENTS.md`, `CLAUDE.md` and `README.md` up to date with the code.
21. Design decisions are recorded in `prds/DECISIONS.md`; the PRDs are in `prds/`.
