# Wave 4: security (PRD-22) results

What was built for PRD-22 (P22-R1 to R7), the threat review of the Go tree, and the evidence. Every
number below is from a real run on the development machine (Linux, Go 1.27.4 for tests, the pinned
go1.26.12 toolchain for `govulncheck`) or from CI on the pull request.

## What was built

| Requirement | Where | Evidence |
|---|---|---|
| P22-R1 impersonation resistance | tests: `internal/router/security_test.go`, `internal/peers/security_test.go`, `internal/daemon/security_impersonation_test.go` (two real daemons) | a forged `from`, tag and `from-name` are replaced by the true sender at the destination, on one machine and across two daemons; an unknown writer becomes a fresh ext entity; the destination comes from the socket, not the line |
| P22 acceptance: hook port | `internal/hook/security_test.go` | 11 raw-HTTP cases (no token, empty bearer, Basic, token in query or another header, DNS-rebinding Host, foreign Host, wrong port, absolute-form URI to a foreign host, HTTP/1.0 without Host) all answer 401 or 421 and never reach the spawner |
| P22 acceptance: replayed token, revoked member | `internal/pki/security_test.go`, `internal/mesh/security_revoke_test.go` | a replayed token fails over the real TLS join; a revoked member that restarts gets no link to any member (the test fails when the mesh's revoked-name check is removed) |
| P22 acceptance: fuzzing | `FuzzSecurityGrammarNeverYieldsAPathOutsidePeers` (hook), `FuzzSpawnArgsNeverInjectAFlag` (spawn), plus the existing `FuzzNames` (peers) and `FuzzParseCall` (hook) | 60 s each, no failure: hook grammar to socket path 39,665 executions, spawn argument vector 23,780 executions |
| P22-R3 audit trail | `internal/audit` | one JSON line per spawn, stop, mesh init, token, join, renew, revoke, unrevoke, replace, received revocation list, alias grant, alias cancel and alias rename; actor machine and entity; never a prompt, line, secret or hash (tested by searching the file for them); `audit.log` 0600, symlink refused, rotated daily to `audit-YYYYMMDD.log`, archives deleted after 90 days |
| P22-R4 secrets | `internal/pki` | key and token files are opened with `O_NOFOLLOW` and checked with `fstat` on the open file (no stat-then-read race), capped at 1 MiB; key PEM and DER buffers, the token secret after `NewToken`, the join request line and secret after `HandleJoin`, and the marshalled join request after it is sent are zeroed; every secret comparison is constant time (list below) |
| P22-R5 hardening | `internal/daemon/harden_linux.go`, `scripts/install.sh` | `PR_SET_DUMPABLE=0` (tested in a child process: 1 before, 0 after, a process it starts is dumpable again), ambient capabilities cleared, a non-root daemon that holds capabilities drops them, root is reported; the installer writes a systemd drop-in with `NoNewPrivileges=true`, `ProtectSystem=strict` and a read-write allow-list, checked by `systemd-analyze verify`; `RSAP_HOME` is created 0700 |
| P22-R6 threat review | this file | findings below; `govulncheck` result below |
| P22-R7 README statement | report to the integration owner | text: "Every machine in a mesh can run code on every other machine. Add only machines you trust equally." |

The audit trail lives in `<RSAP_HOME>/audit.log`. Several processes write to it (the daemon, and on
the founder `rsap mesh revoke|unrevoke|token`), so each record is one `O_APPEND` write of one line and
the file is opened per record. A record:

```json
{"ts":"2026-12-18T03:12:09Z","op":"spawn","result":"ok","machine":"alpha","actor_machine":"beta","actor_entity":"beta/0123abcd","target":"alpha/89abcdef","alias":"worker","mode":"plan","model":"claude-sonnet-5-5"}
```

## Threat review

Reviewed: mTLS configuration, join, renewal, revocation, relay signatures, spool permissions, the hook
server, argument vectors to `claude`, path building, the admin socket, peer sockets and the router.
Severity is for this project's trust model (D15: every member is trusted with remote code execution;
trust boundary 2: anything running as the same user is trusted).

