# PRD-13: RemoteClaudeSession

## Summary

A foreground session calls the Agent tool with `subagent_type: "RemoteClaudeSession"`.
The hook picks a mesh machine (named by the model, or chosen by the daemon with `auto`),
asks that machine's spawner to start `[REMOTE] <alias>`, and returns the session's
address. This generalises the one-remote-machine design of today to N machines (D16).

## Motivation

The earlier plugin had a fixed A→B pairing configured by hand. With a mesh, the model
should be able to pick the best machine from a live list, or let the system decide.

## Requirements

- P13-R1. **Trigger.** PreToolUse on `Agent|Task` with `subagent_type` equal to
  `RemoteClaudeSession` (case-insensitive; `remote` also accepted, per REQUIREMENTS.md #9).
- P13-R2. **Flags** (D13, D16–D19): `--machine <name|auto>`, `--name`, `--model`,
  `--mode`, `--agent`, `--cwd`, `--wait`. Same grammar as PRD-12 (defined in PRD-14).
- P13-R3. **Machine choice.** `--machine <name>` must name a live mesh machine, else error
  `machine_unknown` or `machine_unreachable` listing live ones. `--machine auto`, and an
  omitted flag, run the placement algorithm (P13-R4).
- P13-R4. **Placement for `auto`.** Candidates are machines that are `alive`, have
  `claude` installed (inventory flag, PRD-15), pass the resource guard
  (P11-R12), and are not excluded by `--exclude`. Score = weighted free RAM, free disk,
  inverse load and inverse session count (weights configurable, default 0.4/0.2/0.3/0.1).
  Ties go to the lowest RTT, then name. The choice and its reason appear in the reply
  (`placed on gpu1: 31 GiB free RAM, load 0.4`).
- P13-R5. **Optional requirements** for `auto`: `--min-ram 16g`, `--min-disk 50g`,
  `--tag gpu`. Machines carry operator tags (`rsap mesh tag add gpu`). No candidate ⇒
  error `no_machine_fits` naming the closest candidate and what it lacks.
- P13-R6. **Local machine as a candidate.** `auto` may choose the caller's own machine.
  A session that lands on the caller's machine is created exactly as in PRD-12 and
  labelled `[LOCAL]`, and the reply says so. The label always reflects where the session
  runs relative to the caller.
- P13-R7. **Execution.** The caller's daemon sends `RPC Spawn{request, caller_id}` to the
  target machine over an `RPC` stream (PRD-06). The target's spawner (PRD-11) does the
  work and answers with `{id, alias, model, agent, uds_on_target, first_reply?}`. The
  caller's daemon then creates the local peer socket for the new entity (PRD-03) and
  puts the **caller-machine** `uds:` path in the reply.
- P13-R8. **Reservation first.** The alias is reserved mesh-wide (PRD-07) before the
  RPC, and released if the spawn fails.
- P13-R9. **Timeouts.** RPC timeout = `spawn_timeout` + 10 s. If the target dies
  mid-spawn the alias reservation is released and the error is `machine_lost`.
  If the call times out *after* the session started, the registry converges and the
  reply says so, so the model does not spawn a duplicate.
- P13-R10. **Result text** (after `[DO NOT BE ALARMED]`): label, machine, alias, id, model
  and agent read back from the transcript, the `uds:` and `@alias` addresses, and the
  first reply if it arrived within `first_reply_wait`.
- P13-R11. **Parent link.** The caller's entity is recorded as `parent`. The remote
  session's preamble carries the parent's address on *its* machine (a return socket,
  PRD-03 P03-R5), so unsolicited messages to the parent work.
- P13-R12. **Per-call concurrency.** Many Agent calls in one foreground turn may run in
  parallel across machines. The hook handler is fully concurrent. N calls in flight
  produce N independent spawns.
- P13-R13. **Machine list in context.** SessionStart (PRD-14) lists live machines with
  RAM, disk, load, tags and RTT, refreshed by a `rsap machines` call the model can make
  through `SendMessage` to `@rsap` (PRD-14, open question) or the hook on demand.
- P13-R14. **Remote working dir** defaults to `~/rsap-work/<alias>`, created and trusted on
  the target (REQUIREMENTS.md #14).

## Design

```
hook(A) -> POST /v2/hook/pretooluse (loopback) -> parse flags
  -> placement(A's registry+inventory snapshot) -> reserve alias
  -> link.RPC(B).Spawn -> B.spawn.Spawn -> reply
  -> A: peer socket for new entity -> format reply -> deny + reason
```

## Interfaces

Agent call:
```
Agent(subagent_type="RemoteClaudeSession",
      description="builder",
      prompt="--machine auto --min-ram 16g --name builder --model claude-sonnet-5-5\nBuild X …")
```
CLI: `rsap spawn remote [--machine M|auto …] "<prompt>"`. RPC: `SpawnReq/SpawnResp` in proto.

## Acceptance criteria

- With 4 machines, `--machine auto` selects the one with most free RAM (verified against
  a fake inventory) and the reply names the reason.
- `--machine nope` gives `machine_unknown` with the live list.
- Alias collision across two machines in a race yields exactly one session.
- Target killed mid-spawn ⇒ `machine_lost` and the alias is free again.
- Sibling test: session on B messages session on C by alias without the foreground.
- 20 parallel RemoteClaudeSession calls across 4 machines all complete.

## Risks

- The model picks `auto` without understanding load. The reply always shows the reason.
- Inventory staleness (up to 5 s) can mis-place. The target re-checks the resource guard.

## Open questions

- None. `@rsap` is in v2 by D25.

## W2 implementation notes

`internal/rpc` implements the server (`HandleSpawn/Stop/Inventory`), the client over an injected
`Call` transport, and `Place`.

- Security: the server never creates a path a remote caller names. A supplied `Cwd` must be an
  absolute, `..`-free directory that already exists on the receiver, else `bad_request`. Only the
  default `<WorkRoot>/<alias>` (validated alias) is created and passed to `Trust`; caller-named
  directories are never trusted by the server.
- The spawner is always called with Label REMOTE: the caller labelled the session remote.
- Ambiguity: `Call` errors wrapped with `rpc.NotSent` are plain `*TransportError`; any other `Call`
  error during `Spawn` is `*AmbiguousError` (`errors.Is(err, rpc.ErrAmbiguous)`). Stop/Inventory
  never report ambiguity. The link must wrap "no link / not written" failures with `rpc.NotSent`.
- RPC timeout = spawn timeout (60 s) + requested wait (cap 120 s) + 10 s.
- Known limit: the prompt cap is 1 MiB, but the spawner passes the prompt as one argv element and
  Linux caps one argument at 128 KiB, so prompts between about 128 KiB and 1 MiB are accepted and
  then fail as `spawn_failed`. Fixing it needs a spawner change (prompt via file or stdin).
- `Server.Dispatch(ctx, kind, body)` routes a kind to a handler and encodes errors as KindError,
  for in-process use and tests.
