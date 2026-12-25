# Design decisions

Decisions the user made while shaping the PRDs, in the order made. PRDs must follow
these. A change here needs the user's say-so.

## Fixed by the goal

- D1. Goal: turn the plugin into a **many-to-many hub**. Through the plugin and Claude
  Code's `SendMessage` tool:
  1. any foreground Claude session can spawn (a) a `RemoteClaudeSession` and (b) a
     `LocalClaudeSession`;
  2. any entity can message any other entity through `SendMessage`, unfettered.
- D2. Language: **Go**. Highly concurrent and performant.
- D3. Process: ask the user design questions, no subagents, record every decision here.

## Round 1

- D4. **Topology: full mesh of peer daemons.** Every machine runs the same Go daemon.
  Daemons dial each other directly and gossip membership. No central hub, no single
  point of failure.
- D5. **Addressing: stable aliases plus `uds:` sockets.** The wire-level address is a
  `uds:` peer socket, so native `SendMessage(to="uds:…")` works unchanged. A session may
  also carry a short alias (e.g. `builder`) that the registry resolves on any machine.
- D6. **`LocalClaudeSession`: `claude --bg` on the caller's machine, named `[LOCAL] …`.**
  Same mechanism as remote sessions, so it shows in the local `claude agents` hub,
  outlives the foreground session and has its own messaging socket. One code path
  serves both kinds.
- D7. **Communication scope: all four pairs.**
  - foreground ↔ any background session;
  - background ↔ background (siblings, across machines, no foreground in the path);
  - background → foreground, unsolicited;
  - foreground ↔ foreground across machines, including sessions RSAP did not spawn.

## Round 2

- D8. **Trust: mTLS with a mesh CA and join tokens.** One machine creates the mesh CA.
  New machines join with a short-lived token and receive a cert. Every link is mutually
  authenticated and a machine can be revoked. This replaces today's one-way pinned cert.
- D9. **Discovery: seed list plus SWIM-style gossip.** A join needs one seed address.
  Daemons gossip membership and liveness and detect failures without a coordinator.
- D10. **Delivery: at-least-once, ordered per sender→receiver pair, durable spool.**
  Persist before ack, retry while the target is unreachable, deduplicate by message ID.
  Messages survive daemon restarts and short partitions.
- D11. **Full Go rewrite.** One static Go binary replaces the Python bridge, the hook scripts and the Python
  install. (2026-12-09: the Python version and `rsap migrate` were then removed outright, because nobody used it.)

## Round 3

- D12. **Hook path: `http`-type hooks to the Go daemon.** No per-call process. The
  daemon listens on loopback and Claude Code POSTs hook payloads to it. (Open item: the
  daemon must verify the installed Claude Code supports `type: "http"` hooks for
  SessionStart and PreToolUse; the PRD must say what happens if it does not.)
