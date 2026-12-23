# PRD-25: Workspaces: repository hand-off and file transfer

Status: built in 2.10.0 (2026-12-23), with `rsap move`; see "As built". Builds on PRD-13 (P13-R14 remote work dir), PRD-06 (bulk class) and PRD-22.

## Summary

A `RemoteClaudeSession` starts in an empty `~/rsap-work/<alias>` (or in a directory that must already exist on
the remote, `internal/rpc/server.go`). The code the caller is working on is not there, so the remote session
either rebuilds it from the task text or cannot do the work at all. This PRD lets a spawn carry a workspace:
the caller's Git repository at its current state (commits plus uncommitted changes) is shipped over the mesh's
bulk class and checked out in the remote work dir, and the remote session's changes come back as a branch.
It adds `rsap cp` for plain files.

## Motivation

- The headline use case, "start a session on the big machine that runs the test suite of this repo", does not work
  today unless the repo is already cloned there at the same commit.
- Asking the model to `git push` from one side and `git pull` on the other needs a shared remote, credentials on
  both machines and network access the mesh members may not have.
- Results are files as often as text: a build artefact, a report, a patch.

## Requirements

- P25-R1. **`--repo` spawn flag.** `--repo` (no value: the caller's cwd's repository; or a path) ships the
  repository to the target. The remote session's cwd becomes `~/rsap-work/<alias>/<repo-name>`, checked out at
  the caller's `HEAD`, with the caller's uncommitted tracked changes applied, on a new branch `rsap/<alias>`.
  Untracked files go only with `--repo-untracked` (respecting `.gitignore`).
- P25-R2. **Transfer format.** The caller's daemon builds a `git bundle` of the reachable history the target lacks
  (negotiated: the target reports which commits of the caller's branch it already has from earlier hand-offs of
  the same repository, keyed by the root commit hash) plus a binary diff of the working tree. Both travel on the
  link's bulk class (PRD-06), chunked, resumable, checksummed.
- P25-R3. **Size limit.** `workspace.max_bytes` (default 512 MiB per hand-off). Over it, the spawn fails with
  `workspace_too_large` naming the size and the biggest paths, before the session starts.
- P25-R4. **Bring changes back.** `rsap fetch <addr> [--into <repo>]` asks the owner for a bundle of
  `rsap/<alias>` (commits the session made, plus its uncommitted changes as one extra commit marked `WIP`) and
  creates or updates the local branch `rsap/<alias>` in the caller's repository. It never touches the caller's
  checked-out branch or working tree. The control command `@<alias> /fetch` does the same from Claude.
- P25-R5. **`rsap cp`.** `rsap cp <addr>:<path> <local>` and `rsap cp <local> <addr>:<path>` copy files or
  directories (tar stream on the bulk class). Remote paths are relative to the session's work dir and may not
  escape it (no `..`, no absolute paths, symlinks resolved and checked), consistent with the rule that a remote
  caller cannot make a machine write anywhere it chooses (`internal/rpc/server.go`).
- P25-R6. **Trust.** The work dir created for a hand-off is trusted on the target exactly as the default work dir
  is today; nothing else is.
- P25-R7. **Cleanup.** A hand-off's work dir is removed with the session's work dir under the lifecycle policy of
  PRD-26; `rsap stop --keep-workdir` keeps it.
- P25-R8. **No secrets by default.** Files matching `workspace.exclude` (default `.env`, `*.pem`, `*.key`,
  `id_*`, `.git/config` credentials sections) are never shipped; the spawn reply lists what was excluded.

## Design

- Git is driven with `exec.Command("git", …)` and an argument vector (P11-R13); RSAP never links a Git library.
  If `git` is missing on either side, `--repo` fails with `git_missing`.
- The bulk class already exists (weights `link.weight_bulk`). A new RPC pair `WorkspacePut`/`WorkspaceGet` streams
  chunks of 1 MiB with a running SHA-256; a broken link resumes from the last acknowledged chunk.
- The target keeps a per-repository object cache under `~/.rsap/workspaces/<root-commit>.git` (a bare repository),
  so the second hand-off of the same repo sends only new objects. The cache is bounded by
  `workspace.cache_bytes` (default 2 GiB, LRU).

## Interfaces

