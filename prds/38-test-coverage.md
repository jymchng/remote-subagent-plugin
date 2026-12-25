# PRD-38: Test coverage above 80%, held by CI

Status: scheduled (Wave 6). Extends PRD-20.

## Summary

CI runs every test under the race detector but does not measure what the tests run. This PRD measures statement coverage of the
whole module, raises it above 80%, and stops it from falling again.

## Motivation

- Nobody can say today which error paths have never run.
- The PRDs of Waves 6 to 9 change delivery, spawning and placement. A measured net under them has to exist first.

## Requirements

- P38-R1. **One number.** CI job `coverage` runs the Go tests with `-coverpkg` over `./cmd/...`, `./internal/...` and `./tools/...`
  and prints coverage per package and in total. A statement counts once, as covered when any test binary ran it. No package,
  file or function is left out of the count.
- P38-R2. **Processes count.** Code that tests run in another process (the real `rsap` in `internal/faults` and in `tests/*_e2e.sh`)
  counts through `go build -cover` and `GOCOVERDIR`, merged with `go tool covdata`.
- P38-R3. **Total above 80%.** The job fails below 80.0%. The job prints the same number without the end-to-end scripts too.
- P38-R4. **No package far behind.** A package under `internal/` with more than 100 statements has at least 70%.
- P38-R5. **Tests that test.** A new test asserts behaviour a user or another package relies on: a result, an error code, a file, a
  message. Calling a function without checking anything does not count as done. Every bug found on the way is fixed, with a
  test that fails without the fix.
- P38-R6. **Fast and stable.** No test sleeps a fixed time to wait for something. The CI job `go` gets at most 3 minutes slower.

## Design

`tools/coverage.sh` runs the measurement, so that CI and a developer (for one package) use the same command. Fakes that exist are
used: `internal/faults/testdata/sink`, `internal/agent/testdata/fakeagent`, `tests/lib` of the end-to-end scripts.

## Interfaces

CI job `coverage`; `tools/coverage.sh [packages]`.

## Acceptance criteria

- The job is green on `dev` with a total of at least 80.0%, and fails when the threshold is set one point above the measured total.

## Risks

- Tests written for a number. R5 is checked in review.

## Open questions

- None.