- D13. **Spawn interface** (user's words, paraphrased): the PreToolUse hook is keyed on
  `subagent_type`, which is `RemoteClaudeSession` or `LocalClaudeSession`. The model can
  also pass `--model`, `--mode` and `--name`. The SessionStart hook context tells the
  model these exist and how to use them. (Machine choice and the meaning of `--mode`
  are open, see Round 4.)
- D14. **Machine departure: sessions keep running.** Messages spool, the registry marks
  the machine unreachable, senders get a clear "unreachable, queued" reply, delivery
  resumes on rejoin. Migration or respawn is out of scope.
- D15. **Authorization: mesh membership is the only gate.** Any authenticated member can
  message any entity. Revoking a machine is the kill switch.

## Round 4

- D16. **`--machine <name|auto>`** selects the host for `RemoteClaudeSession`. SessionStart
  lists every live machine with CPU, RAM and disk. `auto` lets the daemon pick the best
  fit and is the default when the flag is omitted. (`LocalClaudeSession` always runs on
  the caller's machine and takes no `--machine`.)
- D17. **`--mode` is the Claude permission mode**, passed as `--permission-mode`
  (`auto`, `acceptEdits`, `plan`, `default`, …). Default stays `auto`.
- D18. **`--name` is the mesh alias.** `--name builder` yields `[REMOTE] builder` or
  `[LOCAL] builder` in `claude agents`, and `builder` resolves mesh-wide. Names are
  unique mesh-wide; a collision is rejected with a clear error. The prefix is added
  automatically.
- D19. Spawn flags, in full: `--model`, `--mode`, `--name`, `--machine` (remote only),
  plus the existing agent type (`--agent` in the new grammar; the old `agent:` form is
  still accepted for one release). The syntax inside the Agent call's `prompt` is a PRD
  detail, fixed in PRD-14 P14-R7.

## Round 5

- D20. **Foreground discovery: the daemon scans `~/.claude/sessions/*.json`.** It finds
  every live Claude session on the machine, whether or not the plugin is loaded in it,
  and registers each one in the mesh registry. (Reliance on Claude Code's internal file
  layout is accepted; the PRD must pin the verified Claude Code version and fail soft.)
- D21. **Performance: concrete SLOs, enforced by benchmarks in CI.** Starting numbers:
  hook round trip p99 < 5 ms; same-machine message p99 < 2 ms; cross-machine overhead
  < 10 ms plus RTT; 10,000 concurrent sessions per mesh; 50 machines; 100k msg/s
  aggregate.
- D22. **PRD split: fine-grained, one PRD per subsystem** (about 15–20 documents).
- D23. **Packaging: one static `rsap` binary**, GitHub Releases for linux and darwin on
  amd64 and arm64. Installer scripts (`curl -fsSL … | bash`) download the binary and
  verify its checksum. No Python or Go toolchain on target machines. Windows is out of
  scope.

## Round 6 (resolves the open questions in the first draft of the PRDs)

- D24. **No recursive spawning in v2** (revised by D33). Only foreground sessions spawn. Spawned
  background sessions keep `RSAP_DISABLE=1` for hooks, but can message anyone. (Not enforced in practice until PRD-29.)
- D25. **Control and broadcast entities are in v2:** `@rsap` (message it to get the live
  machine table), `@all` (every live session) and `@machine:<name>` (every session on one
  machine).
- D26. **100,000 msg/s is aggregate across the mesh**, not per daemon.
- D27. **Fully open: no per-machine opt-outs.** No `accept_spawns`, no `max_mode` cap, in
  line with D15. The only limits are rate limits, resource guards and queue caps, which
  protect the system and do not restrict who can talk or spawn.

## Round 7 (release, after Wave 2)

- D28. **Releases live in `jymchng/remote-subagent-plugin`.** The release workflow runs there, the
  binaries are GitHub Release assets there, and the installer downloads from there. This is the repo the
  README, the `curl -fsSL` URLs and `/plugin marketplace add` use.
- D29. **Release artifacts are signed with cosign keyless (GitHub OIDC).** The workflow signs
  `SHA256SUMS` with its own GitHub identity (no key to manage). The installer always verifies the SHA-256
  checksum, and also verifies the cosign signature when `cosign` is installed, warning and continuing on the
  checksum alone when it is not.
- D30. **The release slice of Wave 5 was built before Wave 3** (user, 2026-12-09): the GitHub release workflow, the
  installer, `rsap install-plugin`, `rsap upgrade|uninstall`. Waves 3 and 4 still follow. See `prds/PARITY.md`.
- D31. **No v1, no migration** (user, 2026-12-09): nobody runs the Python version, so it, `rsap migrate`, the
  `setup-*.sh` shims and the old prompt syntax were deleted, and migration is no longer a criterion.

## Round 8 (enhancements, after 2.6.1)

- D32. **SSH guests** (user, 2026-12-22): a mesh member may host sessions on a machine reachable by SSH without
  that machine joining the mesh (PRD-35). The guest holds no mesh certificate, talks only to its sponsor, and the
  sponsor speaks for it. Trust comes from SSH plus a certificate pinned over that connection. A registered host is
  usable by the whole mesh, in line with D15 and D27. Touches D8 (the sponsor-guest link is pinned TLS, not mesh
  mTLS) and D4 (a guest depends on one sponsor).
- D33. **Nested spawning, within limits** (user, 2026-12-22): revises D24. Spawned sessions may spawn when their own
  spawn allowed it, up to the depth and tree budgets of PRD-29 (built).
- D34. **Other coding agents** (user, 2026-12-23): sessions of Codex, fdx, onlybash and OpenCode run in the mesh next to those
  of Claude Code (PRD-37). RSAP answers no permission request for them and never switches approvals off.

## Round 9 (Waves 6 to 9)

- D35. **Nothing ends or deletes unasked** (integration owner, 2026-12-25, open to revision by the user): idle stop, time limits, the cap on
  running sessions and the clean-up of PRD-26 are off by default. PRD-26 first proposed them on. An idle session can hold
  background shells, and a work dir can hold the only copy of its work.