- Flags: `--repo[=<path>]`, `--repo-untracked`. CLI: `rsap fetch`, `rsap cp`. Control: `@x /fetch`.
- Config: `[workspace] max_bytes`, `cache_bytes`, `exclude`.
- Audit: every hand-off, fetch and copy is written to `~/.rsap/audit.log` with byte counts.

## Acceptance criteria

- From a checkout of this repository with one uncommitted edit, a Remote spawn with `--repo` runs `go test
  ./internal/entity` on the other machine and reports the result; the remote `git diff` shows the edit.
- The session commits a fix; `rsap fetch` creates `rsap/<alias>` locally with that commit; the caller's current
  branch and working tree are unchanged (checked by hash).
- A second hand-off of the same repository sends less than 5% of the first one's bytes.
- `rsap cp box2-session:../../etc/passwd .` fails with `bad_path`.
- `.env` in the repository is not present on the remote.

## Risks

- Large monorepos: the size limit and the object cache bound the cost; partial (sparse) hand-off is an open item.
- A hand-off ships source code to another machine. That is within the trust model (any member can already run
  code anywhere), but the reply states it so a user is not surprised.

## Open questions

- Sparse hand-off (`--repo-path internal/`) for monorepos: proposed for a later revision, after measuring real use.

## Moving a session (added 2026-12-23)

- P25-R9. **`rsap move <addr> <machine>|auto [--cwd DIR]`** continues an idle background session on another machine with the
  same conversation, model, permission mode, agent, place in the spawn tree, pending notices and alias, and with its files.
- P25-R10. **Nothing is lost or doubled.** A message sent before, during or after the move reaches the session once. The
  session never runs on both machines: the old one lets go only on the answer of the new one, and asks again (with the same
  key) when the answer is lost. A failure leaves the session where it was.
- P25-R11. **The old ID stays an address** for 90 days.
- P25-R12. **Refusals.** Foreground sessions; a session in the middle of a turn or at a dialog; the home directory or a
  directory above it as the files to send; machines reached over SSH, which have no right to act on others.

## As built

- `internal/workspace` holds the Git, archive and transfer code, `internal/daemon/workspace.go` both ends of it, and
  `internal/daemon/move.go` with `internal/spawn/move.go` the move. All of it is one request kind, `workspace`, on the bulk class.
- **Differences from the text above.** The work dir is `~/.rsap/work/<alias>/<repository>`. Uncommitted changes travel as a
  commit in the same pack, not as a separate binary diff, and are uncommitted again on arrival. `--repo` takes a value in an
  Agent call (`--repo .`), as all flags do there. `workspace.exclude` works on file names; a repository whose commits hold
  such a file is refused; the repository's settings are never sent, so `.git/config` needs no pattern. R7 waits for PRD-26:
  a copy stays until somebody deletes it.
- **How a session moves.** Its machine sends the files while it is idle, holds messages, stops it, sends the transcript, and
  asks the new machine to resume it: `claude --bg --resume <uuid>` finds a transcript in any project directory and keeps the
  ID, unless a job of that ID exists there, in which case it starts a copy; hence `claude rm` first.
- **What stays behind** is an ordinary stopped entity named `[MOVED] <new id>` (`Entity.MovedTo`): a new field would have
  broken the signatures that older versions check. The alias is claimed on the new machine as one step older than the old
  claim, so it wins whichever news arrives first.
- **Messages** for the old ID are answered `moved` with the new ID; the machine of the sender sends them on, since only it may
  speak for its sessions.
- Known limit: if the old machine's daemon is restarted in the seconds between the stop and the answer, the next message may
  start the session there as well.
- **Worktrees.** Claude Code has a background session in a repository make its own worktree before the first edit. In a copy that
  RSAP made the session works in place (`worktree.bgIsolation`); elsewhere fetch, cp, peek and move follow it into its
  worktree (`Spawner.Dir`). A worktree with uncommitted changes stays behind, and is reported.
- Live runs (Claude Code 2.1.356): `tests/w10_workspace_e2e.sh`; and between a workstation and an outbound-only Codespace,
  with the link cut during a 57 MiB copy and twice during a move of the same size: files identical, conversation kept.
- Tests: `internal/workspace`, `internal/daemon/move_test.go`, `tests/workspace_e2e.sh` (two daemons, a fake claude, in CI).
