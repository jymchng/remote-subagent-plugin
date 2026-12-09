# PRD-05: Membership and gossip

## Summary

Machines find each other and detect failures with a SWIM-style protocol (D9). A joiner
needs one seed. The same gossip carries small, eventually-consistent state: machine
metadata, revocations and resource inventory summaries.

## Motivation

No coordinator means no single point of failure, but it requires every machine to learn
who else is alive without O(N²) heartbeats.

## Requirements

- P05-R1. Protocol: SWIM with suspicion, with gossip piggybacked on probes (Lifeguard-style
  local health awareness to cut false positives). Probe interval 1 s, probe timeout 500 ms,
  indirect probes k=3, suspicion timeout scaled by `log(N)`. All configurable.
- P05-R2. **Transport.** Probes and gossip go over the mTLS links of PRD-06 (control
  stream), not UDP, so they inherit authentication and encryption. Direct links are kept
  to every alive peer up to `max_direct_links` (default 64, enough for 50 machines).
- P05-R3. **Seeds.** `~/.rsap/mesh.json` lists seed addresses (from the join token). On
  start a daemon dials seeds until one succeeds, then learns the rest. Seeds are not
  special once joined.
- P05-R4. **Membership state** per machine: `{name, addr(s), incarnation, state
  (alive|suspect|dead|left|revoked), version, resource_summary}`. Merge rule: higher
  incarnation wins; at equal incarnation `dead > suspect > alive`. A machine refutes
  suspicion by bumping its incarnation.
- P05-R5. **Graceful leave.** `rsap down` broadcasts `left`. Its sessions remain in the
  registry as `unreachable` (D14), not removed.
- P05-R6. **Dead vs unreachable.** `dead` after the suspicion timeout. Dead machines are
  retained in the table for `dead_ttl` (default 24 h) so a rejoin with the same identity
  resumes its sessions and drains its spool.
- P05-R7. **Convergence.** A join or failure is known by all 50 machines in ≤ 5 s p99
  under the default parameters, on a LAN RTT ≤ 5 ms.
- P05-R8. **Partitions.** Both sides of a partition keep running. On heal, state merges
  by P05-R4 and the registry by PRD-07.
- P05-R9. **Anti-entropy.** A full state sync with one random peer every 30 s repairs lost
  gossip.
- P05-R10. **NAT and firewalls.** A machine can be dialed only if it advertises a reachable
  address. A machine behind NAT dials out to its seeds and peers, and peers use the
  existing inbound link (links are bidirectional) rather than dialing back.
- P05-R11. mDNS auto-discovery is not in scope (decision: seed plus gossip only).

## Design

- Package `internal/mesh` exposes `Members() Snapshot`, `Subscribe() <-chan Event`,
  `Send(machine, stream)`. The registry and router consume events.
- Gossip payload is a bounded delta list (≤ 1200 bytes/probe, MTU-friendly even over
  TLS), prioritised by recency (least-transmitted first).
- Seeds file is rewritten atomically as the daemon learns healthy peers, so restarts need
  no seed list.

## Interfaces

CLI: `rsap mesh ls` (members and state), `rsap mesh seeds add|rm`.
Metrics: `rsap_mesh_members{state}`, `rsap_mesh_probe_rtt_seconds`, `rsap_mesh_suspicions_total`.

## Acceptance criteria

- Simulation test with 50 in-process nodes and a fake network: random kills and
  partitions converge within the P05-R7 bound; zero false-`dead` over 1 h with 1% packet
  loss.
- A node that is paused for 10 s (`SIGSTOP`) is suspected, then refutes after resume
  without being declared dead if under the suspicion timeout.
- Restarting all daemons at once with only one seed file entry reforms the mesh.

## Risks

- Gossip over TCP has head-of-line blocking. Mitigated by a dedicated control stream with
  priority and its own write queue (PRD-06).
- Large clusters. The 50-machine target is the supported ceiling.

## Open questions

- Whether to adopt `hashicorp/memberlist` or implement SWIM in-tree. Default: in-tree
  (small, over our own transport). Revisit if the simulation shows protocol bugs.
