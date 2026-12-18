# Answers to the owner

Newest first. See "Answers to the owner" in `AGENTS.md`.

## 2026-12-19 01:30 CET

**Question (decisions):** release the new commands as 2.4.0 now; for S6, redesign delivery (a window of messages
in flight per destination machine, group-committed dedup writes and acks, cached spool reads).

**Answer:** 2.4.0 is released from `dev` through `main` (see `PROGRESS.md`). The S6 redesign starts next, on its own
branch, measured on two Codespaces before it merges.

## 2026-12-18 22:00 CET

**Question (from the decisions):** build the PRD-16 commands that do not exist yet.

**Answer:** Built: `rsap machines [--detail]`, `rsap resolve`, `rsap alias set|rm|ls`, `rsap resume`, `rsap tail`,
`rsap spool ls|stats|purge`, `rsap config show`, `rsap completion bash|zsh|fish`, and confirmation for `rsap mesh
revoke` and `rsap spool purge` (on a terminal; `--yes` otherwise, so scripts that revoke must add it). An alias is
changed only on the session's own machine and is reserved across the mesh like a spawn's. `config show` reports the
environment settings and `mesh.json`; the `config.toml` of P16-R4 does not exist yet. Next: the S6 throughput work.

## 2026-12-18 20:10 CET

**Question (decisions):** release 2.3.0 now; accept the 3 h soak; build the PRD-16 commands that do not exist yet,
next; widen the tested Claude Code range to 2.1.352 after `rsap doctor --wire`.

**Answer:** `rsap doctor --wire` passed every wire check against this machine's Claude Code (session files of
2.1.351, binary 2.1.353); the tested range is now 2.1.332 to 2.1.352 (`discover.TestedMax`, with tests that fail on the
old bound), AGENTS.md and PRD-16 say so. The soak criterion is recorded as accepted at 3 h. 2.3.0 is released from
`dev` through `main` with tag `v2.3.0`, but that tag's release workflow failed on a flaky test, so nothing was
published; tags are never moved, so the fix shipped as **2.3.1**, now the latest release (install smoke green on Linux
and macOS; the website shows the new screenshots). The PRD-16 commands come next.

## 2026-12-18 19:40 CET

**Questions:** continue with the next wave; remember to take screenshots; where did the LLM endpoint come from;
replace the website screenshots with the new ones. Decision asked mid-wave: two Codespaces at most, so stop the soak
(the owner chose to stop it).

**Answer:** Wave 5 (release and cutover) is done; its exit is met. The release now runs the benchmark gate against the
previous release and takes its notes from `CHANGELOG.md`; a new workflow runs the README install on clean Linux and
macOS runners (2 s and 5 s to a green status). It found that re-running the installer failed on a running daemon
(fixed, #28). On two Codespaces, both installed with the README commands, Claude Code 2.1.352 started sessions in both
directions, a `SendMessage` round trip was recorded, and a session on the other machine built the URL shortener (3
tests, 95% coverage, checked by me with `pytest --cov`). The run found that a remote session's reply was refused by
Claude Code's auto-mode check because the session was never told it would be messaged (fixed, #29, verified live).
Eleven screenshots replace the old five in `evidences/`, the README and the website, whose renders were regenerated.
The endpoint: the gateway `http://localhost:4000` with model `gpt-6-luna`, as `PRIVATE_RULES.md` prescribes; the
Codespaces reached it through an ssh reverse tunnel (`-R 4000:localhost:4000`), and its settings lived only in their
`~/.claude/settings.json`; both are deleted. The soak was stopped at 3.0 h: flat after warm-up and nothing lost, but
too short for the 12 h rule, so the 24 h soak is still owed. Not released yet.

## 2026-12-18 17:00 CET

**Question:** finish the work left in the previous session's transcript, and ask the owner questions. The owner
answered: release now (do not wait for the 24 h soak), with S6 as a known gap and its redesign after the release; a
soak passes if its last 12 h are flat (RSS growth under 10%, nothing lost, goroutines steady); the margin on a target
is 2x, not 3x.

**Answer:** Re-graded at 2x: S6 (6,082 msg/s against 50,000), S10's idle CPU (2.9% against 2%) and S3's p99 on the
Codespace (41 ms against 20; 7.2 ms on the CI runner) miss; S4, S5 (25 machines), S7 to S9, S11 and S12 are met.
`docs/PERFORMANCE.md` and `prds/WAVES.md` say so. Released 2.2.0: #25 (version, CHANGELOG with the three misses as
known gaps) into `dev`, #26 `dev` into `main`, tag `v2.2.0` on the merge; CI passed on both and the release workflow
published 8 assets, now the latest stable release. The 24 h soak keeps running on the
Codespace (started 14:48 UTC on `04597ec`, the code being released); after 1.2 h summed RSS is 1,008 MiB with one
daemon's live heap nearly flat (47 to 55 MB), which looks like warm-up. Its verdict, by the 12 h rule, goes here and
in `PROGRESS.md` when it ends, and the Codespace is then deleted.

## 2026-12-18 16:19 CET

