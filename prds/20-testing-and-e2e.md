# PRD-20: Testing and end-to-end

## Summary

A layered test strategy: fast unit tests, deterministic simulation of the mesh, fault
injection, and an end-to-end harness that runs real Claude Code against the local gateway
with several machines on one host. It replaces `tests/test_transport.py` and
`tests/e2e.sh`.

## Motivation

A distributed system with durability promises (PRD-09) and an external, undocumented
dependency (`claude --bg`) fails in ways unit tests do not show.

## Requirements

- P20-R1. **Unit tests** per package, table-driven, `-race`, with fakes for `claude`,
  the clock, the network and the filesystem. Package coverage ≥ 80% (router, spool,
  registry, mesh ≥ 90%).
- P20-R2. **Deterministic simulation.** `internal/sim` runs N nodes on a virtual clock
  and a fake network with seeded randomness (drop, delay, duplicate, reorder, partition).
  Properties checked after each run:
  - registry replicas converge; no alias has two live holders;
  - every acknowledged message is delivered at least once, in per-pair order, and
    observed exactly once by the stub receiver outside crash windows;
  - membership converges within the PRD-05 bound.
  Failures print the seed so they replay exactly. Nightly runs 10,000 seeds.
- P20-R3. **Fault injection** on real processes: `SIGKILL` of a daemon mid-burst, `SIGSTOP`
  stalls, disk full, clock jump, truncated spool segment, corrupt frame, expired cert,
  revoked cert, slow-reading receiver.
- P20-R4. **Fuzzing** (`go test -fuzz`) for: frame parser, line parser and `from` rewrite,
  flag grammar, join-token parser, config parser. Corpus checked in. A nightly job
  fuzzes 10 min per target.
- P20-R5. **Golden tests** for the Claude wire formats (cross-session line, session JSON,
  `claude agents --json`, transcript `turn_duration`) taken from the pinned Claude version,
  so a Claude upgrade that changes a format fails a test, not production.
- P20-R6. **Multi-machine e2e** (`tests/e2e.sh`, rewritten, still wiping its WORKDIR so it
  must never be edited while running): three or more machines on one host, each with its
  own `HOME` and `RSAP_HOME`, ports in a reserved range, installed by the real
  installer with `--yes`. Uses Claude Code with `ANTHROPIC_BASE_URL=http://localhost:4000`,
  `ANTHROPIC_AUTH_TOKEN=dummy` and model `gpt-6-luna`. Checks:
  1. mesh forms through one seed; `rsap mesh ls` shows all machines `alive`;
  2. a real foreground `claude -p` calls `RemoteClaudeSession` (`--machine auto` and
     named) and `LocalClaudeSession`, and gets each reply;
  3. exactly one `[REMOTE]` session on the chosen machine's `claude agents`, one
     `[LOCAL]` on the caller's;
  4. `--model`, `--mode`, `--agent` applied and read back from the transcript;
  5. all four D7 pairings by `SendMessage`: fg↔bg, bg↔bg across two other machines,
     unsolicited bg→fg, and fg↔fg between two interactive sessions on two machines;
  6. alias collision rejected; `@alias` resolves everywhere;
  7. stop a machine's daemon, send to its session, restart, message delivered exactly once;
  8. revoke a machine, links drop, it cannot rejoin.
- P20-R7. **Scenario from REQUIREMENTS.md.** The FastAPI URL shortener (≥ 50% coverage) task
  is run through the new path, and the TUI screenshots in `evidences/` are regenerated
  (REQUIREMENTS.md #30, #33, #34).
- P20-R8. **Isolation.** Tests never touch the real `~/.claude.json` or `~/.rsap`. They set
  `HOME` and `RSAP_HOME` to a throwaway directory (existing rule).
- P20-R9. **CI tiers.** PR: unit, race, fuzz smoke (30 s), simulation 200 seeds, lint
  (`go vet`, `staticcheck`, `govulncheck`). Nightly: simulation 10,000 seeds, fuzz 10 min,
  mesh load tests (PRD-19). Manual or weekly with credentials: Claude e2e against
  the gateway (needs `localhost:4000`).
- P20-R10. **Test speed.** PR tier finishes in < 10 min.
- P20-R11. **Compatibility matrix.** The e2e runs against the pinned Claude Code version
  and the latest; the PRD-10/11 version guard decides pass/warn.
- P20-R12. **Python parity tests** (PRD-21) run the old suite's cases against the Go daemon.

## Acceptance criteria

- A seeded simulation failure is reproducible bit-for-bit from its seed.
- Injecting each fault in P20-R3 produces the documented behaviour and no data loss.
- The e2e passes on a clean host and leaves no stray processes.

## Risks

- The e2e depends on a live model gateway and is slower and less deterministic. It is kept
  out of the PR tier, and the simulation carries the correctness load.
- Interactive-TUI screenshots need `tmux` and are manual-assist.

## Open questions

- Whether CI has access to `localhost:4000` at all. If not, the Claude e2e runs on the
  maintainer's machine before each release.
