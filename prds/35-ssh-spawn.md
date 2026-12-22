# PRD-35: SSH spawn: sessions on machines that have no RSAP

Status: built (2026-12-22, D32); see "As built". Builds on PRD-11 (spawner), PRD-13 (RemoteClaudeSession), PRD-22 (security), the
SSH carrier of PRD-32 (P32-R4) and the relay (`mesh/relay.go`). D32 (below) is agreed.

## Summary

Today a machine must be set up before a session can run there: run `install.sh`, get a join token from a signer,
join the mesh, install the service. This PRD lets a session spawn a `RemoteClaudeSession` on any machine the caller
can already reach with `ssh`, with no step on that machine. The caller's daemon (the **sponsor**) connects over
SSH, copies its own `rsap` binary across (cached by checksum), starts a small **guest daemon** there in the user's
home, and runs the ordinary spawn over a link carried by the SSH connection. The target needs only `sshd`, a user
account and Claude Code. A guest can later be promoted to a full member over the same connection.

```
claude ─hook─▶ rsap (sponsor) ══ TLS (pinned) inside ssh ══ rsap guest ─▶ claude --bg
                     ▲
    other members ═══╝ (relay through the sponsor)
```

## Motivation

- The set-up step is the largest cost of using RSAP on a new machine: a shell on the target, the installer, a
  token copied between terminals, an open port 7777, a service. For a box used for one afternoon (a cloud VM, a
  colleague's GPU server, a university cluster login node) nobody does it.
- Most developers already have working SSH to those machines (keys, agent, `~/.ssh/config`). SSH already
  authenticates both ends and carries data both ways through NAT and firewalls that block 7777 (PRD-32).
- PRD-32 makes SSH a carrier between machines that are already members. It still needs the target installed and
  joined. This PRD removes that precondition.

## Decision

- **D32. SSH guests.** A mesh member may host sessions on a machine reachable by SSH without that machine joining
  the mesh. The guest is not a mesh member: it holds no mesh certificate, talks only to its sponsor, and the
  sponsor speaks for it (gossip, registry, inventory, relay). Trust in the guest comes from SSH (host key checked by
  `ssh`, the operator's key) plus a certificate pinned over that SSH connection, not from the mesh CA. It touches D8
  (every link is mesh mTLS: the sponsor-guest link is TLS with pinned keys instead) and D4 (a guest depends on one
  sponsor).

## Requirements

### Hosts and choosing them

- P35-R1. **Registered hosts.** `rsap ssh add <name> <dest>` registers a host: `<dest>` is anything `ssh` accepts
  (`user@host`, or a `Host` alias from `~/.ssh/config`; a port is given with `--port`). `<name>` follows the machine
  name grammar (P03-R2) and must not collide with a mesh member's name. `add` makes the first connection in the
  operator's terminal, so `ssh` can ask to accept an unknown host key there (the daemon itself never answers a
  prompt), then runs the probe of P35-R4 and prints its result.
- P35-R2. **Choosing a guest.** In an Agent call or `rsap spawn remote`, `--machine <name>` or `--machine
  ssh:<name>` selects a registered host. The SessionStart machine table (P14-R8) lists registered hosts as rows
  with `transport ssh` and state `cold` (no guest running; inventory unknown), `warm` (guest attached; full
  inventory) or `unreachable`.
- P35-R3. **Ad hoc destinations.** `--machine ssh://[user@]host[:port]` spawns on a host that is not registered.
  It is always allowed from the CLI (a human typed it). From an Agent call it is refused with `ssh_adhoc_disabled`,
  before any `ssh` process starts, unless `ssh.allow_adhoc = true`: otherwise the model could reach every machine
  the operator's keys open. A host used ad hoc is named `ssh-<host>` (sanitised) for its lifetime.
- P35-R4. **Probe.** Before the first bootstrap, and with `rsap ssh test <name>`, the sponsor runs one fixed
  probe script and reads: OS and architecture (`uname -sm`), `$HOME`, free disk in `$HOME`, free RAM, the absolute
  path and version of `claude` as found by the user's login shell (`$SHELL -lc 'command -v claude'`, since a
  non-login SSH command often lacks the `PATH` an installer set), whether `$HOME` allows executing files, and
  whether a guest of this mesh is already running there. Each failure maps to a stable code (P35-R17).
- P35-R5. **`auto` placement.** `--machine auto` never picks a `cold` host (unknown inventory, a slow first
  start). A `warm` guest is a candidate like any member (P13-R4), unless `ssh.hosts.<name>.auto = false`. Per host,
  `auto = "cold"` also allows cold placement, scored after warm candidates.

