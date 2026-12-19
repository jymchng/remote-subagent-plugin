# PRD-33: macOS as a full mesh member

Status: proposed (2026-12-19). Extends PRD-10, PRD-15, PRD-17 and PRD-20.

## Summary

Darwin binaries are built and signed, and `install-smoke.yml` installs, re-runs and uninstalls on a macOS
runner, but sessions across machines are untested on macOS and several parts run in a weaker fallback:
discovery cannot check a pid's start time or executable (`internal/discover/proc_other.go`), there is no file
watcher (polling only), and resource numbers come from the non-Linux path. Many developers run Claude Code on a
Mac, so a Mac that can be both a caller and a target, with the same guarantees as Linux, is a large share of the
real audience.

## Motivation

- The most common setup is "my Mac plus a big Linux box". Today the Mac half is outside what is tested.
- The pid-reuse check (P10-R2) is skipped on Darwin, so a recycled pid could be taken for a live session.

## Requirements

- P33-R1. **Process identity without cgo.** On Darwin, read a pid's start time and executable path with
  `sysctl` `kern.proc.pid.<pid>` (`kinfo_proc`, via `golang.org/x/sys/unix.SysctlRaw`) and
  `proc_pidpath`-equivalent `kern.procargs2`, so P10-R2 holds as on Linux. Static build kept (`CGO_ENABLED=0`).
- P33-R2. **File watching.** Use kqueue (`golang.org/x/sys/unix`) on `~/.claude/sessions` and on followed
  transcripts (PRD-24), with the polling fallback kept for other systems.
- P33-R3. **Inventory.** RAM from `hw.memsize` and `vm.page_free_count`/`vm_stat` equivalents via sysctl, load
  from `vm.loadavg`, disk from `statfs`; CPU utilisation from `kern.cp_time`-style counters where available,
  otherwise load-based. Numbers must match `top`/`df` within 5% (test against the commands on the runner).
- P33-R4. **Service.** The launchd agent (`rsap install-service`) restarts on crash, logs to `~/.rsap/log`, and
  survives logout/login of the GUI session; uninstall removes it (already covered by the smoke test).
- P33-R5. **Hardening parity.** What `harden_linux.go` does that has a Darwin equivalent (core dumps off with
  `setrlimit`, umask) is applied; what has none is listed in `rsap doctor`.
- P33-R6. **Cross-OS end to end.** A CI job forms a mesh between the Linux and macOS runners of one workflow (they
  cannot reach each other directly; PRD-32's SSH or outbound-only mode, or a relay through a third runner), spawns
  a session each way with a fake `claude` (`internal/faults/testdata/sink`-style), and checks delivery in both
  directions. A recorded run with real Claude Code against the gateway follows before the README claims support.
- P33-R7. **Docs.** When R6 passes, the README's "Known limits" drops the macOS caveat and the badge text says
  "Linux and macOS"; until then nothing in the README changes.

## Design

- All new code is behind `//go:build darwin` files next to the existing `_linux.go` ones; `_other.go` stays for
  everything else.
- The cross-OS CI job runs nightly, not per pull request (macOS runner cost), plus on pull requests that touch a
  `_darwin.go` file.

## Interfaces

- No new commands or flags. `rsap doctor` gains Darwin-specific checks (launchd agent loaded, kqueue available).

## Acceptance criteria

- `go test ./internal/discover ./internal/inventory` passes on a macOS runner with the new code, including a
  pid-reuse test that fails on the current fallback.
- The cross-OS job (R6) passes three nights in a row.
- A recorded two-machine run (a Mac and a Linux machine) with real Claude Code: spawn both ways and a
  `SendMessage` round trip, kept in `evidences/`.

## Risks

- Claude Code's session file layout may differ on macOS (paths under `~/Library`?); the golden session-file tests
  get Darwin samples first, and `rsap doctor --wire` runs on the macOS runner.

## Open questions

- None.
