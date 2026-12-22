# Release slice (decisions D28 to D31)

What was built before Wave 3 so that a user can install the Go version from a release: the release pipeline,
the installer, the plugin install, `rsap upgrade` and `rsap uninstall`. The Python version (v1) and `rsap migrate`
were **deleted, not migrated** (D31, 2026-12-09): nobody used v1, so migration is not a criterion.

This is a record of `v2.0.0-rc2` (December 2026), not of the present release: see `CHANGELOG.md` for what came after.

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

Wave 5 run (2026-12-18): two GitHub Codespaces, Claude Code 2.1.352, model `gpt-6-luna` through the gateway (no
`stripproxy.py` needed any more), auto mode. Both machines were installed with the README's commands (release 2.2.0).
Recorded in `evidences/` and the README: the install and the join; each machine's foreground `claude` starting three
`RemoteClaudeSession` sessions on the other (each replied with the other machine's hostname); `claude agents` on
both and `rsap ls`; a `SendMessage` round trip (a session on beta wrote a file at alpha's request and replied); the
URL shortener built by a session on beta and checked there by the tester with `pytest --cov` (3 passed, 95%).

What the run found:
- **A remote session could not answer a message** unless its task said it would be messaged: Claude Code's auto-mode
  check denied its `SendMessage` reply ("External System Writes"). The work was done, the answer never left. A
  spawned session runs with `RSAP_DISABLE=1`, so it got no SessionStart context. Fixed in #29 (`hook.ReplyNote`);
  checked live with a plain-task session, which then answered. This is very likely what the 2.1.339 run saw as
  replies that needed up to five attempts.
- A daemon upgrade on both machines (`rsap restart` onto a new binary) kept every session and the link.
- Claude Code reports that it cannot set up an "idle subscription" for an RSAP peer socket; messages still flow, the
  sender is only not told when the receiver goes idle.
- The command the founder prints carries no `--yes`, so on a terminal the joiner is asked its questions (P17-R4).

Caveats: the Codespaces cannot reach each other, so their mesh ports were relayed through the tester's machine, and
both ran in one region. Earlier run (Claude Code 2.1.339, 2026-12-10): spawning in both directions recorded,
messaging exercised but not recorded, the gateway behind `stripproxy.py`.

## 4. Decisions about removal

- The Python version, `rsap migrate`, the `setup-local.sh` and `setup-remote.sh` shims, the old `on:`/`model:`/
  `agent:` prompt syntax, the v1 requirements and PRD-21 were deleted (D31).
- The hook-latency and same-machine-message-latency targets and every macOS claim were removed.

## 5. Not covered, still open

Waves 3 and 4 (SWIM, replicated registry, relay, revocation, simulation, load tests, observability, an independent
security review), the three missed Wave 2 performance targets (`WAVE2.md`), and recorded runs of the messaging
rounds (section 3). A release made from this slice carries those limits, and the README says so.