### Bootstrap

- P35-R6. **Nothing typed on the target.** A spawn on a cold host does, in order, with no input from anyone: start
  the SSH connection (P35-R10), run the probe, make sure the right binary is there (P35-R7), start or attach to the
  guest daemon (P35-R8), pin the link (P35-R11), then send the ordinary `Spawn` RPC (P13-R7). The Agent call's
  reply is the same as for a member (P13-R10), plus one line: `via ssh (guest started, 4.1 s)`.
- P35-R7. **Binary delivery.** The guest runs the sponsor's own version. If the probe's OS and architecture match
  the sponsor's, the sponsor sends its own executable; otherwise it takes the matching asset of the same release
  from its cache, downloading it on first use and checking `SHA256SUMS` (and the cosign signature when `cosign`
  is installed) exactly as `rsap upgrade` does (PRD-17). The file lands in `~/.rsap-guest/bin/<sha256>/rsap`,
  written to a temporary name, checked with the target's `sha256sum` or `shasum -a 256`, made executable, then
  renamed. A later spawn whose checksum is already there sends nothing. Only linux and darwin on amd64 and arm64
  are served (D23); anything else is `ssh_unsupported_platform`.
- P35-R8. **Guest daemon.** `rsap guest serve` runs with `RSAP_HOME=~/.rsap-guest/<mesh-short-id>` (mode 0700;
  the short id is the first 12 hex digits of `mesh_id`, which keeps socket paths under the 104-byte limit of
  macOS), detached from the SSH session (`setsid`, standard streams on `/dev/null`), so it and its sessions
  survive a dropped connection (D14). It opens no TCP port. It listens only on `RSAP_HOME/guest.sock` (0600); the
  sponsor reaches it through `rsap guest attach`, run over SSH, which joins the SSH channel to that socket. It
  writes no service files, changes no shell profile and leaves `~/.claude.json` and `~/.claude/settings.json`
  untouched; folder trust for the session's work dir is set the same way the spawner does it today (P13-R14).
- P35-R9. **What the guest runs.** The guest has the spawner (PRD-11), discovery of its own spawned sessions
  (PRD-10), the router and peer sockets (PRD-08, PRD-03), the spool (PRD-09) and the inventory (PRD-15): enough
  that its sessions message and are messaged exactly as on a member. It has no membership, gossip, join or signer
  code paths, and no hook. Discovery of foreground sessions it did not spawn (D20) is off unless
  `ssh.hosts.<name>.discover = true`, since a guest host is often someone else's machine.

### Connection and trust

- P35-R10. **The SSH process.** The sponsor runs the system `ssh` (`ssh.binary`, default `ssh`) with
  `exec.Command`, an argument vector, `-o BatchMode=yes`, `-o ConnectTimeout=<ssh.connect_timeout>`,
  `-o ServerAliveInterval=15`, the host's `-p` and `-i` if configured, and otherwise the operator's own SSH
  configuration. One long-lived `ssh` process per guest carries the link; spawns after the first are RPCs over it,
  not new SSH connections.
- P35-R11. **Remote commands are constants.** `ssh` joins its arguments into a string the remote login shell
  parses, so the argument-vector rule (P11-R13) does not protect what runs on the target. Every remote command
  is one of three fixed strings compiled into the binary (`exec sh -s` for the probe and upload script, `exec
  <guest-bin> guest serve …`, `exec <guest-bin> guest attach …`), into which only validated tokens are inserted
  (hex checksums, the short mesh id, a path built from `$HOME` by the probe and checked against
  `^[A-Za-z0-9._/-]+$`). Prompts, names, models, flags and environment never appear on an SSH command line or in
  a script: they travel only inside the link, as for a member. A test asserts the full `ssh` argv for every step.
- P35-R12. **Pinned TLS inside SSH.** On first start the guest generates its own ECDSA P-256 key and a
  self-signed certificate and returns the certificate's SHA-256 over the bootstrap channel. The sponsor gives the
  guest, over the same channel, the mesh CA fingerprint and its own machine name. The link then runs the ordinary
  link protocol (PRD-06) over TLS 1.3 inside the SSH pipe: the guest accepts only the sponsor's mesh certificate
  (chained to that CA, name equal to the sponsor, not revoked), the sponsor accepts only the pinned guest
  certificate. The guest certificate is not a mesh certificate, so no other member trusts it and the guest can
  reach the mesh only through its sponsor. SSH protects the bootstrap, TLS protects the link; neither alone is
  relied on for both.
