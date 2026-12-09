# Release slice (decisions D28 to D31)

What was built before Wave 3 so that a user can install the Go version from a release: the release pipeline,
the installer, the plugin install, `rsap upgrade` and `rsap uninstall`. The Python version (v1) and `rsap migrate`
were **deleted, not migrated** (D31, 2026-12-09): nobody used v1, so migration is not a criterion.

Status: `v2.0.0-rc2` is published as a pre-release. What is still open is in section 5.

## 1. Release pipeline (D28, D29; PRD-17)

| Item | State |
|---|---|
| `release.yml`: a tag `vX.Y.Z` runs vet, race tests, govulncheck, builds linux amd64 and arm64 (and darwin, which is built but not supported or tested) on the runners, a reproducible-build check, `SHA256SUMS`, a cosign keyless signature, a CycloneDX SBOM, then `gh release create` | ran. The first run failed its build-twice check (`vcs.modified`), fixed with `-buildvcs=false`; later runs published `v2.0.0-rc1` and `v2.0.0-rc2` as pre-releases |
| `ci.yml`: vet, race tests, staticcheck, govulncheck, the shell tests, a four-target cross-build, on every push and pull request | runs and passes |
| Action versions pinned to commit SHAs (P17-R10) | done |
| Releases live in `jymchng/remote-subagent-plugin` (D28) | done |
| `cosign verify-blob` of a published `SHA256SUMS` against the workflow identity | succeeds; `SHA256SUMS` matches all binaries; `releases/latest` answers 404 for a pre-release, as the README says |

## 2. Installer and operations (PRD-17, PRD-16)

- `scripts/install.sh`: checksum-verified download, cosign check when cosign is installed, atomic install, trust of
  work dirs, `mesh init` or `mesh join`, plugin and service install, then it prints the command for the next machine.
  `tests/install_test.sh` (checks against a local release with a fake `rsap`, `claude` and `cosign`).
- `rsap upgrade` (checksum, cosign when installed, "the new binary runs", atomic replace, plugin refresh, daemon
  restart) and `rsap uninstall` (daemon, service, plugin, binary; `~/.rsap` kept unless `--purge`). It duplicates the
  download and checksum logic of `install.sh`; they can drift. Decided in favour of a command that needs no script.
- `rsap trust|restart|ping|install-plugin|install-service`, and the prompt commands `/machines`, `/list`,
  `@machine/id /kill` (which stops sessions on other machines too).
- `tests/readme_test.sh` runs the README's first-machine command, the join command the installer prints (on a second
  machine), `upgrade`, and `uninstall`, and checks that every `rsap <command>` the README names exists.
- `bin/rsap` only runs the installed Go binary (`tests/launcher_test.sh`).

## 3. Two real machines with real Claude Code

Two GitHub Codespaces (separate hostnames), Claude Code 2.1.339, model `gpt-6-luna`. Each machine's interactive
foreground `claude` started three `RemoteClaudeSession` sessions on the other, so each machine hosted several.
Screenshots of the spawning, of each machine's `claude agents` and `rsap ls`, and of `rsap mesh ls` with a file a
remote session wrote on its own machine are in `evidences/` and the README.

**What was tested but not recorded.** `SendMessage` from a foreground session to its remote sessions and the
replies back across the mesh, in both directions, and a remote session writing a file at a foreground session's
request, were exercised in that run and read from terminal captures. They were not saved as screenshots or
transcripts, and the Codespaces were deleted afterwards. The screenshots do not prove them. They need to be run
again with recording.

Caveats of that run:
- The Codespaces cannot reach each other, so their mesh ports were relayed through the tester's machine.
- The gateway rejected fields Claude Code sends (`thinking`, `output_config`, `context_management`,
  `stop_sequences`, system-role messages), so `tools/stripproxy.py` sat in front of it.
- The first `SendMessage` round got a reply from one of three sessions. For two of them the transcripts show the
  auto-mode safety check failing with HTTP 400 on `stop_sequences`; for the third the cause was not established.
  Replies from all three needed up to five attempts.

## 4. Decisions about removal

- The Python version, `rsap migrate`, the `setup-local.sh` and `setup-remote.sh` shims, the old `on:`/`model:`/
  `agent:` prompt syntax, the v1 requirements and PRD-21 were deleted (D31).
- The hook-latency and same-machine-message-latency targets and every macOS claim were removed.

## 5. Not covered, still open

Waves 3 and 4 (SWIM, replicated registry, relay, revocation, simulation, load tests, observability, an independent
security review), the three missed Wave 2 performance targets (`WAVE2.md`), and recorded runs of the messaging
rounds (section 3). A release made from this slice carries those limits, and the README says so.
