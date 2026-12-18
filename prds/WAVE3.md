# Wave 3: the mesh (as built)

Any machine reaches any other. A joiner needs only one seed.

## Built

| Work | How | Where |
|---|---|---|
| Membership | `gossip` frame (ctrl class): sender's address, the members it knows, their state and incarnation. A machine dials every member it learns, if its name sorts before theirs; the other side waits for the inbound link (P06-R1 tie-break stays as the safety net). First-hand information beats hearsay. | `internal/mesh/gossip.go` |
| SWIM failure detection | One member probed per `ProbeInterval` (1 s, timeout 500 ms); on a miss, k=3 other members probe it indirectly; then `suspect`, then `dead` after a timeout scaled by log2(N). An accused machine refutes by raising its incarnation. Merge: higher incarnation wins; at equal incarnation `left` > `dead` > `suspect` > `alive`. Dead members are kept `DeadTTL` (24 h) so a rejoin resumes. Full member-table swap with one random peer every `AntiEntropyEvery` (30 s). | `internal/mesh/swim.go` |
| Graceful leave | `rsap down` sends `left` before closing; peers show `left` and keep the sessions as `unreachable` (D14). | `gossip.go`, `cli.go` |
| Alias uniqueness (P07-R4) | A spawn first runs a **synchronous reservation round** with the live members (majority of members plus self); a majority refusal returns `alias_taken`; with too few members answering (a partition) it falls back to the local reservation. When a partition heals and two entities hold one alias, every machine picks the same winner (earlier hybrid-clock claim, then the smaller ID) and the loser's owner **renames it `<alias>-<4hex>`** and tells the session by message. | `internal/mesh/aliasquorum.go`, `internal/registry` |
| Hybrid clocks, tombstones (P07-R5, R7) | Claims and owner writes are stamped with a hybrid logical clock that never goes backwards and pulls ahead of any remote stamp it sees (bounded to 24 h). A removed entity stays removed when a stale frame lists it (24 h, pruned); tombstones compare the owner's clock version (`Ver`), so a machine whose wall clock steps back cannot have a new entity ignored. | `internal/registry/hlc.go`, `registry.go` |
| Incarnation (P07-R8) | A restarted daemon bumps its incarnation (persisted in `registry.db`, never below its start time) and re-announces; a frame from a lower incarnation is ignored. | `internal/registry` |
| Relay of messages | With no direct link to the owner, the origin sends the same `deliver` frame through a linked peer (`Hops+1`, max 8, never back); the owner acks end to end. | `internal/mesh/relay.go` |
| Relay of registry | A machine forwards another machine's registry frame tagged `(Epoch, Seq)`; applied only if strictly newer, which also stops loops; refused for ourselves, the sender, revoked, unknown or directly linked machines, and for machines that said `left` or are `dead`. **Signed:** the origin signs each frame with its mesh key and sends its certificate; a relayed frame is applied only if the certificate chains to the mesh CA, names the frame's machine, is not revoked (name or serial) and the signature verifies, so a relay cannot alter or invent another machine's sessions. | `internal/mesh/regrelay.go`, `internal/pki/sign.go` |
| Relay of RPCs | Spawn, stop and inventory go through up to **two** relays when there is no direct link (the frame carries its path: no repeated machine, no third relay, hops must match the path); the relays cannot change the body; `rpc.NotSent` stays accurate (`relay_unreachable` vs `relay_ambiguous`). | `internal/mesh/relayrpc.go` |
| Registry persistence (P07-R8) | `~/.rsap/registry.db` (atomic, 0600) holds the machine's own entities, tombstones and the clock high-water mark; loaded before reconcile; a corrupt or foreign file is moved aside and the daemon starts empty. | `internal/registry/persist.go` |
| Digest anti-entropy (P07-R2) | A two-level Merkle tree per machine: 64 buckets by entity ID and a root. The heartbeat carries one root per machine (over ID, UpdatedAt, status, alias). When roots differ the asker sends the bucket hashes of the owner's signed frame it holds, and only the differing buckets come back; it rebuilds the frame and checks the owner's signature, falling back to the whole frame. | `internal/registry/digest.go`, `internal/mesh/regsync.go` |
| Certificate renewal (P04-R5) | After 60 of 90 days the daemon asks the founder, directly or through one neighbour, for a new certificate for the same key. The request carries the current certificate and a CSR signed with its key, so a carrier needs no trust. `revoke` lists every serial issued. | `internal/pki/renew.go`, `internal/mesh/certrenew.go`, `internal/daemon/certrenew.go` |
| Session limit (P07-R10) | `registry_full` before `claude` starts, at 20,000 sessions in the mesh (`RSAP_MAX_ENTITIES`), counting spawns in progress on that machine. | `internal/spawn/spawn.go` |
| Alias grants on disk | Written to `alias-grants.json` before the reply, restored at start, dropped after two minutes. | `internal/mesh/aliasquorum.go` |
| Revocation | `rsap mesh revoke\|unrevoke`, a CA-signed list of names and certificate serials gossiped mesh-wide. Links to a revoked machine are closed and refused, and its old certificate is rejected by serial even after the name rejoins. | `internal/pki/revoke.go`, `internal/mesh/revoke.go` |
| `--replace` | `rsap mesh token --replace <machine>` lifts the name block for one token (only for a revoked machine); `rsap mesh join <token> --replace` moves the old identity aside. The old machine's sessions are `orphaned` in every registry until the new incarnation announces its own. | `internal/pki`, `internal/cli/mesh.go` |
| Inventory gossip, `--machine auto` | The inventory record rides in gossip; placement uses the cache (fresh < 10 s, stale > 20 s) and makes no RPC while gossip is fresh. Tags: `RSAP_TAGS`. | `internal/daemon/meshspawn.go` |
| `@all`, `@machine:<name>`, `@rsap` | Fan out through `mesh.Send` per entity; `@rsap` answers with the machine table. | `internal/router` |

