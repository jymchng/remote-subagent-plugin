# PRD-25: Workspaces: repository hand-off and file transfer

Status: proposed (2026-12-19). Builds on PRD-13 (P13-R14 remote work dir), PRD-06 (bulk class) and PRD-22.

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
