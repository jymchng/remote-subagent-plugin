# PRD-21: Python migration

## Summary

The Go rewrite replaces the Python implementation completely (D11). The Python code stays
until a parity milestone passes, then is deleted in one commit. Users of the existing
two-machine setup get a documented upgrade path.

## Motivation

Two implementations would diverge and double the maintenance. But deleting Python before
Go reproduces its behaviour would break users and lose requirements already met
(REQUIREMENTS.md #1–35).

## Requirements

- P21-R1. **Parity matrix.** `prds/parity.md` maps each REQUIREMENTS.md item (#1–35) to
  the PRD requirement and the Go test that proves it. No row may be empty at cutover.
  Items that change deliberately are marked **changed** with a reason (examples below).
- P21-R2. **Deliberate changes.**
  - #4/#9: `subagent_type` now has two values, `RemoteClaudeSession` and
    `LocalClaudeSession` (`remote` still accepted).
  - #5: SessionStart lists a mesh, not one remote.
  - #8: machine choice may be `auto`.
  - #25: addresses become `uds:` paths and `@alias`. `@[REMOTE]<machine>/<id>` and
    `@<machine>/<id>` are still accepted (PRD-03 P03-R7).
  - #13–17: the two scripts merge into one installer (PRD-17).
  - #31: `crossSessionInbound` is still left alone.
- P21-R3. **Phases.**
  1. *Foundations:* PRD-02, 03, 06 with `rsap serve` able to proxy A→B like today. Python
     stays the default.
  2. *Mesh:* PRD-04, 05, 07, 08, 09.
  3. *Spawn and hooks:* PRD-10–15. Go becomes the default for new installs.
  4. *Parity:* PRD-20 e2e passes and the parity matrix is complete.
  5. *Cutover:* delete `rsap/*.py`, `bin/rsap` Python launcher, `tests/test_transport.py`,
     and the Python parts of the setup scripts.
- P21-R4. **Coexistence.** During phases 1–3 the Go daemon uses `~/.rsap/v2/` and does not
  touch the Python state in `~/.rsap/local.json` and `remote.json`. Two daemons cannot
  bind the same sockets: the Go daemon uses distinct peer paths and refuses to start if
  the Python bridge is running unless `--takeover`.
- P21-R5. **State import.** `rsap migrate` reads `local.json` and `remote.json`, creates a
  two-machine mesh from them (the old remote becomes a mesh member via a generated join
  token), converts the pinned certificate into the new PKI, and keeps a backup in
  `~/.rsap/backup-v1/`. It is idempotent and has a `--dry-run`.
- P21-R6. **Rollback.** Until cutover, `rsap migrate --rollback` restores the v1 files and
  restarts the Python daemons. After cutover, the last Python release is tagged
  (`v1-final`) and documented.
- P21-R7. **Existing sessions.** Running `[REMOTE]` sessions are adopted by discovery
  (PRD-10) with their names. No session is stopped by migration.
- P21-R8. **Docs.** With cutover, update `AGENTS.md`, `CLAUDE.md`, `REQUIREMENTS.md`,
  `README.md` and `CHANGELOG.md` as the repo rules demand. REQUIREMENTS.md gains a v2
  section instead of being rewritten, so its history stays.
- P21-R9. **Versioning.** v1 = Python (1.x). The Go mesh is 2.0.0. `plugin.json` version
  bumps at release.
- P21-R10. **Repository layout after cutover.** `cmd/`, `internal/`, `proto/`, `hooks/`,
  `.claude-plugin/`, `scripts/install.sh`, `tests/`, `tools/`, `docs/`, `prds/` (kept as
  design history).

## Acceptance criteria

- The parity matrix has no empty rows and every linked test passes.
- On a machine running v1 with a live `[REMOTE]` session, `rsap migrate` then `rsap up` keeps
  the session reachable via the new addresses, and the session is untouched.
- `rsap migrate --rollback` returns to a working v1.
- After cutover, `git grep -l '\.py$'` finds no Python source in the runtime path.

## Risks

- Users on the old curl commands: those URLs fetch `scripts/` from `main`. The shims
  (P17-R3) keep them working, and the new installer detects and migrates v1 state.
- Parity may expose requirements that were only implicit in Python behaviour. The matrix
  is where that is caught.

## Open questions

- How long to keep the v1 line receiving security fixes. Proposed: 90 days.

## Migration notes

`rsap migrate [--dry-run] [--rollback] [--name MACHINE] [--listen HOST:PORT] [--yes]` is
implemented in `internal/migrate` (CLI: `internal/cli/migrate.go`).

- It never starts or stops a daemon or session and never writes `~/.claude.json`. It backs up
  `local.json`, `remote.json`, `certs/`, `remote.crt|key`, `sessions.json`,
  `claude-settings.json` and `plugin/` to `backup-v1/` (with `MANIFEST.json` hashes) and leaves
  the originals in place. It refuses if `backup-v1/` is non-empty, or if `pki/`, `mesh.json`,
  `spool/` or `dedup/` already exist.
- A machine with `local.json` becomes the mesh founder (`pki.Init`, `mesh.json`) and is told to
  run `rsap mesh token --host <addr>` per old remote. A machine with only `remote.json` cannot
  join alone, so it gets `migration.json` and the command `rsap mesh join <token>`.
  v1 tokens and pinned certificates are not carried over: the mesh PKI replaces them.
- `migration.json` records the files migrate created with their SHA-256. `--rollback` restores
  the v1 files from the backup, removes only unmodified created files, reports the rest, and
  refuses while the Go daemon's admin socket answers. The backup is kept as
  `backup-v1.rolled-back`.
- v1 `[REMOTE]` sessions are listed (read-only, `claude agents --json --all`, only if `claude`
  is on PATH) and left for discovery to adopt by name.
