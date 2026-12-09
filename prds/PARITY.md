# v1 parity slice (decision D30)

What must exist before a v1 user can move to the Go version. This is a slice of Wave 5 that may be built
before Wave 3. Status as of 2026-12-09: the slice is built and `v2.0.0-rc1` is published (pre-release). What is still open is
listed in section 8 and in the "not verified" notes below.

`prds/parity.md` (lower case) maps each of the 35 v1 requirements to a PRD. This file is the build list
for the slice, and its definition of done.

## 1. Release pipeline (D28, D29; PRD-17)

| Item | State |
|---|---|
| `.github/workflows/release.yml`: tag `vX.Y.Z` runs vet, race tests, govulncheck, builds linux and darwin x amd64 and arm64 on the runners (no local cross-compiling), a reproducible-build check, `SHA256SUMS`, a cosign keyless signature, a CycloneDX SBOM, then `gh release create` | **ran.** The first run failed its build-twice check (`vcs.modified`), fixed with `-buildvcs=false`; the second run published `v2.0.0-rc1` as a pre-release |
| `ci.yml` cross-build job: builds and vets the four targets on every push and pull request | runs and passes |
| Pin action versions to commit SHAs (P17-R10) | done |
| The remote `origin` is `jymchng/remote-subagent-plugin` (D28) | done |
| First real release, to see cosign and `gh release create` work | done: `v2.0.0-rc1`. `cosign verify-blob` against the workflow identity succeeds, `SHA256SUMS` matches all four binaries, and `releases/latest` answers 404 (pre-releases are skipped, as the README says) |

## 2. Installer (PRD-17 P17-R3)

`scripts/install.sh` is written (256 lines, shellcheck clean) and `scripts/setup-local.sh` and
`scripts/setup-remote.sh` are now shims that print a deprecation notice and forward to it, rejecting the old
v1-only flags (`--host`, `--port`, `--token`, `--cert`). `tests/install_test.sh` passes 47 of 47 against a
local HTTP release with a fake `rsap`, `claude` and `cosign`: checksum mismatch and an unlisted binary abort
and leave an existing binary byte-identical, a failing cosign aborts, an absent cosign warns, unsupported
OS/arch and a missing `claude` exit 1, a second run does not re-run `mesh init`, and `curl | bash` works with
no TTY.

**Also run once for real in this session** against a throwaway local release (the real `rsap` binary built
with a version stamp, a real `SHA256SUMS`, served over HTTP, a throwaway HOME): it installed the binary,
trusted the work dir, created a mesh, wrote and registered the plugin, started the daemon, printed the join
command, and left the real `~/.claude.json` and plugin registry untouched. Since then: the README's command was run against the published release, and the installer's cosign path was run
with a real cosign against the real signature. Not exercised: interactive prompts, the shims' download
fallback.

## 3. Go CLI gaps against v1

| v1 | Go now |
|---|---|
| `rsap up/down/serve/status` | built |
| `rsap restart` | **built** (`internal/cli/ops.go`; test checks the daemon pid changes) |
| `rsap ping` | **built**: exit 0 only if every machine in the mesh is up |
| `rsap trust DIR...` | **built**: keeps every other key in `~/.claude.json` and its mode |
| `rsap ask PROMPT` | **dropped**: `rsap spawn local|remote` and the Agent call replace it |
| `rsap configure local|remote` | **dropped**: the mesh is configured by `rsap mesh init|token|join` and `mesh.json` |
| `rsap hook sessionstart|pretooluse` | built |
| prompt `/machines`, `/list` | **built** (`internal/hook/control.go`, `daemon.controlAdapter`) |
| prompt `@[REMOTE]machine/id /kill` and `@alias /kill` | **built**, and it stops sessions on OTHER machines over the mesh (`TestControlCommandsAcrossTheMesh`) |
| prompt `@[REMOTE]machine/id <message>` and the bare form (collect output) | **dropped**: `SendMessage` to the session's `uds:` address replaces both; a follow-up through the Agent tool is no longer supported |
| `on:<machine> model: agent:` first-line syntax | still parses (PRD-14, one release) |
| `rsap install-plugin`, `install-service` | **built**: the plugin has command hooks for both events; the service is a systemd user unit or launchd agent |
| `rsap upgrade`, `uninstall` | **built** (`internal/cli/upgrade.go`): upgrade checks the checksum (and the cosign signature when cosign is installed), runs the new binary once, replaces atomically, refreshes the plugin and restarts the daemon; uninstall keeps `~/.rsap` unless `--purge`. Tested against a local release (`TestUpgrade*`, `TestUninstall*`, `tests/readme_test.sh`) |

