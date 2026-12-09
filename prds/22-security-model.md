# PRD-22: Security model

## Summary

Membership is the only authorization gate (D15): every authenticated mesh member can
message every entity and spawn sessions on every machine. That is a deliberately flat
trust model, so the perimeter must be strong and the blast radius of a compromised member
must be understood and bounded where it can be without adding policy.

## Motivation

A mesh member can make another machine run `claude --bg` with an arbitrary prompt in
`auto` permission mode. That is remote code execution by design. The document states
this plainly and lists what protects it.

## Trust boundaries

1. **Mesh perimeter:** mTLS with a mesh CA (PRD-04). Outside it: nothing is reachable.
2. **User boundary on a machine:** UDS sockets 0600 and a bearer token on the loopback hook
   port. Other local users cannot reach the daemon. Anything running as the same user can.
3. **Claude session boundary:** a spawned session has the permissions of `--mode`
   on its machine. RSAP does not sandbox Claude.

## Threats and mitigations

| Threat | Mitigation |
|---|---|
| Network attacker joins the mesh | Join tokens are short-lived, single-use, CA-pinned (P04-R3/R4) |
| Network attacker reads or alters traffic | TLS 1.3 mutual auth (P04-R6, P06-R2) |
| Stolen machine cert or key | Revocation list gossiped in one round (P04-R7); 90-day cert lifetime |
| CA key theft | Founder-only by default; encrypted signer copies (P04-R2) |
| Rogue member spawns a session on a victim | Accepted by D15 and D27 (no per-machine opt-outs). Visible in logs, the audit trail and `rsap ls`. Revoke is the kill switch |
| Message flood | Per-sender rate limit, bounded queues, spool caps (P08-R9, P09-R7) |
| Prompt injection via a message from another session | Messages are delivered as Claude's own `<cross-session-message from=…>`, and RSAP rewrites `from` so a sender cannot impersonate another entity |
| Sender spoofs another entity's `from` | Router derives the sender from the socket the line arrived on and rewrites `from` itself (P08-R2/R4) |
| Local process abuses the hook port | Loopback bind, bearer token, `Host` check (P14-R3) |
| Shell injection through prompts or names | No shell, argument vectors only (P11-R13); strict alias grammar (P03-R2) |
| Path traversal through alias or machine names | Names are `[a-z0-9_-]`; socket paths are built from validated IDs only |
| Leaking secrets through telemetry | No content in logs or metrics (P18-R2) |
| Spool contents read by another user | Spool and keys 0600 inside a 0700 `RSAP_HOME`; daemon refuses loose permissions (P04-R9) |
| Malicious binary at install time | Checksummed, optionally signed releases (PRD-17) |
| Dependency vulnerability | `govulncheck`, SBOM, minimal dependency list (PRD-02, 17) |

## Requirements

- P22-R1. **Impersonation resistance.** No message may arrive with a `from` that was not
  produced by the destination router for the true ingress entity.
- P22-R2. **No opt-outs (D27).** A machine cannot refuse spawns or cap the permission
  mode a remote spawn uses. The only local switches are `accept_messages_from_ext`
  (non-mesh senders; default true on loopback only) and `discover.enabled` (PRD-10), which
  concern what a machine exposes to the mesh, not what the mesh may do to it. Rate
  limits, resource guards and queue caps stay, because they protect the daemon and do not
  decide who may talk.
- P22-R3. **Audit trail.** Every spawn, stop, revoke, join and alias change is logged with
  actor machine and entity (not payload) and kept 90 days in `audit.log`.
- P22-R4. **Secrets handling.** Tokens and keys are read from files with strict modes,
  compared in constant time, and zeroed where practical.
- P22-R5. **Hardening.** The daemon drops capabilities it does not need, sets
  `PR_SET_DUMPABLE=0`, runs as the invoking user, and the service files use
  `NoNewPrivileges`, `ProtectSystem=strict` and a read-write allow-list on Linux.
- P22-R6. **Threat review** by a person other than the author before 2.0.0 ships. The
  `vulnerabilities-scan` skill is run over the Go tree and its report archived.
- P22-R7. **Plain statement in the README.** "Every machine in a mesh can run code on every
  other machine. Add only machines you trust equally."

## Acceptance criteria

- A forged `from` in a line written to a peer socket is replaced, in a test, with the true
  sender's address at the destination.
- A foreign `Host` header or missing bearer token yields 401 or 421 on the hook port.
- A joiner with a replayed token fails. A revoked member cannot reconnect.
- Fuzzing the flag grammar and alias parser never yields a path outside `peers/`.

## Risks

- The flat model is a real limitation for teams that want separation. If requested later,
  an ACL PRD can add groups on top of the existing identities without changing the
  transport.

## Open questions

- None. Resolved by D27: no per-machine caps.
