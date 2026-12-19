# PRD-32: Reachability: outbound-only machines and SSH transport

Status: proposed (2026-12-19). Extends PRD-04 (join), PRD-05 (membership), PRD-06 (transport) and the relay
(`mesh/relay.go`).

## Summary

A machine joins by dialling the founder's join port (7778) and then expects TCP 7777 to be reachable both ways.
Laptops behind NAT, cloud dev boxes and containers often accept no inbound connections; in the Wave 5 run the
two Codespaces could not reach each other at all and their ports had to be relayed by hand through the tester's
machine. This PRD lets a machine that can only dial out be a full member, and lets any link run inside an SSH
connection when only SSH is open.

## Motivation

- "Every machine must accept TCP 7777" rules out the most common developer machines.
- Relaying through other members already exists for messages, registry updates and RPCs (up to two hops), but a
  member still needs at least one link, and links are only made by dialling a listening peer.
- Many organisations allow only SSH between machines.

## Requirements

- P32-R1. **Outbound-only members.** `rsap mesh join --no-listen` (installer: `--no-listen`) joins without
  advertising an address. The member keeps links it dialled to every reachable member; members that cannot dial
  it reach it through the relay (two-hop limit unchanged). Its gossip record says `listen: none`, so nobody wastes
  probes dialling it.
- P32-R2. **Automatic detection.** At join and every 10 min, a member asks two peers to dial its advertised
  address back (a `ReachProbe` RPC). Unreachable from both: it switches itself to outbound-only and logs it;
  `rsap status` shows `reachable: no (outbound-only)`.
- P32-R3. **Keep-alive.** An outbound-only member's links send a keep-alive every 25 s so NAT mappings stay open;
  a dropped link is re-dialled with backoff (existing link code).
- P32-R4. **SSH transport.** A peer address may be `ssh://user@host[:port]`. The daemon runs the system `ssh`
  client (`exec.Command`, argument vector, `-o BatchMode=yes`) with a `-W 127.0.0.1:7777` stdio forward and runs
  the ordinary mTLS link over that pipe. mTLS stays: SSH is only the carrier, never the authentication of the
  mesh. Join also works over SSH (`--join-via ssh://…`).
- P32-R5. **Joiner prints its reachability.** The command the founder prints, and `rsap mesh ls`, show per member
  `direct`, `relayed via <m>` or `ssh`.
- P32-R6. **Founder outbound-only.** If the founder itself cannot accept connections, `rsap mesh token` refuses
  unless `--join-via ssh://…` or another listening member is given as the join address (`--join-at <member>`).
  That member forwards the join exchange to the founder over the mesh (relay, as for RPCs), so the CA key never
  leaves the founder and tokens are still checked and burned there.

## Design

- The link layer already takes a `net.Conn`; the SSH carrier is a `net.Conn` over the `ssh` process's stdin and
  stdout, with the process killed when the link closes.
- Reach probes reuse the RPC stream; a probe dials with a 3 s timeout and reports only success or failure, never
  the prober's view of the address (no address oracle).

## Interfaces

- Flags: `rsap mesh join --no-listen`, `--join-via ssh://…`, `rsap mesh token --join-at <member>`; installer
  `--no-listen`.
- Config: `[mesh] listen = "none" | "<addr>"`, `[mesh.peers] <name> = "ssh://…"`.

## Acceptance criteria

- `tests/w3_e2e.sh` variant: three daemons where one has its inbound port blocked (network namespace or firewall
  rule in the test); it joins with `--no-listen`, sessions on it spawn and message both others, and `rsap mesh ls`
  shows it relayed.
- Two daemons whose only path is `ssh` to a local `sshd` form a mesh with `ssh://`; killing the ssh process
  re-forms the link within 10 s and loses no acked message.
- Two Codespaces form a mesh with no hand-made tunnels, one of them outbound-only, with a third reachable member.

## Risks

- A mesh where only one member listens depends on it for every relayed path; `rsap doctor` warns when fewer than
  two members listen.
- The SSH carrier depends on the user's SSH configuration (agent, known hosts); errors from `ssh` are shown as-is.

## Open questions

- A public rendezvous relay (for two outbound-only machines with no listening member) would add a central
  component, against D4; proposed: out of scope.
