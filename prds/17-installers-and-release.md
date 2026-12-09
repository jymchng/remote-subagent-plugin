# PRD-17: Installers and release

## Summary

RSAP ships as one static `rsap` binary per OS/arch on GitHub Releases (D23). The two
setup scripts become thin: download, verify, place the binary, then call `rsap` to do the
rest. Nothing needs Python or a Go toolchain on a target machine.

## Motivation

The Python installers copy files and need Python ≥ 3.8. A static binary removes that
dependency and makes `curl -fsSL … | bash` reliable (REQUIREMENTS.md #15).

## Requirements

- P17-R1. **Targets:** `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`.
  `CGO_ENABLED=0`, `-trimpath`, version stamped with `-ldflags`. Windows is out of scope.
- P17-R2. **Release pipeline.** A tag `vX.Y.Z` runs GitHub Actions: test (`-race`),
  benchmarks gate (PRD-19), build the four binaries, produce `SHA256SUMS`, sign it
  (cosign keyless or minisign), attach to the Release with generated notes from
  `CHANGELOG.md`. Version in `.claude-plugin/plugin.json` must equal the tag.
- P17-R3. **Scripts** (`scripts/setup-local.sh`, `scripts/setup-remote.sh`, merged into
  one `scripts/install.sh` that keeps the old names as shims for one release):
  1. detect OS/arch;
  2. download the matching binary and `SHA256SUMS` from the Release (pinned version, or
     `--version latest`);
  3. verify the checksum (and signature if `cosign`/`minisign` is present, else warn);
  4. install to `~/.local/bin/rsap` (or `--prefix`) atomically;
  5. check that `claude` is installed, else print install instructions and stop
     (REQUIREMENTS.md #14);
  6. mark the work folders trusted in `~/.claude.json`;
  7. run `rsap mesh init` (first machine) or `rsap mesh join <token>` (others);
  8. run `rsap install-plugin`, `rsap install-service` and `rsap up`;
  9. print the mesh status and the **join token** to copy to the next machine
     (REQUIREMENTS.md #17).
- P17-R4. **Interactive by default**, `--yes` for silent defaults (REQUIREMENTS.md #16).
  All prompts have a flag equivalent: `--name`, `--seed`, `--token`, `--port`,
  `--home`, `--no-service`, `--no-plugin`.
- P17-R5. **Pipe-safe.** `curl -fsSL URL | bash -s -- --yes --token …` works with
  no TTY. Prompts read from `/dev/tty` when it exists, else use defaults or fail with
  a clear message.
- P17-R6. **Idempotent.** Re-running upgrades the binary, never regenerates keys or
  re-inits a mesh, and never drops sessions.
- P17-R7. **Plugin install.** `rsap install-plugin` writes the plugin tree
  (`.claude-plugin/plugin.json`, `hooks/hooks.json` with the per-user port and token
  reference) so `/plugin marketplace add jymchng/remote-subagent-plugin` and
  `/plugin install rsap@rsap` keep working (REQUIREMENTS.md #29). The marketplace
  plugin contains no code except a small shell wrapper that execs `rsap`.
- P17-R8. **Uninstall.** `rsap uninstall [--purge]` stops the daemon and service, removes
  the plugin and the binary, and with `--purge` the mesh state (asks first).
- P17-R9. **Reproducible builds.** Same tag and Go version yield identical checksums
  (verified in CI).
- P17-R10. **Supply chain.** Dependencies are vendored or checksummed (`go.sum`),
  `govulncheck` runs in CI and fails the release on a reachable vulnerability. SBOM
  attached to the Release.
- P17-R11. **No install-time execution of downloaded scripts** beyond the checksummed
  binary.

## Design

`install.sh` is POSIX-ish bash, under 300 lines, with all real logic in Go. The script
knows only how to fetch and verify the binary.

## Interfaces

Release assets: `rsap_<ver>_<os>_<arch>`, `SHA256SUMS`, `SHA256SUMS.sig`, `sbom.json`.
README commands remain `curl -fsSL …/scripts/install.sh | bash -s -- …`.

## Acceptance criteria

- On clean Linux and macOS containers/VMs, the one-line install produces a working
  daemon and `rsap status` is green in < 60 s.
- A tampered binary or checksum aborts the install with exit 1 and leaves the old
  binary in place.
- Running the installer twice changes nothing the second time, other than the binary
  if a newer one exists.
- The README commands are executed in CI against a local fake Release server.

## Risks

- The README's `curl` URLs fetch from the `main` branch (CLAUDE.md): a script change
  reaches users only after a push. A script must stay compatible with the binaries
  it can install (`--version` pinned in the script).
- Signing infrastructure is extra setup. Checksums are mandatory, signatures optional
  in v2.

## Open questions

- cosign vs minisign for the optional signature.

## Installer notes

- `scripts/install.sh` (256 lines) implements P17-R3 to R6. Flags: `--version --prefix --home --name
  --token --listen --host --project --no-service --no-plugin --no-verify-signature
  --skip-claude-check -y/--yes`. `RSAP_REPO`, `RSAP_RELEASE_BASE` (tests) and
  `RSAP_UNAME_S/RSAP_UNAME_M` (tests) are the overrides.
- `latest` is resolved by `releases/latest/download/`; the binary name is then read from
  `SHA256SUMS`. A binary not listed there, or with a wrong hash, aborts before anything is changed.
- cosign (D29) is verified when present, with the `release.yml@refs/tags/v` identity; absent cosign
  prints one warning and continues. minisign is not supported.
- Re-runs only replace the binary. `mesh init` runs only when `$RSAP_HOME/pki/machine.crt` is missing.
- The next-machine command is printed only when this machine holds the CA (it ran `mesh init`, or
  `$RSAP_HOME/pki/ca.key` exists: an assumption about the Go layout) and `--host` was given.
- `setup-local.sh` and `setup-remote.sh` are shims that map `--name --yes --project --listen
  --no-install` and reject the v1 `--host --port --token --cert ...` flags.
- Tests: `bash tests/install_test.sh` (fake rsap, claude, cosign and a local HTTP server).
