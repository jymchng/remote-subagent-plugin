# PRD-03: Identity and addressing

## Summary

Every addressable thing in the mesh is an **entity** with a globally unique ID, an
optional alias, and a `uds:` peer socket path on every machine in the mesh. Native
`SendMessage(to="uds:…")` works unchanged (D5).

## Motivation

Claude Code's `SendMessage` only understands `uds:<path>` addresses. The mesh must make
a socket path on the sender's machine stand for an entity that may live anywhere.

## Entity kinds

| Kind | Example | Origin |
|---|---|---|
| `machine` | `gpu1` | joins the mesh |
| `session` (bg) | `[REMOTE] builder` | spawned by RSAP (PRD-11) |
| `session` (fg) | an interactive terminal | discovered (PRD-10) |

Background and foreground sessions share one namespace. A session has a role attribute
(`fg`, `bg`), a spawner, a parent, and the `[LOCAL]`/`[REMOTE]` label for bg sessions.

## Requirements

- P03-R1. **Entity ID** is `<machine>/<short>`, where `<machine>` is the machine name
  (`[a-z0-9-]{1,32}`, unique in the mesh) and `<short>` is 8 lowercase hex chars (the
  `claude --bg` id for bg sessions, or the first 8 hex of the session UUID for fg).
  Collisions on one machine are impossible (the id is the Claude one).
- P03-R2. **Alias** is `[a-z0-9][a-z0-9_-]{0,31}`, unique mesh-wide (D18). It is set with
  `--name`. A fg session may be given one with `rsap alias set` or by the model with a
  slash command. A collision is rejected with error `alias_taken` naming the holder.
- P03-R3. **Peer socket.** For every entity E that is not on machine M, M's daemon
  creates `~/.rsap/peers/<id-with-slash-as-dash>.sock` (0600) while E is live in the
  registry. Writing a Claude cross-session message line to it sends it to E (PRD-08).
  Machines do **not** mirror sockets for entities on themselves. Those use the
  session's real messaging socket.
- P03-R4. **Alias socket.** `~/.rsap/peers/@<alias>.sock` is a symlink to the entity
  socket. `SendMessage(to="uds:~/.rsap/peers/@builder.sock")` works.
  The SessionStart context tells the model the exact paths (PRD-14).
- P03-R4a. **Well-known sockets (D25).** `~/.rsap/peers/@rsap.sock` is the control entity
  (replies with the live machine table, PRD-14), `@all.sock` fans out to every live
  session and `@machine:<name>.sock` to every session on that machine (PRD-08 P08-R10).
  These names are reserved and cannot be used as aliases.
- P03-R5. **Return address.** The `from` of every delivered message is rewritten to the
  peer socket, on the receiver's machine, that stands for the sender. Replying to
  `from` therefore always works with no knowledge of the mesh (D7, extends existing
  `wire.rewrite_from`).
- P03-R6. **Lifecycle.** A peer socket appears within 500 ms of an entity entering the
  registry and is removed within 2 s of it leaving. A machine marked unreachable keeps
  its sockets (messages spool, D14), and its entities are shown as `unreachable`.
- P03-R7. **Resolution.** The daemon accepts, anywhere an address is expected: an entity
  ID, an alias, `@alias`, `[REMOTE]machine/id` (legacy) or `@machine/id` (legacy).
- P03-R8. **Scale.** 10,000 entities ⇒ at most 10,000 listening sockets per machine
  worst case. **Decided in W0: eager sockets** (`prds/WAVE0.md` section 2: 10,000 sockets
  and accept goroutines cost about 30 MiB and 2.3 s to create, 0.9 s to remove, dial
  p99 under 1 ms). The daemon raises `RLIMIT_NOFILE` to at least 65,536 itself, creates
  sockets from a bounded worker pool, and never blocks routing on creation.
- P03-R9. Unknown destinations return a clear error line on the socket (PRD-08), not a
  silent drop.

## Design

- Entity record: `{id, machine, alias, kind, role, parent, label, pid, socket_path,
  status, incarnation, updated_at}`. It is the registry value (PRD-07).
- The daemon watches registry snapshots and diffs them to create or remove sockets, so
  sockets are an eventually-consistent view with no business logic.
- Name rules mirror Claude Code constraints on `--name` (the `[REMOTE]` prefix is
  added by RSAP and cannot be forged: the prefix is stripped from user input first).

## Interfaces

- Peer socket protocol: the same NDJSON line Claude's messaging socket takes (see
  `rsap/wire.py` `rewrite_from`), so no new client work.
- Admin API (PRD-16): `rsap alias set|rm|ls`, `rsap resolve <addr>`.

## Acceptance criteria

- A message to `uds:~/.rsap/peers/@builder.sock` from any machine reaches the session
  named `builder` wherever it runs.
- A reply to the received `from` reaches the sender.
- Two spawns with the same `--name`, even simultaneously on two machines, give exactly
  one success (PRD-07 serialises aliases).
- Deleting an entity removes its socket within 2 s.

## Risks

- Socket count at scale (P03-R8). Measured in W0 on one host. Re-check on macOS, whose
  default fd limits and unix-socket path length limit (104 bytes) are tighter.
- Alias races across a partition. PRD-07 defines the conflict rule.

## Open questions

- None. Eager sockets decided in W0.
