# AGENTS.md

Guidance for coding agents working on RSAP, the Remote Subagent Proxy plugin for Claude Code.
`REQUIREMENTS.md` lists what it must do. `prds/` holds the design (PRDs, `DECISIONS.md`, `WAVES.md`,
`PARITY.md`).

## What it is

Every machine runs the same Go daemon (`rsap`). Any Claude Code session can spawn a `LocalClaudeSession` or a
`RemoteClaudeSession` on any machine of the mesh and `SendMessage` any other session:

```
claude ─hook─▶ rsap daemon ══ mTLS link ══ rsap daemon ─▶ claude --bg
```

- `hooks/hooks.json` has a SessionStart hook (describes the mesh and how to call it) and a PreToolUse hook on
  `Agent|Task`, both `bin/rsap hook …`. `bin/rsap` only finds and runs the installed binary.
- The PreToolUse hook **answers the call itself and always denies it**. No local subagent runs. The reply text
  goes in `permissionDecisionReason` and starts with `[DO NOT BE ALARMED]`. This is deliberate.
- Claude Code labels an Agent call by its `subagent_type`; that is the only way the call shows as
  `RemoteClaudeSession(...)`. A hook cannot rename a tool, and a deny's `updatedInput` is not rendered.

## Layout (`cmd/rsap`, `internal/`)

| package | role |
|---|---|
| `entity`, `registry` | session identity (`machine/id`, alias) and the in-memory table with Watch |
| `wire` | Claude Code cross-session message lines (parse, rewrite `from`) |
| `router`, `peers` | sharded delivery; one silent UDS per session under `~/.rsap/peers/` (`Peers.Ensure` makes a socket exist before a reply names it) |
| `discover`, `inventory`, `spawn` | find sessions, report CPU/RAM/disk, start `claude --bg` (resource guard: 512 MiB RAM and disk) |
| `hook` | PreToolUse (http or command) and SessionStart (command only); `control.go` is `/machines`, `/list`, `@x /kill` |
| `pki`, `link`, `meshproto`, `spool`, `rpc`, `mesh` | mesh CA, one-time join tokens and the signed revocation list, mTLS multiplexed priority link, durable pebble queue with receiver dedup, spawn/stop RPC, ordered at-least-once delivery, gossip membership and SWIM (`mesh/gossip.go`, `mesh/swim.go`), relay through other machines (`mesh/relay.go`, `regrelay.go`, `relayrpc.go`), digest anti-entropy (`mesh/regsync.go`) |
| `daemon` | wires everything; the admin socket opens last, so `rsap up` means ready |
| `cli` | every `rsap` command; `MachineName()` is `RSAP_MACHINE`, else the mesh identity's name, else the hostname |

| other | role |
|---|---|
| `scripts/install.sh` | downloads a signed GitHub release binary, joins or creates a mesh, installs plugin and service |
| `tests/*.sh` | installer, launcher and README-command tests (run in CI); `w1_*`/`w2_*` are live runs against a gateway |
| `tools/` | `termshot.py` (terminal capture to PNG), `stripproxy.py` (test shim for gateways that reject some fields Claude Code sends) |
| `spikes/` | Wave 0 experiments, own Go module |
| `website/` | the marketing site: Next.js App Router, Tailwind v4, shadcn/ui and some CPNUI components; `src/lib/site-data.ts` holds the copy that must match the repository, and `src/lib/site.ts` the one place the domain is named |
| `website-screenshots/` | renders of the site at desktop, tablet and phone widths, plus the generated social card |
| `netlify.toml` | builds `website/` with `@netlify/plugin-nextjs`; production is <https://rsap.cc-plugins.uvwx.ai> |

## Rules