**Question:** finish the work in the previous transcript (PR #20, the perf subagent's stopped work, the 24 h soak).
The owner added: a result within a 200% margin of its target is acceptable.

**Answer:** Merged into `dev`: #20 (batched delivery), #21 (inotify discovery, start beside reconcile, the nightly
load at the runner's scale), #22 (200 ms settle cap, cached registry digests, the benchmark gate's 20 ns floor), #23
(memory leak found by the 5.5 h soak: each mesh machine worker's context was never released), #24 (docs). Re-measured
on a 4-vCPU Codespace: S3 p99 786 to 41 ms (7.2 ms on CI), S10 idle CPU 12% to 2.9%, S11 1.12 to 0.32 s, S5 25
machines, S6 6,082 msg/s. The 24 h soak started at 14:48 UTC. Decisions asked: the S6 redesign, and the release.

## 2026-12-18 10:45 CET

**Question:** finish the unfinished work of the previous session (Wave 4, whose four implementers stopped on a rate
limit), with at most one subagent besides the integration owner.

**Answer:** Wave 4 is merged into `dev`, done by me and one subagent (performance). Observability, security and
simulation were nearly complete and merged as they were (#13, #12, #16). The integration PR (#17) fixed every
security finding the review had left open in other files (the High ones S-2 and S-4 included), wired the audit trail,
process hardening and the private home, and added fault injection on real daemons: nine faults, which found that a
message to a revoked machine's session was acknowledged and then never delivered (fixed). The first nightly run passed
10,000 simulation seeds and its fuzzing found two parser bugs (fixed). Performance (#15) met the three targets Wave 2
missed (on a Codespace) and added the load test, a benchmark gate and nightly load runs. The Wave 4 exit is not met
in full: throughput, tail latency, idle CPU and start time at 10,000 sessions miss their targets, a 50-machine mesh is
not shown, and a 24 h soak needs a self-hosted runner. Not released: `dev` has not been merged into `main`.
One slip: a docs commit picked up your session transcript file and was pushed in PR #18 (home paths, no keys). CI's
PII check caught it; I closed the PR, deleted the branch and added the file pattern to `.gitignore`, but GitHub keeps
the commit reachable through the closed PR. Decisions for you: a self-hosted runner for the soak, a larger host for S5, and whether the receiver's "delivered"
record may skip fsync.

## 2026-12-18 04:08 CET

**Question:** merge into main and start Wave 4. Then: always run the full suite in CI, never on this machine, as a
rule; have `dev` and `main` branches: feature branches merge into `dev`, then `dev` into `main`, then a tagged release.

**Answer:** Wave 3 is released as 2.1.0, the latest stable release: `wave3-mesh` → `dev` (#10) → `main` (#11) →
tag `v2.1.0`; the release workflow passed. Both rules are in `AGENTS.md` and `CLAUDE.md`, the `dev` branch exists,
and CI runs on pushes to it. One slip: the release PR's `go` job had failed on a flaky test, and the merge and tag went
ahead before I checked. The same commit had passed the full suite in the `dev` push run, and the rerun passed, so
the release contents are tested. The flaky test is fixed in a pull request into `dev`. Wave 4 has started: four
implementers (observability, security, simulation and fuzzing, performance), each on its own branch with a draft
pull request into `dev`.

## 2026-12-17 19:39 CET

**Question:** the website part of the old transcript is done; continue with the rest of the unfinished work.

**Answer:** Certificate renewal and the three Wave 3 gaps (registry digest, session limit, alias grants on disk) are
built, tested and pushed to `wave3-mesh`. Renewal and messaging were also run between two separate machines. A mesh made
with 2.0.0 stops linking 90 days after it was made unless its machines are upgraded first, so this should be released
before 9 March 2027. Next: a pull request, then a release. Wave 4, the recorded messaging runs and the three missed
performance targets are still open.

## 2026-12-17 17:25 CET

**Question:** read the transcript of the earlier sessions and work out where progress stopped.

**Answer:** Work stopped while closing the last three Wave 3 gaps: a Merkle digest per machine (P07-R2), the
`max_entities` cap (P07-R10) and alias grants that survive a restart. The agent doing them failed on an API billing
error, and none of the three is in the code. The sessions then moved on to the website. Before that, Wave 3 had passed
its live run and the full race-detector suite. Also open: machine certificates last 90 days and automatic renewal
(P04-R5) is not built or mentioned in the README's limits; the three missed Wave 2 performance targets; the recorded
messaging runs planned for 2.1.0; Wave 4. Suggested order: the three gaps, certificate renewal, then a pull request.

## 2026-12-17 17:24 CET

**Question:** where does the repository stand; copy the working rules from another project's `AGENTS.md`; then go-ahead
to apply them and push the uncommitted Wave 3 work to a new branch.

**Answer:** The Wave 3 code and the rules are committed and pushed to `wave3-mesh`; `main` is unchanged. `v2.0.0` is the
latest release and does not contain Wave 3. Vet, formatting, the personal-data check and the tests of the four core
packages pass; the full suite has not been run. One hard-coded home path was removed from `tests/w3_claude_e2e.sh`. The
recorded Wave 3 run that the docs cite is not in the repository, because Git ignores `*.log` and the log contains home
paths. Next: open a pull request so CI runs the full checks, then merge and release under a new version. Wave 4
(hardening) has not started.
