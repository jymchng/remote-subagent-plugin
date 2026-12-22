# PRD-30: Fan-out spawns and session groups

Status: proposed (2026-12-19). Builds on PRD-08 (broadcast), PRD-13 (placement) and PRD-24 (wait).

## Summary

Starting N similar sessions takes N Agent calls, each with its own flag block, and addressing "the reviewers"
needs N addresses or a broadcast to everyone (`@all`). This PRD adds a fan-out spawn (one call, N sessions,
spread over machines), named groups that sessions belong to, group addresses for `SendMessage`, and group-wide
wait and stop.

## Motivation

- Fan-out is the main reason to have a mesh, yet each spawn is a separate call the model must get right.
- `@all` and `@machine:<name>` (D25) are the only multi-recipient addresses; neither matches a task.
- Fan-in needs "wait for all of these", which PRD-24 provides per list of addresses; a group gives the list a name.

## Requirements

- P30-R1. **`--count <n>`** (1 to `spawn.max_count`, default limit 16) on a spawn starts n sessions with the same task.
  Aliases are `<name>-1` … `<name>-n` (or generated). With `--machine auto`, placement spreads them: each next
  session is placed with the earlier ones counted as load (`--spread machine` puts at most one per machine).
- P30-R2. **Per-instance input.** `--each "<a>|<b>|<c>"` (or `--each-file <path>` on the caller's machine, one item
  per line) starts one session per item and replaces `{item}` and `{index}` in the task. `--count` and `--each`
  are exclusive.
- P30-R3. **Groups.** `--group <name>` puts the spawned sessions in a group; a fan-out spawn without `--group` makes
  one named after its alias. `rsap group add|rm <group> <addr>...` edits membership. Groups are mesh-wide
  registry objects (PRD-07), named like aliases.
- P30-R4. **Group address.** `SendMessage(to="uds:~/.rsap/peers/@group:<name>.sock")` delivers to every live member,
  each through its paced inbox (PRD-23). Replies come from each member individually.
- P30-R5. **Group operations.** `rsap wait @group:<name> --all|--any`, `rsap stop @group:<name>`, `rsap result
  @group:<name>` (one result per member), and the same via control (`@group:<name> /result`) and MCP (PRD-28).
- P30-R6. **One reply.** A fan-out spawn returns one deny reason listing every session (alias, machine, address,
  first reply if within `--wait`) and the group address; failures of some instances are listed with their codes
  and do not undo the others.
- P30-R7. **Lifetime.** A group with no members left is deleted after `group.gc_after` (default 24 h).

## Design

- Fan-out runs the existing single-spawn path concurrently, bounded by `max_concurrent_spawns` per target machine
  (P11-R3); placement reserves capacity for the whole batch before the first exec so a batch never overfills a
  machine.
- The group socket is a peer socket like `@all`, resolved by the router to the member list at send time.

## Interfaces

- Flags: `--count`, `--each`, `--each-file`, `--group`, `--spread`. CLI: `rsap group add|rm|ls`.
- Address: `@group:<name>`. Config: `[spawn] max_count`, `[group] gc_after`.

## Acceptance criteria

- One Agent call with `--count 4 --spread machine --group review` on a three-machine mesh starts four sessions on
  three machines and returns one reply with four addresses.
- `--each "linux|darwin"` starts two sessions whose tasks contain the right item.
- A `SendMessage` to `@group:review` is seen (PRD-23 `seen`) by each member exactly once.
- `rsap wait @group:review --all` returns after the last member's turn ends.

## Risks

- Large fan-outs are expensive; the count limit and PRD-26 caps bound them.

## Open questions

- None.
