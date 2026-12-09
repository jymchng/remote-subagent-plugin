# Parity matrix: REQUIREMENTS.md (v1) → Go mesh (v2)

Required by PRD-21 P21-R1. Every v1 requirement maps to the PRD that keeps or changes it.
The **Proof** column is filled in with the Go test name when it is written. No row may be
empty at cutover.

| v1 # | Requirement (short) | Status | v2 PRD | Proof |
|---|---|---|---|---|
| 1 | Proxy via hooks over UDS ⇄ TLS ⇄ UDS | kept, extended to a mesh | 02, 06, 14 | |
| 2 | Spawn a backgrounded session on a remote machine | kept, N machines | 13 | |
| 3 | Foreground talks back and forth with it | kept, any-to-any | 08 | |
| 4 | Model decides when to use a remote | changed: two subagent types | 12, 13, 14 | |
| 5 | SessionStart tells the model | changed: describes the mesh | 14 | |
| 6 | No intermediate agent | kept | 14 | |
| 7 | Reply is an error starting `[DO NOT BE ALARMED]` | kept | 12, 13, 14 | |
| 8 | Choose machine by RAM and storage | changed: also `auto` | 13, 15 | |
| 9 | Shown as `RemoteClaudeSession(...)`, `remote` accepted | kept, plus `LocalClaudeSession` | 12, 13, 14 | |
| 10 | Remote sessions in auto mode, `claude --bg` | kept, `--mode` selectable | 11 | |
| 11 | `[REMOTE]` name prefix | kept, plus `[LOCAL]` | 11 | |
| 12 | Visible in the remote Agents Hub | kept | 11 | |
| 13 | Two setup scripts | changed: one installer, shims | 17 | |
| 14 | Ensure `claude` installed and folders trusted | kept | 17 | |
| 15 | `curl -fsSL … \| bash` installs the code | kept, installs a binary | 17 | |
| 16 | Interactive by default, silent option | kept | 17 | |
| 17 | Remote script prints values for the local script | changed: prints a join token | 04, 17 | |
| 18 | Author Jim Chng | kept | 17 | |
| 19 | Concise README | kept | 21 | |
| 20 | README badges | kept | 21 | |
| 21 | README shows `curl -fsSL` commands | kept | 17, 21 | |
| 22 | Test against `localhost:4000`, `gpt-6-luna` | kept | 20 | |
| 23 | E2E: FastAPI shortener ≥ 50% coverage | kept | 20 | |
| 24 | Foreground sends and receives with the remote session | kept | 08, 20 | |
| 25 | Address `@[REMOTE]<machine>/<id>` | changed: `uds:`, `@alias`; old forms accepted | 03 | |
| 26 | Choose model and agent type, verified from the transcript | kept | 11, 13, 14 | |
| 27 | Public GitHub repo, fix, commit, push | kept | 17, 21 | |
| 28 | Keep docs in sync | kept | 21 | |
| 29 | README plugin install section, commands tested | kept | 17 | |
| 30 | Screenshots in `evidences/` | kept, regenerated | 20 | |
| 31 | Two-way `SendMessage` via UDS proxy, no setting changes | kept, extended to any-to-any | 03, 08, 09 | |
| 32 | README title and badges centered | kept | 21 | |
| 33 | SendMessage screenshots from the TUI FastAPI example | kept, regenerated | 20 | |
| 34 | No stale screenshots | kept | 20, 21 | |
| 35 | Commit and push after every change | kept | 21 | |