## Not built, and why (each checked against the PRD text)

- **Relay paths of more than two relays.** P06-R11 specifies one relay hop and "No multi-hop routing"; RSAP goes
  one step further (two relays for RPCs, one for messages), so deeper paths are out of scope.
- **Replay protection for signed relayed frames beyond `(Epoch, Seq)`.** No PRD requires it (PRD-22 asks only that a
  replayed join token fail, which it does). A signed frame cannot be altered; an old one is dropped as older.

## Evidence

- `tests/w3_e2e.sh`: three real daemons (full mesh, `left`, back `up`), run in CI.
- Unit and mesh tests with a mutation check for each behaviour: `internal/mesh`, `internal/registry`, `internal/pki`,
  `internal/daemon` (3 real daemons: gossiped inventory drives placement).
- **The Wave 3 exit run with real Claude Code and `gpt-6-luna`**, recorded in `evidences/w3-claude-e2e.log`
  (`tests/w3_claude_e2e.sh`, one run, first attempt of every check): three daemons (x founder; y and z joined knowing
  only x, so they found each other by gossip). Exactly-once is counted in each receiver's transcript, by sender alias:
  - foreground(x) -> Remote(y): sent 1, received 1; foreground(x) -> Local(x): sent 1, received 1;
  - Remote(y) -> Remote(z): sent 1, received 1; Remote(z) -> Local(x): sent 1, received 1. A `claude -p` foreground
    exits after its turn and cannot receive, so the x Local session stands in for "back to the foreground"
    (the log says so);
  - alias race, against the code with the synchronous alias round (P07-R4): two `rsap spawn remote --name racer1`
    launched together from x (onto y) and from z (onto x). One spawn was refused with `alias_taken`; x, y and z all name
    `y/09e80241` as the only holder, no second session exists, and a message to `@racer1` reached the winner once. The
    script accepts either outcome of a race (a refusal, or both sessions existing with the loser renamed
    `<alias>-<4hex>`); this run produced the refusal. The rename path, the partition fallback and the registry
    tie-break are covered by package and three-daemon tests, not by this live run.
  Earlier runs failed on bugs in the script's own counting and addressing, which were fixed, not retried until green.
- The run used a Messages-API gateway through `tools/stripproxy.py`, which takes `STRIP_API_KEY` so the key stays in
  the proxy's environment and not in any client config or log.
- **Not covered live:** many messages, a real-daemon spawn through two relays, `revoke` then `join --replace`, and SWIM
  probing; these are tested at package level. Wider messaging runs are planned for a later release.

## Exit

The wave's exit text (foreground on X spawns Remote on Y and Local on X, a Y session messages a Z session, Z replies,
all four pairings, an alias race yields one winner) was run live: `tests/w3_claude_e2e.sh`, evidence above. Also
`tests/w3_e2e.sh` (three real daemons: full mesh, `left`, back `up`, run in CI) and the `internal/mesh`,
`internal/registry`, `internal/pki` and `internal/daemon` tests.
