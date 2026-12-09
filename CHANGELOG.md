# Changelog

All notable changes to RSAP are recorded here. Format:
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions follow `.claude-plugin/plugin.json`.

## [Unreleased]

## [2.0.0] - 2026-12-09

The first stable release. Same code as `2.0.0-rc3`; what changed is how it is published and described: it is not a
pre-release, so `releases/latest` resolves and the README's install commands no longer pin a `--version`.
Recorded runs of the session-to-session messaging (tested but not recorded) are planned for 2.1.0.

## [2.0.0-rc3] - 2026-12-09 (pre-release)

### Removed
- **The Python implementation (v1) and `rsap migrate`.** Nobody runs v1, so there is nothing to migrate: `rsap/`,
  `tests/test_transport.py`, `tests/e2e.sh`, `scripts/setup-local.sh`, `scripts/setup-remote.sh`, `internal/migrate`,
  the v1 requirements and PRD-21 are gone. `bin/rsap` now only runs the installed Go binary. The old `on:`/`model:`/
  `agent:` first-line prompt syntax is gone too; use `--machine`, `--model`, `--agent` flag lines.
- The hook-latency and same-machine-message-latency targets (S1, S2) and every macOS claim.

### Changed
- README rewritten to be short: install in two commands, use, evidence. A disclaimer says messaging between
  sessions was tested but not recorded.
- No personal data in the repository: the author is the GitHub handle `jymchng`; the plugin manifests, LICENSE,
  requirements, test fixtures and golden files carry no real name, email, hostname or home path. Tests no longer
  assume `/root`.
- `tests/readme_test.sh` also runs the join command the installer prints, on a second machine, and checks that
  both machines see each other.

## [2.0.0-rc2] - 2026-12-09 (pre-release)

### Added
- `rsap upgrade [--version V] [--check] [--force]` (checksum, cosign when installed, "the new binary runs", atomic
  replace, plugin refresh, daemon restart) and `rsap uninstall [--yes] [--purge]`.
- A real two-machine run on two GitHub Codespaces with real Claude Code and `gpt-6-luna`; screenshots in `evidences/`.
  `tools/stripproxy.py` is the test shim for a gateway that rejects some fields Claude Code sends.
- `tests/readme_test.sh` runs the README's commands; the installer, launcher and README shell tests run in CI.

### Fixed
- `rsap mesh init --name X` followed by `rsap up` failed unless `RSAP_MACHINE` was set: the machine name is now
  `RSAP_MACHINE`, else the mesh identity's name, else the hostname.
- A spawn reply could name a peer socket before it existed (`Peers.Ensure`).
- The release workflow's build-twice check failed on `vcs.modified`; builds use `-buildvcs=false`.

## [2.0.0-rc1] - 2026-12-09 (pre-release)

The first release of the Go rewrite: a mesh of identical daemons (`rsap serve|up|down|status|ls|send|spawn|stop|
doctor|mesh|trust|restart|ping|install-plugin|install-service|hook`), mTLS with one-time join tokens, a durable
pebble spool with receiver dedup, `LocalClaudeSession` and `RemoteClaudeSession`, `SendMessage` between any
sessions, `scripts/install.sh`, and a release workflow (four static binaries, cosign keyless signature, SBOM).
Wave results and the targets that were missed are in `prds/WAVE1.md`, `prds/WAVE2.md` and `prds/PARITY.md`.

## [0.4.0] and earlier

The Python version (a bridge from machine A to machines B). Removed; see git history before the removal.
