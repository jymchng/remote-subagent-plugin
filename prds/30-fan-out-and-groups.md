# PRD-30: Fan-out spawns and session groups

Status: implemented (Wave 7), see "As built". Builds on PRD-08 (broadcast), PRD-13 (placement) and PRD-24 (wait).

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
- P30-R4. **Group address.** `SendMessage(to="uds:<peers directory>/group:<name>.sock")` delivers to every live member,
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

## As built

### Groups in a mesh with older machines

- **What travels.** Registry frames are signed, and a machine checks the signature over the fields it knows, so an entity must not get a new
  field. A group is made of ordinary entities: each machine keeps one record per group (`entity.GroupRecord`), a stopped background entity
  whose name says that it has moved and whose `Cwd` holds what this machine says of the group, one line per session: in, or out,
  with a stamp of the hybrid clock.
- **What an older machine sees.** A version that knows `rsap move` takes the record for the trace of a moved session: it does not show it, and passes
  it on with its signature. There is no `group:x.sock` on that machine, so `SendMessage` to it fails there, and `rsap send @group:x` answers
  `unknown_destination`. Its sessions can be members, get the group's messages, and be started by a fan-out, because each session of one is
  an ordinary spawn. Checked with 2.14.0 and 2.15.0 as one of three machines (`GROUPS_OLD` of `tests/groups_e2e.sh`), and once by hand with
  2.14.0 between two new machines. Older versions were not tried.
- **Other ways.** A message kind of its own would not pass through older machines that relay. A list in the gossip, as the inventories are, is not signed.
- **Two machines at once.** A machine writes only its own record. For each session the latest statement of all machines counts, and with equal stamps
  "in" does. Nothing has to be agreed on, and the order in which records arrive does not matter. A group made on two machines at once is one group with the
  members of both, and changes made while a link is down are put together when it is back. A machine that leaves the mesh for good takes its
  statements along.
- **A session that moved** is looked up through its trace. Its old and new address are one member, which gets a message once.
- **R7.** A sweep drops statements that later ones have overtaken, and those about sessions unknown for `group.gc_after`. "Out" is kept until nobody says
  "in" any more, so that a machine that was away does not bring a member back. A stopped session is still a member until its entry is gone.

### Fan-out

- **Refused as a whole**, in this order: the flags, the file of `--each-file` (a regular UTF-8 file of at most 256 KiB, read by the daemon of the caller, relative
  to the caller's directory), `spawn.max_count`, the caller's rights and budgets (`admitAll`, one step for all sessions), and a place for each
  session (`rpc.Batch`).
- **Places.** Each session that is placed adds one to the load and the sessions of its machine and takes 256 MiB, or `--min-ram`, of its free RAM. 512 MiB must
  be left, which the spawner's guard wants to see. An inventory now has `room`: how many sessions may still start under `session.max_running`. An older machine
  does not send it and decides when it is asked.
- **`session.max_running`.** `room` includes the idle sessions that PRD-26 may stop, so a batch that does not fit even then is refused before it has stopped
  anything. One that fits follows the rule of single spawns: each session may stop the one idle longest, whoever started that, and never
  one with `--idle-stop 0`. When somebody else takes the place meanwhile, `--machine auto` tries the next machine, and on a named one that session alone
  fails with `machine_full`.
- **`--spread machine`.** R1 wants at most one session per machine, the first acceptance criterion four on three machines. Built is: no machine gets a second one
  before every other that can take one has one. Up to the number of machines that is R1.
- **The group comes first.** The aliases are in the group before the first session starts, and each is replaced by the ID of its session. If the caller goes away or the
  answer of another machine is lost, whatever runs is in the group by its alias. A calling session is told in a message what started. An alias that is taken
  fails with `alias_taken` for that session, and its holder is not put in the group.
- **Text.** Items go into the task and nowhere else, in one pass. `--each` with a task that has neither `{item}` nor `{index}` is refused.
- **`--repo`** hands over two copies at a time.

### Using a group

- `wait` and `result` put the background sessions of the group in its place when they are called, with those that this machine is just starting. `result` is a wait
  of no time. A group without background sessions is `not_found`.
- `rsap stop` asks as `stop --tree` does. It leaves alone the sessions people opened, and those that members have started.
- **A session that stops a group**, with `@group:x /kill` or the MCP tool, must have started every member that would be stopped (it is their parent) and must not
  be one of them. The daemon decides this (`stopGroup`). Otherwise nothing is stopped: `not_yours` names the members the caller did not start and says what the user
  can run, `bad_request` tells a member that it is one, and a caller without a record gets `caller_unknown`. Only the MCP tool has `force`, for foreign members and
  not for the caller itself.
- **What was checked is what is stopped.** The sessions of the caller's own fan-out that are still starting are part of it, by alias, and the stop waits for them. A member that is
  added after the check goes on, except with `force` and on the command line.
- A stopped member gets no message and is not woken. A member whose machine cannot be reached gets it later, from the spool.
- **Seen.** A line without an ID, as `rsap send` writes it, got a new ID on the machine that delivered it, so `rsap msg` never said `seen` for a session of another
  machine. It keeps its ID now. A machine that has no direct link to the member's still says `written`, as before.
- **The address of a group.** Claude Code 2.1.358 refuses an address with an `@`, does not expand `~` and refuses a symlink. So every socket whose name begins with `@`, and
  every alias, has a second name in the same directory: `group:<name>.sock`, `machine:<name>.sock`, `all.sock`, `rsap.sock` and `alias:<alias>.sock`. They are hard links to the socket, which
  Claude Code takes, and cost neither a listener nor a file descriptor: 1,000 of them take about 50 ms to make. Where the file system has no hard links to
  sockets (tried once, when the daemon starts), each gets a listener instead. No name of a session's socket has a colon or lacks the ID at its end, so none can be the same.
  Every address in a reply, a notice or the text at the start of a session is of this kind, with its whole path. `@group:<name>` stays the form for the command line and for
  `/kill`, `/result` and `/wait`, which take the path of either socket too.
- **Cost for other messages.** The router compares a name with `@group:` where it does with `@all`. A message costs 85 allocations, as before (`BenchmarkPeerMessage`).
- **Tests.** `registry/groups_test.go`, `router/group_test.go`, `rpc/batch_test.go`, `hook/fan_test.go`, `daemon/group_test.go`, `cli/group_test.go`, `mcp/tools_test.go`,
  `daemon/address_test.go`, `peers/peers_test.go`, `tests/groups_e2e.sh`. With real Claude Code only the forms of an address were tried; `tests/w12_groups_e2e.sh` has not passed yet.
