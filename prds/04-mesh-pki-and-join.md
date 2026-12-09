# PRD-04: Mesh PKI and join

## Summary

Every link between machines is mutually authenticated TLS (D8). One machine creates the
mesh CA. New machines join with a short-lived token and receive a certificate. Membership
is the only authorization gate (D15), so this PRD is the security perimeter.

## Motivation

The earlier version pinned one server certificate. That does not scale to N machines and
authenticates only one side.

## Requirements

- P04-R1. `rsap mesh init --name <machine>` creates the mesh: an ECDSA P-256 CA key and
  cert (10 y validity), the founder's machine cert, and a random 128-bit `mesh_id`. The
  CA key is stored at `~/.rsap/pki/ca.key` (0600) on the founder only.
- P04-R2. **Any machine can be a signer.** `rsap mesh signer enable` copies the CA key
  (encrypted with a passphrase or a KMS hook) to that machine so joins keep working when
  the founder is offline. Default: founder only. At least one signer must be reachable
  to admit new machines. Existing links are unaffected by signer outages.
- P04-R3. `rsap mesh token [--ttl 15m] [--uses 1]` prints a **join token**:
  `rsap1.<mesh_id>.<seed host:port list>.<secret>.<ca_fingerprint>`. It is single-use by
  default, expires, and is stored hashed by the signer.
- P04-R4. `rsap mesh join <token> --name <machine>` generates a keypair locally (the key
  never leaves the machine), sends a CSR to a seed, which proxies to a signer. The CA
  fingerprint inside the token pins the CA, so the joiner verifies the seed before
  trusting it (no TOFU).
- P04-R5. Machine certificates: ECDSA P-256, 90-day validity, SAN `URI:rsap://<mesh_id>/<machine>`,
  EKU both client and server. The daemon renews automatically at 2/3 of lifetime over an
  existing mTLS link. Renewal failure is logged and surfaces in `rsap status`.
- P04-R6. **Peer verification.** A peer is accepted only if its cert chains to the mesh CA,
  the URI SAN's `mesh_id` matches, the SAN machine name matches the name it claims in the
  hello, and its serial is not in the revocation list. TLS ≥ 1.3 only.
- P04-R7. **Revocation.** `rsap mesh revoke <machine>` adds the cert serial and machine
  name to a signed revocation list (signed by the CA) gossiped mesh-wide (PRD-05) within
  one gossip round. Every daemon closes links to the revoked machine and rejects new ones.
  The revoked machine's name is blocked from rejoining until `rsap mesh unrevoke`.
- P04-R8. A machine name may be re-joined by an operator with `--replace` after revoke.
  Its old sessions in the registry are marked `orphaned`.
- P04-R9. Config and keys live under `RSAP_HOME` (0700). The daemon refuses to start if
  key files are group- or world-readable.
- P04-R10. All crypto uses Go's standard `crypto/*`. No custom primitives.

## Design

- Join protocol is one extra stream type on the peer link (PRD-06), plus a one-shot
  bootstrap listener on the seed that accepts TLS with server-only auth for exactly the
  join call. The token secret authenticates the joiner (HMAC over the CSR).
- The CA signs a monotonically numbered revocation list. Daemons keep the highest-numbered
  list seen and merge on gossip.
- Clock skew: certs are accepted with ±5 min slop; a larger skew is reported by
  `rsap status`.

## Interfaces

CLI: `rsap mesh init|token|join|revoke|unrevoke|signer|ls` (PRD-16).
Wire: `JOIN_REQ{csr, token_hmac}` / `JOIN_RESP{cert, ca_chain, seeds, revocations}`.

## Acceptance criteria

- A joiner with a wrong, expired or reused token is rejected, with no information leak
  on which of the three it was.
- A man-in-the-middle presenting a different CA fails at the joiner.
- After `revoke`, the revoked machine is disconnected from every peer within 5 s on a
  50-machine mesh and cannot reconnect.
- Cert auto-renewal works across a 90-day simulated clock (test with a fake clock).
- The founder's CA key never appears in a log, a metric or a gossip message.

## Risks

- CA key compromise ends the mesh's security. Mitigation: encrypted signer copies, and
  `rsap mesh rotate-ca` as a later PRD.
- Operators sharing tokens in chat. Short TTL and single use limit the damage.

## Open questions

- Passphrase vs OS keychain for signer key protection.
