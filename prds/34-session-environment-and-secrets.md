# PRD-34: Session environment and secrets

Status: proposed (2026-12-19). Builds on PRD-11 (spawn), PRD-22 (security) and the gateway settings file
(`~/.rsap/claude-settings.json`).

## Summary

A spawned session gets the target machine's environment plus the gateway settings RSAP writes to
`~/.rsap/claude-settings.json`. A task that needs a token the caller has (a package registry token, a cloud
profile, a test database URL) has no way to receive it except in the task text, where it ends up in the
transcript, the spool and possibly the logs. This PRD lets a spawn forward named environment variables and
secret files to the session, kept out of prompts, transcripts, the spool and the audit trail, and gives each
machine named environment profiles.

## Motivation

- Putting a secret in a prompt writes it to three places on two machines; the redaction in PRD-18 only covers the
  daemon's own log.
- Different machines need different settings for the same job (a GPU box needs `CUDA_VISIBLE_DEVICES`, a build
  box a cache path); today the model must explain this in every task.

## Requirements

- P34-R1. **`--env NAME[,NAME]`** forwards the caller's values of the named variables (read from the caller's
  daemon environment or the `[env.forward]` allow-list) to the session's process environment. Names only; the
  model never writes a value. A name not set on the caller fails the spawn with `env_missing`.
- P34-R2. **Allow-list.** Only names matching `env.forwardable` (default empty: nothing is forwardable until the
  operator lists names or patterns like `NPM_TOKEN`, `AWS_PROFILE`) may be forwarded. The SessionStart context
  lists the forwardable names so the model knows what it may ask for.
- P34-R3. **Secret files.** `--secret-file <name>` sends a file the operator registered with `rsap secret add
  <name> <path>` on the caller; on the target it is written with mode 0600 under the session's work dir in
  `.rsap-secrets/<name>` (excluded from PRD-25 fetches), and its path is exported as `RSAP_SECRET_<NAME>`.
- P34-R4. **Never stored.** Forwarded values travel only in the spawn RPC over mTLS, are never written to the
  spool, the registry, the audit trail (which records names, not values) or any log, and are wiped from memory
  after the exec. A wake (`--resume`) needs them again: the target asks the caller's daemon over RPC, which
  re-checks the allow-list; if the caller is gone the session resumes without them and the reply says so.
- P34-R5. **Profiles.** `[env.profile.<name>]` tables in a machine's config set variables for sessions spawned
  there with `--profile <name>`; a machine's profiles are gossiped by name only. `--profile` is a placement filter
  (machines that have it).
- P34-R6. **Clean-up.** Secret files are deleted when the session stops (PRD-26) and at daemon start for sessions
  no longer running.

## Design

- The spawner already builds the `claude` command's environment (`RSAP_DISABLE=1`, settings path); forwarded and
  profile variables are added there, profile first, forwarded last.
- The `SpawnRequest` wire type gains an `env` field that `meshproto`'s logging and the trace events skip; a test
  asserts that no log line, trace event or spool record contains a forwarded value.

## Interfaces

- Flags: `--env`, `--secret-file`, `--profile`. CLI: `rsap secret add|rm|ls`.
- Config: `[env] forwardable`, `[env.profile.<name>]`.

## Acceptance criteria

- With `NPM_TOKEN` forwardable, a Remote session spawned with `--env NPM_TOKEN` prints the token's SHA-256 equal to
  the caller's; `grep` of the target's `~/.rsap` and transcript for the value finds nothing but the session's own
  output.
- `--env HOME` with an empty allow-list fails with `env_not_forwardable` before any RPC.
- A secret file is present during the session and gone after `rsap stop`.

## Risks

- Forwarding hands a secret to every machine the caller picks; that is inside the trust model (members are
  equally trusted, README), and the allow-list keeps it explicit.
- The session can still print the secret into its own transcript; RSAP cannot prevent what the model does with it.

## Open questions

- None.