- Go stdlib plus pebble and `golang.org/x/*` only; static binaries (`CGO_ENABLED=0`).
- Releases: push tag `vX.Y.Z` equal to `.claude-plugin/plugin.json`'s version. `release.yml` builds four targets on
  runners (never cross-compile locally), builds twice and compares (`-buildvcs=false` keeps that stable), signs
  `SHA256SUMS` with cosign keyless, attaches an SBOM. A tag with a suffix (`-rc3`) is a pre-release, which
  GitHub's `releases/latest` skips, so `install.sh` and `rsap upgrade` need `--version` to reach one; a plain
  `vX.Y.Z` tag is a stable release and becomes the latest.
- CI actions are pinned to commit SHAs. `go.mod` pins a `toolchain` that govulncheck accepts: raise it when
  govulncheck names a newer fixed version.
- A fix for a bug gets a test that fails when the fix is reverted (mutation check).
- Tests run the real binary and need free disk (the spawn guard refuses under 512 MiB); `internal/cli` tests skip
  on a nearly full temp dir.
- Peer sockets never write a reply line (Claude's SendMessage would report a timeout).
- Claude Code drops cross-session messages sent faster than about 1/s (`prds/WAVE2.md`).
- Every hook does nothing for tool calls that are not ours. Remote sessions run with `RSAP_DISABLE=1`, so they
  never proxy onward.
- Keep the README short: install, use, evidence. Update `CHANGELOG.md` (under `[Unreleased]`) and whichever of
  `REQUIREMENTS.md`, `AGENTS.md`, `CLAUDE.md`, `README.md` a change affects. Bump `version` in
  `.claude-plugin/plugin.json` when releasing.
- Never write to the real `~/.claude.json` or `~/.rsap` in tests. Set `HOME` and `RSAP_HOME` to a throwaway directory.
- No personal data in the repository: no real names, email addresses, hostnames, home paths or API keys in code,
  tests, fixtures, docs or commit identities (use the GitHub handle and a `users.noreply.github.com` address).

## Working rules (from the project owner)

These rules apply to every human or AI contributor, including subagents.

### Git and worktrees

- Parallel work happens in **git worktrees**, one branch per implementer (for example `worktree-agent-<id>`). Two
  implementers never own the same file at the same time.
- Every agent and subagent **always commits and pushes often**: commit every logical step, work in progress
  included, and push right after each commit, at least every ~15 minutes of work. Never leave work uncommitted or
  unpushed while continuing. Implementers push their worktree branch: `git push -u origin HEAD` after the first
  commit, then `git push` after every commit. Never force-push.
- Implementers never push to or merge into `main`. The integration owner reviews each branch, merges it into
  `main`, runs the full checks, and **commits and pushes `main` to the remote regularly**.
- For every merge into `main`, the integration owner must:
  1. Increment `version` in `.claude-plugin/plugin.json` to the next appropriate semantic version, and ensure the
     corresponding `v<version>` tag does not exist.
  2. Run the acceptance checks, commit the version increment on `main`, and push `main` to the remote.
  3. Tag the resulting commit as `v<version>` and push that tag to `origin`. Never move or force-push an existing tag.
  4. Check that `.github/workflows/release.yml` succeeds and publishes the GitHub release; investigate and report
     any failure. The tag push triggers builds for Linux and macOS on amd64 and arm64.

### Progress log

- `PROGRESS.md` is the running progress log. Update it periodically (at least at every merge or milestone), commit
  it, and push it to the remote.
- Each entry gives the date and time, what landed (branches, commits), what is in flight, test results, and
  blockers or decisions.

### Answers to the owner

- Every answer to the owner goes both in the chat and in `ANSWERS.md` at the repository root. Add a new entry at
  the top with the date and time, the owner's question (quoted or briefly restated), and the answer as given in the
  chat. Commit it and push it with the next push of `main`.
- This applies to the integration owner, who talks to the owner. Subagents report to the integration owner, not to
  `ANSWERS.md`.

### Implementation agents

- Implementation subagents run on the **Fable** model; when Fable is rate-limited they are relaunched on
  **Opus 5.5**, taking over the stopped agent's worktree and branch. Research and review agents are not bound by
  this rule.
- Every implementation brief includes the git rules above and the acceptance checks below.

### Acceptance checks

- `gofmt -l .` prints nothing; `go vet ./...`, `go build ./...` and `go test ./...` pass.
- Implementers test only what they changed: the packages of the files they changed, plus the end-to-end scripts of
  their feature. They never run the full `go test ./...`, and they cancel any such long run. The integration owner
  runs the full suite once when merging into `main`.
- Implementers finish the job: a final report has no "left undone" list except explicit owner decisions.

## Facts about `claude --bg` that the code relies on

Verified against Claude Code 2.1.337 to 2.1.339:

- Every session has a messaging socket: `messagingSocketPath` in `~/.claude/sessions/<pid>.json`, and
  `$CLAUDE_CODE_MESSAGING_SOCKET` in its tools. It takes NDJSON lines
  `{"msgV":1,"type":"user","from":"uds:…","message":{… "<cross-session-message from=\"uds:…\">…"}}`.
  `SendMessage(to="uds:<any socket>")` writes such a line to that socket, and the receiver replies to `from`.
  RSAP rewrites `from` (`wire.RewriteFrom`) to a peer socket on the receiver's machine
  (`~/.rsap/peers/<machine>-<id>.sock`). No `crossSessionInbound` setting is needed.
- `claude --bg --name "[REMOTE] …" --permission-mode auto … "<prompt>"` prints `backgrounded · <8-hex id>`.
  `claude agents --json --all` maps that id to the full `sessionId`, and gives `pid`, `status` (busy/idle) and `state`.
- A **running** background session (even an idle one) cannot take a resumed message: `--resume` starts a *copy*,
  and passing any flags with `--resume` also makes a copy. To deliver a message: `claude stop <id>`, **wait until
  the pid is gone**, then `claude --bg --resume <full-uuid> "<msg>"` with no other flags.
- `--model M --agent A` on `claude --bg` are saved with the session; its transcript records them as
  `requestedModel` and `agentSetting`. `--bg` refuses `-p`/`--print`.
- A turn has finished when the transcript (`~/.claude/projects/*/<uuid>.jsonl`) contains one more
  `{"type":"system","subtype":"turn_duration"}` record.
- `claude agents --json` takes seconds on a busy machine: cache it briefly and share one call between threads.
- `claude stop` returns before the process has exited. `rsap down` likewise tolerates a daemon that is already gone.
- The gateway environment travels in `--settings ~/.rsap/claude-settings.json`, because the background service may
  have started without it.

## Testing

- `go vet ./... && go test -race ./...` (about 5 minutes; `internal/cli` and `internal/daemon` run the real binary),
  `staticcheck ./...`, `govulncheck ./...`.
- `bash tests/install_test.sh`, `tests/launcher_test.sh`, `tests/readme_test.sh` (runs the README's install, join,
  upgrade and uninstall commands against a local release of the checkout), `tests/pii_test.sh` (no names, emails,
  hostnames, home paths or keys in tracked files).
- **Always test against the gateway at `http://localhost:4000` with model `gpt-6-luna`** (owner instruction,
  2026-12-17). Every test that needs a model uses these two, never another endpoint or model.
- Live runs use Claude Code against that gateway (`$GATEWAY` and `$MODEL` default to it): `tests/w1_e2e.sh`,
  `tests/w1_interactive.sh`, `tests/w2_e2e.sh`, `tests/w2_shortener.sh`.
- **Use GitHub Codespaces to test** (owner instruction, 2026-12-17); `gh` is already authenticated on this machine.
  They are real separate machines, so use them for anything that spans machines. A Codespace cannot reach this
  machine's gateway by itself: forward it with `gh codespace ssh -c <name> -- -R 4000:localhost:4000`, so that
  `http://localhost:4000` works there too. Codespaces cost money: delete the ones you created when the test ends
  (`gh codespace delete -c <name>`), and never touch one you did not create.
- `tests/w3_e2e.sh`: three real daemons, no gateway needed (full mesh, graceful leave, rejoin).
