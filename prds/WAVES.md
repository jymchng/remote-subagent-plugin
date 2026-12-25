# Waves 6 to 9

Scheduled 2026-12-25. Each wave is merged into `dev` and released before the next one starts, so each builds on a tested base. Within a
wave the PRDs are built in parallel, one implementer and one branch each; the last column says who owns the files that two would touch.

| Wave | PRD | Subject | Owns |
|---|---|---|---|
| 6 | 38 | Coverage measured in CI, tests for the packages furthest behind | `.github/workflows/ci.yml`, `tools/`, `*_test.go` of packages no other PRD of the wave owns |
| 6 | 39 | Delivery between machines: less CPU, shorter tail | `internal/{mesh,link,spool,router,wire}`, delivery types of `meshproto` |
| 6 | 26 | Time limits, idle stop, turn budget, cap, `rsap gc` | `internal/{spawn,entity,registry,config,cli,hook}`, `internal/daemon` |
| 7 | 27 | `rsap log`, follow, stuck detection | `internal/spawn/transcript.go`, `peek.go`, new files in `daemon` and `cli` |
| 7 | 30 | Fan-out and groups | `internal/hook/grammar.go`, `internal/router`, `internal/registry`, `internal/rpc` |
| 7 | 40 | Idle cost | `internal/{discover,inventory,mesh}`, timers in `daemon` |
| 8 | 31 | GPUs, labels, queue, affinity | `internal/{rpc,inventory}`, `meshspawn.go` |
| 8 | 34 | Environment, secrets, profiles | `internal/spawn/claude.go`, `internal/config`, new files |
| 8 | 41 | Hook time and context size | `internal/hook/sessionstart.go`, `command.go`, reply texts |
| 8 | 42 | Usage | `internal/spawn/transcript.go`, new files |
| 9 | 33 | macOS as a full member | `*_darwin.go`, nightly workflow |
| 9 | 43 | Spawn templates | `internal/hook/grammar.go`, `internal/config`, new files |
| 9 | 38 | The last packages, gate at 80% | tests, `ci.yml` |

## Rules for every PRD of these waves

- A machine with an older rsap stays a full member. A spawn that needs something new is refused before anything starts there, as
  `--worktree` does it. New fields in signed frames are `omitempty`.
- A new behaviour that stops a session, deletes a file or sends a value to another machine is off until someone asks for it (D35).
- Every requirement has a test. New code has at least 80% statement coverage in its own package's tests.
- Each PRD ends with a section "As built": what was built, where, and what differs from the text above it.