## 4. Migration from v1 (PRD-21 P21-R5 to R7)

`rsap migrate [--dry-run] [--rollback]` is built (`internal/migrate`, 47 s of tests with the race detector, a
v1 fixture with a certificate filename that contains a space). Checked by hand on the fixture, with null-safe
hashing after my first check was wrong: a dry run changes nothing, a real run backs up to `backup-v1/` and
creates the Go state, a second run says "already migrated" and changes nothing, and `--rollback` restores the
v1 tree to the identical hash. Deliberate limits: a v1 token and pinned certificate are NOT carried over (the
mesh PKI cannot reuse them), so every old remote joins with a fresh one-time token from the founder; the
`mesh token` lines it prints carry a placeholder address because v1 never recorded machine A's own address.
Not tested against a real v1 install or real `[REMOTE]` sessions.

## 5. Shipping the plugin

`bin/rsap` is now a launcher that runs the Go binary on a machine that has a mesh identity
(`$RSAP_HOME/pki/machine.crt`) and the Go binary installed, and the Python package everywhere else
(`tests/launcher_test.sh`, 8 cases). That is the switch: installing the plugin alone changes nothing for a v1
machine, and `rsap migrate` or `mesh init|join` is what flips it. `hooks/hooks.json` is unchanged and still
calls `bin/rsap`, so the same plugin serves both. `rsap install-plugin` also writes a Go-only plugin to
`~/.rsap/plugin-go` whose hooks call the Go binary directly. `.claude-plugin/plugin.json` is `2.0.0-rc1`, equal to the tag (the workflow enforces it).

## 6. Docs and tests the slice owes

- README: the v2 pre-release section (install, join, migrate, upgrade, uninstall, commands) sits above the v1
  instructions and is marked as a pre-release.
- `evidences/` screenshots (REQUIREMENTS #30, #33, #34): still the Python ones; see section 8.
- `tests/install_test.sh`, `tests/launcher_test.sh`, `tests/readme_test.sh` (runs the README's install, upgrade
  and uninstall and checks every command it names) and the migrate tests exist, and CI runs the three shell suites.
- `AGENTS.md`, `CLAUDE.md`, `REQUIREMENTS.md`: updated for the Go layout.

## 7. Definition of done

On a clean Linux machine, the README's one-line install gives a working daemon in under
a minute; a machine running v1 migrates without losing its running `[REMOTE]` sessions and can roll back;
every row in section 3 is built, replaced and documented, or dropped with a reason; `prds/parity.md` has no
empty row; and the release workflow has produced a signed pre-release that the installer then installed.

## 8. Not covered by this slice

Waves 3 and 4 (SWIM, replicated registry, relay, revocation, simulation, load tests, observability, security
review), the three missed Wave 2 performance targets. A release made from
this slice carries those limits, and the README says so.

Done after `v2.0.0-rc1`: two real Codespaces (separate hostnames), real Claude Code 2.1.339 and `gpt-6-luna`; each
machine's interactive foreground `claude` started three `RemoteClaudeSession` sessions on the other (so each
machine hosted several), exchanged `SendMessage` with them in both directions, and a remote session wrote a file on
its own machine at a foreground's request. Screenshots are in `evidences/` and the README. Caveats: the
Codespaces cannot reach each other, so the test relayed their mesh ports through the author's machine; the
gateway needed `tools/stripproxy.py` (it rejects `thinking`, `output_config`, `context_management`,
`stop_sequences` and system-role messages that Claude Code sends); the first `SendMessage` round got a reply from
only one of three sessions because the auto-mode safety classifier call failed on `stop_sequences`, and all three
replied once the shim stripped it.

Still open: `rsap migrate` has not met a real v1 install; there is no independent security review;
`rsap upgrade` duplicates the download and checksum logic of `install.sh` (they can drift: decided in
favour of a command that needs no script on the machine).