| ID | Severity | Finding | State |
|---|---|---|---|
| S-1 | High | **Join under a name in use.** `HandleJoin` checked only the revocation list, so any token holder could join as the founder or as a live member and get a valid certificate naming it: it could then accept links meant for that machine, sign registry frames as it and send messages as its sessions. | Fixed in `internal/pki/join.go`: the name must not be the founder's and must have no unrevoked issued serial; a refusal for the name does not spend the token. `TestJoinRefusesANameInUse` fails without the fix. |
| S-2 | High | **A remote sender the registry does not hold is guessed from the line's path.** `router.submit` falls back to `senderFor(from)` when `Envelope.Sender` is not in the registry. The `from` of a line from another machine is written by that machine, so a member can send a line, from one of its own new (not yet synced) entities, whose `from` is the socket path of a session on the destination: the line is then delivered as that LOCAL session. Ext senders are never replicated, so this path is taken for every ext sender too. Reproduced with a router test. | Fixed at integration (`internal/router/router.go`): a sender the registry does not hold is named by the ID the mesh vouched for, never by the path. `TestSecurityUnknownRemoteSenderIsNotGuessedFromThePath` fails without the fix. |
| S-3 | Medium | **The spool, dedup and registry rely on the home's mode.** pebble and `os.CreateTemp` create files 0644 under the usual umask and they hold message lines. `daemon.New` uses `MkdirAll(home, 0700)`, which does not tighten an existing directory, and the installer's `mkdir -p "$RSAP_HOME/work"` created the home 0755. | Fixed: the installer creates the home 0700, and `daemon.New` calls `SecureHome` (`TestNewMakesTheHomePrivate` fails without the call). |
| S-4 | High | **A relay can forge the origin of a message.** For a relayed `deliver` the owner checks only that the claimed origin is a known machine and owns the claimed sender. Any member can therefore deliver to C a line "from" a session of B (prompt injection under another session's name, against P22-R1), and can relay lines "from" a revoked machine (a revoked machine stays "known"). Registry frames are already signed when relayed; delivery frames were not. | Fixed at integration (`internal/mesh/deliver.go`, `internal/meshproto`): a deliver frame sent through a relay is signed by its origin over every field but Hops (the trace ID rides outside the signature too); the owner verifies chain, name and revocation and refuses a revoked origin. `TestSecurityRelayCannotForgeTheOrigin` fails without the check. A relayed frame from an older build is refused and stays queued at its origin until that machine is upgraded. |
| S-5 | Low | **Join listener serves one connection at a time** with a 15 s deadline: an unauthenticated client that opens connections and sends nothing delays every join by 15 s per connection. | Fixed at integration (`internal/daemon/meshwire.go`): each join connection is served on its own, at most 8 at once, with a 10 s deadline, and closed when the daemon stops. `TestSilentJoinConnectionsDoNotBlockAJoin`: 1.5 s with the fix, 30.6 s (failed) without. |
| S-6 | Low | `hook.LoadToken` follows a symlink at `hook.token` (it checks the mode of the target). Same user only. | Fixed at integration: `hook.LoadToken` opens with `O_NOFOLLOW` (`TestLoadTokenRefusesASymlink` fails without it). |
| S-7 | Low | Peer sockets do not authenticate the writer (no `SO_PEERCRED` check), so a process of the same user can send as any local session by naming that session's socket in `from`. Inside trust boundary 2, documented in the router's package comment; such a process can also write to the session's own Claude socket directly. | Accepted (documented). |
| S-8 | Info | A relayed spawn, stop or inventory RPC reaches the target as a request from the relay (the link proves only the relay). The target's audit record names the relay machine as the actor. Under D15 the relay could have asked directly. | Accepted (D15); the audit actor comes from the link. |
| S-9 | Low | An identity that was never saved (a joiner before `Save`) used the relative path `pki/revoked.json`, a file in the working directory. | Fixed in `internal/pki/revoke.go`, tested (the test fails without the fix). |
| S-10 | Low | `readKeyFile` checked the path's mode and then read the path again (a swap in between was read), followed symlinks, and the key PEM stayed in memory. | Fixed (see P22-R4), tested. |
| S-11 | Info | Remote spawns may ask for any permission mode, `bypassPermissions` included, and any existing directory as cwd (a directory the user has not trusted fails with `not_trusted`; the RPC server trusts only its own work dir). | Accepted (D27). Visible in the audit trail (`mode`). |
| S-12 | Info | The join port answers anyone with the founder's certificate chain, which names the mesh id and the founder. Nothing else is served before a valid token. | Accepted. |
| S-13 | Info | `rsap mesh token` prints the token on stdout and again on stderr; a service that captures stderr keeps a bearer secret (single-use, 15 min by default). | Fixed at integration: the token is printed once, on stdout; the stderr hint says `<the token above>` (`TestMeshTokenOnlyOnStdout`). |
| S-14 | Info (not security) | The alias-rename notice (`daemon/meshspawn.go`, `aliasRenamed`) writes `&lt;cross-session-message ...&gt;` with HTML escapes into the content, so the session receives literal escaped text and its from/from-name are not rewritten. | Fixed at integration: the notice is a real `<cross-session-message>` tag (`TestRenamedLoserIsToldByMessage` now parses it). |
| S-15 | Info | `peers` writes a `line_too_long` error line on a peer socket for an oversize line; AGENTS.md says peer sockets never write a reply (Claude then reports a timeout). Availability only. | Fixed at integration: an oversize line is logged and the connection closed, nothing written back (the peers test now requires that). |

Not findings (checked): TLS 1.3 only, client certificates required and verified against the mesh CA
only, the mesh id pinned in the SAN, revocation by serial checked in `VerifyConnection` (which also
runs on resumed sessions), hostname verification replaced by full chain verification; join tokens are
single-use, stored as sha256, compared in constant time, CA-pinned; renewal needs the certificate's
key and refuses revoked names and serials, before and after recording the serial; revocation lists are
CA-signed, versions only grow and the v1/v2 digests cannot be confused (a v2 list stripped of serials
does not verify); relayed registry frames are signed and verified; `claude` is run with argument
vectors only, values that could be flags are refused and a prompt starting with `-` follows `--`
(fuzzed); socket names are built from validated IDs and aliases with a last-line `checkName` (fuzzed);
the hook port binds loopback only and checks Host before the token.

### Secret comparisons in the tree

| Place | Secret | How |
|---|---|---|
| `internal/hook/server.go` `guard` | hook bearer token | `subtle.ConstantTimeCompare` (length is not secret: 64 hex) |
| `internal/pki/token.go` `consumeToken` | sha256 of the join token secret | `subtle.ConstantTimeCompare` over every record, no early exit |
| `internal/pki/join.go` `Join` | CA fingerprint (public, compared in constant time anyway) | `subtle.ConstantTimeCompare` |
| `internal/pki/tlsconf.go` `JoinClientTLS` | CA fingerprint | `subtle.ConstantTimeCompare` |

Signatures (revocation lists, signed frames, certificates) are verified with `ecdsa.VerifyASN1` and
`x509`; no secret is compared with `==` or `bytes.Equal` anywhere in the tree. Outside the files this
area owns, the only secret comparison is the hook token in `internal/hook/server.go`, which is already
constant time.

### govulncheck

- With the pinned toolchain (`GOTOOLCHAIN=go1.26.12 govulncheck ./...`, what CI and releases use):
  **No vulnerabilities found.**
- With the development machine's local Go 1.27.4: 4 standard-library vulnerabilities reachable
  (GO-2026-7052, GO-2026-7051, GO-2026-7049, GO-2026-7038), all fixed in Go 1.27.5. They concern a
  binary built locally with that Go, not a release.

The `vulnerabilities-scan` skill named in P22-R6 is not available in this environment; this review,
`govulncheck` and `staticcheck` stand in for it. P22-R6 also asks for a review by a person other than
the author: this file is the review of code written by other agents, and the fixes above need a
second reader when they are merged.

## Service sandbox: what it changes for sessions

The systemd drop-in applies to every process of the service, including the `claude` sessions the
daemon starts. With it:

- sessions can write only under the user's home, `/tmp`, `/var/tmp`, the runtime directory,
  `RSAP_HOME` and the directories given with `--project`; a project elsewhere (for example
  `/workspaces/...` in a Codespace, or `/srv/...`) is read-only until it is added to the drop-in;
- `sudo` and other setuid programs do not gain privileges (`NoNewPrivileges`);
- in a user unit, `ProtectSystem` makes systemd run the service in a user namespace, which needs
  unprivileged user namespaces in the kernel.

`--no-harden` installs the service without the drop-in (and removes an earlier one). A daemon started
with `rsap up` is not sandboxed.