- P35-R13. **SSH credentials.** The daemon may run as a service without the operator's SSH agent. The PreToolUse
  hook (a command hook, run in the caller's environment) passes the caller's `SSH_AUTH_SOCK` path with a spawn
  request; the daemon uses it for that SSH process only and never stores it. A per-host `identity` file is the
  alternative for service-started daemons. Authentication failures surface as `ssh_auth_failed` with `ssh`'s own
  last error line.
- P35-R14. **Reconnect.** When the `ssh` process exits, the sponsor marks the guest `unreachable`, spools messages
  for its sessions (PRD-09) and re-dials with the link's backoff (existing `link.Maintain`). The guest spools in
  the other direction. On reattach, delivery resumes in order with no loss of acked messages (D10). A guest
  daemon that died (reboot) is started again on reattach and re-adopts its running sessions (P11-R9).
- P35-R15. **One sponsor at a time.** A guest serves one sponsor. Another member of the same mesh that attaches
  gets `guest_busy` naming the current sponsor, unless it passes `rsap ssh attach <name> --takeover` (the old
  sponsor's link is closed and it is told). Guests of different meshes on the same account are separate
  (`RSAP_HOME` per mesh).

### Mesh view

- P35-R16. **The sponsor speaks for the guest.** The sponsor gossips a machine record `{name, kind: guest,
  sponsor, transport: ssh}` with the guest's inventory, puts the guest's sessions in the registry, and relays for
  the guest: another member reaches a guest session through the sponsor, and the sponsor-guest step counts as one
  relay hop (two-hop limit unchanged). Aliases, `@all`, `@machine:<name>` and `SendMessage` by `uds:` work as for a
  member. When the sponsor leaves, the guest's record goes `unreachable` and its sessions keep running (D14).
- P35-R17. **Errors.** New stable codes, each with a message the model can act on: `ssh_unreachable`,
  `ssh_auth_failed`, `ssh_host_key_unknown` (with the `rsap ssh add` command that fixes it),
  `ssh_unsupported_platform`, `ssh_adhoc_disabled`, `guest_noexec` (home is mounted `noexec`: set
  `ssh.hosts.<name>.guest_dir`), `guest_bootstrap_failed`, `guest_busy`. Existing codes are reused where they fit:
  `claude_missing`, `claude_unsupported_version`, `resource_exhausted`, `machine_unknown`.
- P35-R18. **Claude Code's credentials.** The guest's sessions use the target's own Claude Code login or
  environment. The sponsor copies its `~/.rsap/claude-settings.json` (the gateway settings) to the guest only when
  `ssh.hosts.<name>.forward_settings = true`, since it can hold a token. PRD-34's `--env` and `--secret-file` work
  unchanged over the guest link. A first turn that fails on authentication is reported as `model_rejected` with the
  API's message (P11-R2), and `rsap ssh test` says when no login was found.

### Lifecycle and clean-up

- P35-R19. **Idle exit.** A guest with no running session and no attached sponsor for `ssh.guest_idle_exit`
  (default 30 min) exits. The binary cache stays.
- P35-R20. **Removal.** `rsap ssh rm <name>` forgets the host. `--purge` first stops the guest's sessions
  (PRD-26 when present, else `claude stop`), stops the guest and deletes `~/.rsap-guest/<mesh-short-id>`, and the
  binary cache when no other mesh's guest uses it. After a purge nothing RSAP wrote is left on the target except
  the sessions' own Claude Code transcripts and work dirs, which are the user's data; the command lists them.
- P35-R21. **Promotion.** `rsap ssh promote <name>` turns a guest into a full member under the same name, over the
  same SSH connection: the sponsor obtains a single-use join token (from itself when it is a signer, else from a
  signer over the mesh, P04-R2), the guest runs `rsap mesh join` through the SSH carrier of P32-R4, the binary moves to
  the normal install location and the user service is installed as `install.sh` does, and the new member re-adopts the running sessions. Entity
  ids do not change (`<name>/<id>`), so addresses held by other sessions stay valid.
- P35-R22. **Audit.** Bootstrap, attach, takeover, promote and purge are written to the sponsor's audit trail
  (P22-R3) with the host's registered name, never the SSH destination or user; spawns on a guest are recorded as
  for a member, with `transport=ssh`.

## Design

- **Carrier.** The SSH carrier of PRD-32 is a `net.Conn` over an `ssh` process's stdin and stdout, killed when the
  link closes. This PRD reuses it with a different remote command (`guest attach` instead of `-W
  127.0.0.1:7777`) and passes it to the link layer through `Options.Dialer`. `link.newConn` already takes a
  `*tls.Conn`; the guest link adds a `VerifyPeerCertificate` that checks the pin (sponsor side) or the sponsor's
  mesh certificate (guest side), so the link code itself does not branch.
- **Bootstrap script.** One POSIX `sh` script, embedded, sent on stdin to `exec sh -s`. It prints a single line of
  `key=value` pairs for the probe, then reads the binary as a length-prefixed blob when asked. No `bash`, `curl`,
  `python` or `sudo` on the target.
- **Guest package.** `internal/guest` holds `serve` and `attach` and wires the existing spawner, router, spool and
  inventory with a single upstream link instead of membership; `internal/sshhost` holds the host table, the probe,
  binary delivery and the SSH process. The daemon's `RemoteClaudeSession` path gains one branch: when the chosen
  machine is a guest, ensure it is attached first.
- **Timings to meet.** Cold spawn on a LAN, binary not cached: ≤ 15 s plus the Claude start time. Cached binary,
  guest not running: ≤ 3 s plus Claude. Warm guest: the same as a member plus one SSH round trip.

```
spawn(machine=gpu1, kind=ssh)
  -> sshhost.Ensure(gpu1): ssh up? -> probe -> binary present? (else upload) -> guest serve/attach -> TLS pin
  -> rpc.Spawn over guest link -> guest spawner -> claude --bg -> reply via sponsor
```

## As built

Where this differs from the text above and below:

- **Host table (R1).** `~/.rsap/ssh-hosts.json`, written by `rsap ssh add` and `rm`, instead of `[ssh.hosts.*]` in
  `config.toml`: commands change it while the daemon runs, and `config.toml` is the operator's file. Only the four
  scalar settings are in `[ssh]`.
- **`rsap ssh add` connects first** and registers nothing when that fails (`--no-probe` skips it). It asks the way the
  daemon will, without questions; on a terminal, an unknown host key or a passphrase then gets a second, interactive try.
- **The agent socket (R13)** is kept in the daemon's memory, never on disk, because a link that breaks needs it again. A
  daemon that restarts without one tries again with the next spawn, `test` or `attach`.
- **The guest is the ordinary daemon** in a mode of its own (`daemon.GuestMode`): no hook server, no TCP port, no discovery
  unless asked, one accepted peer. Its home is `<base>/<first 12 hex digits of the mesh ID>`; its sessions work in
  `<base>/work-<same>`, which a purge leaves alone.
- **What a guest may say (R16).** Its host may be hostile. The sponsor accepts from it only frames about itself and its own
  sessions, signs them, and refuses gossip about members, alias grants and joins. The other members check that such a
  frame comes from the machine they know as its sponsor.
- **One name, one host (R15).** Two members may register the same host under the same name; the second gets
  `guest_busy` or takes over. A host that is another one under a name in use is refused when the guest is to start.
- **Promotion (R21).** On the founder it needs nothing. Elsewhere it needs `--token`, since only the founder makes tokens.
  The join request and its answer pass through the SSH channel as two JSON lines without TLS of their own. The new
  member listens on its loopback address, and the former sponsor keeps an `ssh://` link to it. `~/.rsap` must not exist
  there before. The guest's directory moves there and a link stays in the old place, so that addresses stay valid.
- **Ad hoc hosts** get a name made from the address (`ssh-<host>`), are not offered to other members, and are forgotten
  when their guest has been idle for `ssh.guest_idle_exit`.
- **A host that joins the mesh** disappears from every member's host table.
- **Found on the way:** a held message waited for the slow retry (30 s) when its relay had its link back. This also
  affected PRD-32's outbound-only machines. `mesh/reach.go` now wakes the sender when a path appears.

Tests: `tests/ssh_e2e.sh` (real daemons, real `sshd`), `internal/sshhost` (the script in every `sh` found),
`internal/guest`, `internal/mesh/guest_test.go`, `internal/daemon/guestmode_test.go`, `internal/cli/guest_test.go` (the
arm64 asset from a fake release). Live, 2026-12-22, on a Codespace that had only Claude Code 2.1.355: an Agent call from a
foreground session, messages, a cut `ssh`, and promotion. The first session was ready 20.6 s after the call.

## Interfaces

- Agent call: `--machine gpu1`, `--machine ssh:gpu1`, `--machine ssh://user@host:2222` (if `allow_adhoc`).
- CLI: `rsap ssh add <name> <dest> [--port P] [--identity F] [--auto true|false|cold] [--forward-settings]
  [--discover] [--guest-dir D]`, `rsap ssh ls`, `rsap ssh test <name>`, `rsap ssh attach <name> [--takeover]`,
  `rsap ssh promote <name>`, `rsap ssh rm <name> [--purge]`; `rsap spawn remote --machine ssh:<name>`. Internal,
  run on the target only: `rsap guest serve|attach|status`.
- Config:
  ```toml
  [ssh]
  binary = "ssh"
  allow_adhoc = false
  connect_timeout = "10s"
  guest_idle_exit = "30m"

  [ssh.hosts.gpu1]
  dest = "user@gpu1"
  identity = "~/.ssh/id_ed25519"
  auto = true             # true | false | "cold"
  forward_settings = false
  discover = false
  ```
- Wire: `GuestHello{sponsor, mesh_ca_fp}` / `GuestHelloResp{cert_fp, version, short_id}` on the bootstrap
  channel; the link itself uses the existing message, registry and RPC streams.
- `rsap status` and `rsap mesh ls` show guests with their sponsor and `ssh`; `rsap doctor` checks `ssh` is
  installed and lists registered hosts that fail the probe.

## Acceptance criteria

- `tests/ssh_e2e.sh` (CI, no gateway): an `sshd` on `127.0.0.1` with a throwaway user home and key, a stub `claude`
  on that home's `PATH`, nothing else installed there. `rsap ssh add box …` then `rsap spawn remote --machine
  ssh:box` starts a session; the guest's binary checksum equals the sponsor's; messages pass both ways; a second
  spawn sends no binary (bytes counted on the SSH channel).
- Killing the `ssh` process: the link re-forms within 10 s and no acked message is lost, in both directions.
  Killing the guest daemon: the next attach starts it again and re-adopts the session.
- A prompt with quotes, `$()`, backticks, newlines and `;` arrives intact, and the recorded `ssh` argv of every
  step contains only the three constant commands and validated tokens.
- An Agent call with `--machine ssh://…` and `allow_adhoc = false` fails with `ssh_adhoc_disabled` and no `ssh`
  process is started.
- A third daemon (`tests/w3_e2e.sh` variant) messages the guest's session by alias through the sponsor; stopping
  the sponsor leaves the session running and messages to it spool until the sponsor returns.
- A second sponsor of the same mesh gets `guest_busy`; with `--takeover` it attaches and the first sponsor's link
  closes.
- After `rsap ssh rm box --purge` the target home holds only what existed before, plus the listed transcripts
  and work dirs.
- `rsap ssh promote box` produces a full member named `box`; the session's address from before still receives
  messages.
- Live: a Codespace with Claude Code and no RSAP hosts a session spawned from a foreground session elsewhere
  through `--machine ssh:<name>`, against the test gateway, and the reply reads back the requested model (P11-R6).
- Cross-architecture delivery is covered by a unit test with a local fake release (an arm64 probe answer makes
  the sponsor fetch, verify and send the arm64 asset).

## Risks

- **Reach of the model.** A registered host becomes part of the mesh while its guest is attached, so any member
  can spawn there (D15, D27). Registering a host is therefore an operator act, ad hoc destinations are off for the
  model by default, and `rsap ssh ls` and the audit trail show every guest.
- **Processes left on other people's machines.** Idle exit, `--purge`, and visible names (`rsap guest serve` in
  `ps`, `[REMOTE]` sessions in `claude agents`) limit it.
- **SSH configurations vary.** `ProxyJump`, `ControlMaster`, `Match` blocks and agent forwarding come from the
  operator's own `ssh`, which RSAP runs rather than reimplements; its error lines are shown as they are.
- **Login shells.** The probe relies on `$SHELL -lc` to find `claude`; fish, csh and slow profiles can break or
  delay it. `ssh.hosts.<name>.claude_path` overrides it.
- **A single sponsor.** A guest's sessions lose their link to the mesh while the sponsor is down; messages queue,
  nothing is lost, and `--takeover` lets another member that has SSH access step in.
- **Version skew.** The guest always runs the sponsor's version; a sponsor upgrade replaces the guest binary at the
  next attach, and the guest restarts with its sessions untouched.

## Open questions

- Whether a sponsor may install Claude Code on a target that lacks it (proposed: no; the error names the install
  command and the operator runs it).
- Whether `~/.ssh/config` `Host` entries should be importable in bulk (`rsap ssh import`; proposed: yes, opt-in,
  never automatic).
