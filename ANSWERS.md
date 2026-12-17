# Answers to the owner

Newest first. See "Answers to the owner" in `AGENTS.md`.

## 2026-12-17 17:24 CET

**Question:** where does the repository stand; copy the working rules from another project's `AGENTS.md`; then go-ahead
to apply them and push the uncommitted Wave 3 work to a new branch.

**Answer:** The Wave 3 code and the rules are committed and pushed to `wave3-mesh`; `main` is unchanged. `v2.0.0` is the
latest release and does not contain Wave 3. Vet, formatting, the personal-data check and the tests of the four core
packages pass; the full suite has not been run. One hard-coded home path was removed from `tests/w3_claude_e2e.sh`. The
recorded Wave 3 run that the docs cite is not in the repository, because Git ignores `*.log` and the log contains home
paths. Next: open a pull request so CI runs the full checks, then merge and release under a new version. Wave 4
(hardening) has not started.
