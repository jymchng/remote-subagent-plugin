# Using RSAP

The full reference behind the [README](../README.md): the options of a spawn, sessions that start sessions, messages,
hosts reached by SSH, and every setting. `rsap <command> --help` describes each command and its exit codes.

## Starting a session

Ask Claude in plain words; it knows these options from the SessionStart hook. You can also give them yourself. They are the
same in both places:

- **In an Agent call** with `subagent_type` `LocalClaudeSession` or `RemoteClaudeSession`, flags come first in `prompt`, then
  the task on a new line:

  ```
  --machine auto --min-ram 16g --name builder
  Build the project in ~/src/app and report the test results.
  ```

- **In a shell**: `rsap spawn local "<prompt>"` or `rsap spawn remote --machine box2 "<prompt>"`.

The new session does not see your conversation, so put everything it needs into the task.

| flag | meaning |
|---|---|
| `--name <alias>` | a name for the session, unique in the mesh; default `<machine>-local-<4 hex>` or `<machine>-remote-<4 hex>` |
| `--model <id>` | the model: an alias or a full ID |
| `--mode <mode>` | permission mode: `auto` (default), `acceptEdits`, `plan`, `default` |
| `--agent <type>` | agent type of the session, such as `Explore` |
| `--with <agent>` | only on the command line: a session of `codex`, `fdx`, `onlybash` or `opencode` instead of Claude Code. In an Agent call the `subagent_type` says it. See [Other coding agents](#other-coding-agents) |
| `--cwd <dir>` | its working directory; it must exist on the machine that runs the session |
| `--wait <secs>` | how long to wait for the first reply: default 20, 0 returns at once, at most 1,700 |
| `--allow-spawn <n>` | let the session start sessions itself, `n` levels deep; default 0, it cannot |
| `--notify <when>` | when the session that started it is told what became of the work: `auto` (default) once the first turn ends, unless the reply already had the answer; `every` after every turn; `off` |
| `--timeout <time>` | stop the session this long after its start, whatever it does, e.g. `2h`; default never ([more](#sessions-that-stop-by-themselves)) |
| `--idle-stop <time>` | stop it when it has had no work for this long, e.g. `30m`; a message wakes it; default never |
| `--max-turns <n>` | stop it after `n` turns, and refuse messages after that; default no limit |
| `--worktree <base>` | give the session a Git worktree and branch of its own, made from `<base>` (`HEAD`, `main`, a commit) of the repository at `--cwd` |
| `--repo <dir>` | give the session a copy of your Git repository, with your uncommitted changes, on whichever machine it runs; `.` is the directory you are in. See [Your repository on another machine](#your-repository-on-another-machine) |
| `--count <n>` | start `n` sessions with the same task. See [Several sessions at once, and groups](#several-sessions-at-once-and-groups) |
| `--each <a>\|<b>\|<c>`, `--each-file <file>` | start one session per item (in quotes), or per line of a file of yours, with `{item}` and `{index}` in the task replaced |
| `--group <name>` | put what is started in this group |
| `--repo-untracked <true\|false>` | with `--repo`: send untracked files too, except those Git ignores. On the command line it takes no value |

Only for a remote session:

| flag | meaning |
|---|---|
| `--machine <name>` | the machine to run on; `auto` picks the one with the most free resources that matches; `ssh:<name>` is a [host reached by SSH](#hosts-reached-by-ssh) |
| `--min-ram <size>`, `--min-disk <size>` | with `auto`: at least this much free, such as `16g` |
| `--tag <tag>` | with `auto`: only machines with this tag (`machine.tags` in their settings) |
| `--exclude <machine>` | with `auto`: not this one |
| `--spread <machine>` | the word `machine`, with `auto` and several sessions: no machine gets a second one before every other that can take one has one |

Some prompts of an Agent call start nothing: `/machines` lists the machines, `/list` the sessions, `@<alias> /kill` stops a
session, `@<alias> /peek` says what it is doing, and `@<alias> /result` and `/wait` read answers (next section).
`@group:<name>` works in place of the alias for `/kill` and `/result`, and in `/wait`. A session can stop a group only when it started every session
that would be stopped and is not one of them. Otherwise nothing is stopped, and the reply names the sessions it did not start.
`@<alias> /fetch` and `@<alias> /move <machine>` are [further down](#your-repository-on-another-machine). Claude also has
most of these as [tools](#tools-for-claude).

## Getting the answer

A spawn waits up to `--wait` seconds for the first answer. After that:

- **The session that started the work is told.** When the new session ends its first turn, its answer (up to 4 KiB of it)
  arrives as a message from that session. `--notify every` does so after every turn, `--notify off` never. What you start
  from a terminal has nobody to tell. The notice survives a restart of the daemon.
- **Read it** at any time, for any background session of any machine:

  ```
  rsap result builder            # the last finished turn; --turn 2 for another one
  ```

- **Wait for it.** `--any` returns with the first one that is done:

  ```
  rsap wait tests docs lint --timeout 30m
  ```

- **See what it is doing:** `rsap peek builder` shows how long the turn has run, the last tool calls and the last text. What
  looks like a password or token is hidden, as far as RSAP can tell.
- **Ask and wait:** `rsap send --wait 120 builder "Did the tests pass?"` prints the answer to that message.

In Claude, the prompts are `@builder /result` and `/wait [any] [SECONDS] tests docs lint` (default 600 seconds).

| state | meaning | `rsap wait` exits |
|---|---|---|
| `working` | a turn is running, or the first has not started | 8, when the time is up |
| `done` | the last turn ended with an answer | 0 |
| `needs_input` | it has stopped to ask something. Answer a question with a message; a permission prompt only at the session itself: `rsap attach <address>` on its machine | 9 |
| `failed` | the last turn ended with an API error | 1 |
| `ended` | the session stopped in the middle of a turn | 1 |

What is said in a foreground session cannot be read this way. Results, notices and `--worktree` need 2.9.0 or later on the
machine that runs the session; `rsap peek`, `--repo`, `rsap fetch`, `rsap cp` and `rsap move` need 2.10.1.

## Several sessions at once, and groups

```
rsap spawn remote --name review --count 4 --spread machine "Review the last commit for bugs."
rsap spawn remote --name port --each "linux|darwin|windows" --repo . "{index}. Port the build to {item} and commit."
rsap wait @group:port
```

The sessions are called `port-1`, `port-2` and so on, and are a group: `port`, or what `--group` says. In Claude it is one
Agent call with the same flags and one reply, which lists every session with its address and the group's address.

- `{item}` and `{index}` (from 1) are replaced as plain text, in the task and nowhere else, and once: an item that contains
  `{index}` stays as it is. The lines of `--each-file` are the items, without blank ones; the file may have 256 KiB. A
  relative path starts at the directory of the caller, on the machine of the caller.
- Every session gets its own time limits, and with `--worktree` or `--repo` its own directory and branch.
- **Refused as a whole**, before anything starts: more than `spawn.max_count` sessions (16), more than a session that calls may
  [still start](#sessions-that-start-sessions), or more than the machines have room for by their free RAM and disk and by
  `session.max_running`. With `auto` each session is placed with the ones before it counted as load.
- After that each session stands alone. One that fails is listed with its error code, and the others run. When the call is broken
  off, what it had begun goes on, and is in the group. A calling session is then told in a message.
- On a machine with `session.max_running`, each new session may stop the one idle longest there, as a single spawn does, also
  one that somebody else started. A message wakes it. `--idle-stop 0` protects a session from this.

A group is a name for sessions, on any machines:

```
rsap group ls
rsap group add reviewers tests lint      # makes the group when there is none
rsap group rm reviewers lint             # the session goes on
rsap send @group:reviewers "Stop at the first bug."
rsap wait @group:reviewers --any         # --all, the default: until the last one is done
rsap result @group:reviewers             # the last answer of each
rsap stop @group:reviewers               # asks first; what they started themselves goes on
```

A session writes to `uds:/<path to your home>/.rsap/peers/group:<name>.sock`; `rsap group ls` shows the address. The message goes to every session of the group that runs, once, and not to the
sender. Each answers for itself. A stopped session does not get it and is not woken. Sessions you opened yourself can be in a group:
they get its messages, and `wait`, `result` and `stop` leave them out.

`rsap stop @group:<name>` stops the sessions of others as well, after asking. Claude can do that only with `force` of the tool `session_stop`, when you
ask for it, and never for a group that it is in itself as a background session. Without `force`, a session that somebody adds
while the group is being stopped goes on.

Groups of the same name made on two machines are one group. When two machines change a group while they cannot reach each
other, both changes count, and for each session the latest one. A session that [moves](#moving-a-session-to-another-machine) stays in its groups. A group is
forgotten a day after its last session is gone from the mesh (`group.gc_after`).

Machines with an older RSAP know nothing of groups. Their sessions can be in one and get its messages, and new ones can be placed there. Only
`@group:<name>` does not exist on such a machine: a session there cannot write to the group.

## Several sessions in one repository

```
rsap spawn local --name fix-login --cwd ~/src/app --worktree main "Fix the login test and commit."
```

`--worktree <base>` gives the session a checkout of its own, `.claude/worktrees/fix-login` in that repository, on a new branch
`rsap/fix-login` made from `<base>`. Sessions then do not touch each other's files or yours. On another machine, `--cwd` must
name the repository there; to send yours along, use `--repo` (next section). The directory needs the same trust as before: `rsap trust` marks a
repository. The worktree and the branch stay when the session stops. Remove them when you have merged the work:

```
git worktree remove .claude/worktrees/fix-login && git branch -d rsap/fix-login
```

## Your repository on another machine

```
rsap spawn remote --machine box2 --name tests --repo . "Run the whole test suite and fix what fails. Commit."
rsap fetch tests
```

`--repo` sends the commits of your repository and your uncommitted changes to the machine of the session, which works in
`~/.rsap/work/<alias>/<repository>` on the branch `rsap/<alias>`. Your changes are uncommitted there too, so `git diff` shows
them. The machine keeps the history, so the next hand-off of the same repository sends only what is new.

`rsap fetch <address>` brings the work back: the commits of the session, and what it has not committed as one more commit
marked `WIP`, as the branch `rsap/<alias>` of the repository you are in (`--into`, `--branch`). Your checked-out branch and
your files are not touched. If your branch of that name has other commits, or is checked out, nothing is changed and you are
told. It works for any background session in a Git repository, not only after `--repo`.

`rsap cp` copies single files and directories, relative to the working directory of the session:

```
rsap cp tests:coverage/report.html .
rsap cp fixtures/ tests:testdata
```

What does not travel:

- files whose names match `workspace.exclude`, by default `.env`, `*.pem`, `*.key` and SSH keys. You are told which. If such
  a file is part of a commit, `--repo` is refused, since the history would carry it. `rsap cp` sends one that you name yourself;
- files that Git ignores, and untracked files unless you ask for them;
- the contents of submodules and Git LFS files; the remotes and other settings of your repository;
- anything over `workspace.max_bytes` (512 MiB). A shallow clone must be completed first (`git fetch --unshallow`).

The copy stays when the session stops; delete the directory when you have fetched the work.

## Moving a session to another machine

```
rsap move builder box3        # or: auto
```

The session goes on there with the same conversation, model, permission mode and alias, and its files go with it: of a Git
repository the commits, the branch and all changes; any other directory as it is. `--cwd <dir>` sends no files and continues in
a directory that exists on the new machine. The new copy is in `~/.rsap/work/<alias>`; the old directory is not deleted.

- Only an idle or stopped background session can be moved. In the middle of a turn it is refused with `session_busy`:
  `rsap wait` for it first.
- Messages that arrive meanwhile wait and are delivered on the new machine. The ID changes with the machine
  (`box2/6a6dc353` becomes `box3/6a6dc353`); the old one keeps working as an address.
- If anything fails, the session stays where it was.
- Files that Git ignores (installed packages, build output) are not sent, and commands it had running in the background end.
  The session is told where it is now.
- Claude Code has a background session make a worktree before it edits a repository that others use too. Such a session takes
  the state of its worktree along. If that has uncommitted changes, the worktree also stays on the old machine, and the session
  can come back there only when you have dealt with it (`stale_session` says how).
- A session that works in your home directory needs `--cwd`. Machines reached over SSH cannot take part.
- Every machine of the mesh needs 2.10.1: older ones do not follow a session that has moved.

## Tools for Claude

The plugin starts an MCP server, `rsap mcp`, with every Claude Code session, those that RSAP started included. Its tools answer
like any other tool: `mesh_machines`, `mesh_sessions`, `session_result`, `session_wait`, `session_peek`, `session_stop`,
`message_status` and `workspace_fetch`. `session_stop` stops only what the session has started itself, unless it is told to
force it. Sessions are still started with the Agent tool. `mcp.enabled = false` turns the server off.

## Sessions that start sessions

A session that RSAP started cannot start others, unless its own start allowed it with `--allow-spawn`:

```
rsap spawn local --name lead --allow-spawn 1 "Review every package. Start one RemoteClaudeSession per package."
```

`lead` can now start workers on any machine; the workers cannot start anything. With `--allow-spawn 2` it could pass
`--allow-spawn 1` on to them, always one level less than it has itself.

| limit | default | setting | refused with |
|---|---|---|---|
| how deep a tree goes; a session you start is at level 1 | 3 | `spawn.max_depth` | `depth_exceeded` |
| running sessions that were started by spawned sessions, per tree | 16 | `spawn.max_tree` | `tree_budget` |
| the same over the tree's life, ended ones included | 64 | `spawn.max_tree_total` | `tree_budget` |

What you start yourself does not count toward the last two. The machine of the caller and the machine that runs the new
session both check, each with its own settings.

- `rsap ls --tree` shows each session under the one that started it.
- `rsap stop --tree <address>` stops a session and all below it, on every machine, the deepest first. Given a foreground
  session, it stops what is below and leaves the session itself.
- A worker's first answer comes back with the spawn or, when that did not wait long enough, as a message.
- Install 2.8.1 or later on every machine of the mesh before you use `--allow-spawn`.
- Sessions on hosts reached by SSH cannot be given the right: the plugin is not there.
- The limits guard against runaway trees. They are not a security boundary: a session can run any command its user can.

## Sessions that stop by themselves

RSAP never stops a session or deletes anything unless you ask for it, with a flag, with `rsap policy`, or with a setting.

```bash
rsap spawn local --name builder --idle-stop 30m "Build it."   # stopped when idle; the next message wakes it
rsap spawn remote --machine auto --timeout 2h --max-turns 5 "Fix the flaky test."
rsap policy show builder
rsap policy set builder --idle-stop 0 --timeout 1h            # 0: never
```

- `--timeout` counts from the start of the session, by the clock on the wall. `--idle-stop` counts from the end of its last turn. A
  session in the middle of a turn, or one that waits for a permission, is not idle.
- After an idle stop the conversation is kept, and a message wakes the session as after `rsap stop`. What it had only in memory, such as
  background shells and watchers, is gone.
- After a time limit or the last turn it takes no more messages: the sender gets `time_limit_reached` or `turn_budget_exhausted`, and
  `rsap resume` fails, until `rsap policy set` gives it more. A new `--timeout` counts from that moment, a new `--max-turns` from the turns
  there have been. A message that arrives while the last turn runs may go unanswered.
- The session that started it gets a message that says why it stopped, unless it was started with `--notify off`. After an idle stop, a
  parent that is itself stopped is not woken for that.
- `rsap ls` shows when a session will be stopped. The policy survives a restart of the daemon, `rsap resume` and `rsap move`.
- `session.default_timeout` and `session.default_idle_stop` are for new sessions started without the flag; the settings of the machine where
  the session runs count. `--timeout 0` and `--idle-stop 0` opt out.
- `session.max_running` limits how many sessions started by RSAP may run on a machine. One more, or one that a message wakes, stops the
  session that has been idle longest. If none is idle it is refused with `machine_full`; with `--machine auto` the next machine is tried.
  Sessions you opened yourself do not count, and one started with `--idle-stop 0` is never stopped for this.
- When the computer slept, the sleep counts for `--timeout` but is not idle time. When its clock is set, all deadlines move along.
- All of this works for the [other coding agents](#other-coding-agents) too.
- A machine with RSAP 2.14.0 or older refuses these flags; upgrade it first.

### Cleaning up

`rsap gc` removes what sessions of this machine left that have been stopped for more than 7 days: their entry in `rsap ls` with the name, and
the work directory.

```bash
rsap gc --dry-run
rsap gc --older-than 30d
```

It deletes only a directory that RSAP itself made for the session under `~/.rsap/work`. It never deletes a directory you gave with `--cwd`,
a transcript, or the directory of a session you stopped with `rsap stop --keep-workdir`. A session whose directory has files that are not
committed, or commits that you have not brought home with `rsap fetch`, is kept, and `rsap gc` names it with the reason. The same goes for
files in a directory without a Git repository. Directories of sessions started by RSAP 2.14.0 or older stay where they are.

Files that Git ignores, such as a `.env`, a local database or `node_modules`, are in no commit, and `rsap fetch` does not bring them either.
They keep a session too, and `rsap gc` names one of them. If you do not need them, `rsap gc --ignored` deletes them with the directory; it gives
up nothing else. Compare `rsap gc --dry-run` with `rsap gc --dry-run --ignored` first.

`session.gc_after = "14d"` does this once a day, never with `--ignored`.

## Other coding agents

A session can be one of Codex, fdx, onlybash or OpenCode instead of Claude Code. The program must be installed and logged in
on the machine that runs the session; `rsap machines --detail` lists what each machine has, and `rsap doctor` checks it.

- In Claude: ask for it ("start a Codex session on box2 that ..."). The types are `LocalCodexSession`, `RemoteCodexSession`, and the same
  with `Fdx`, `Onlybash` and `OpenCode`.
- In a shell: `rsap spawn local --with codex "<prompt>"`, `rsap spawn remote --machine auto --with opencode "<prompt>"`.

After that they are sessions like any other: `send`, `result`, `wait`, `peek`, `stop`, `resume`, `fetch`, `--repo`, `--worktree` and the notice to the
session that started them work as described here, between machines and on SSH hosts too. What differs:

| | Codex | fdx | onlybash | OpenCode |
|---|---|---|---|---|
| version | 0.180.0 or later | 4.0.121 or later | 0.8.137 or later | 1.19 or later, not 2 |
| `--mode` (default: the one in its own settings; fdx: `default`) | `plan`, `auto` | `plan`, `auto`, `acceptEdits`, `default`; `dontAsk` from 4.0.158 | `plan`, `auto`, `acceptEdits`, `default`, `dontAsk` | `plan` |
| `--allow-spawn` | yes | yes | no | yes |
| `--agent` | no | no | no | yes: its own agents |
| a session you opened yourself can be sent messages | yes | yes, from 4.0.157 | yes | if started with a port |

- `--model` takes the names that agent uses.
- Sessions you opened yourself appear in `rsap ls` within about 20 seconds, as `fg`. A message shows in the open terminal and starts a turn there;
  RSAP does not stop them or pass on what is said in them.
  - Codex keeps a session on its background server for a while after you close the terminal. Until then it stays listed, and a message to it is
    answered out of sight, with the permissions it had.
  - fdx before 4.0.157 takes no message while a terminal shows the session, `rsap attach` included. A message from another machine waits until you
    close it; one from the same machine fails and says why. A session keeps the version it was started with until it is stopped.
  - OpenCode can be reached only when it listens: start it with `opencode --port 0`. Its sessions appear after their first message. On a machine
    with other users also set `OPENCODE_SERVER_PASSWORD` for it, since anyone there can connect to the port; RSAP reads it from that process.
- RSAP never answers a question for permission, and starts no session with approvals switched off. `rsap result` and `rsap peek` show that
  a session waits; `rsap attach <address>` opens it in your terminal so that you can answer.
  - fdx has no mode of its own for sessions without a terminal, so without `--mode` it asks before every change and command. `acceptEdits` allows
    changes to files; `auto` also commands, web access and subagents. Commands that fdx calls destructive (`rm -r`) and your own `deny` and `ask`
    rules still count. `dontAsk` declines what your rules do not allow and goes on.
  - onlybash before 0.8.174 asks in a place that its terminal does not show when a *message* started the turn. `rsap result` says so: open the
    session with `rsap attach`, press Esc and ask again there. `--mode auto` avoids most of these.
- onlybash starts in a Git repository only when you have trusted it: run `onlybash trust` in it once. For the copies that `--repo` makes, RSAP
  does that itself.
- They get RSAP's tools from the MCP server `rsap mcp --all`, which RSAP adds for its own sessions only; your configuration
  files are not changed. It has `session_send` and `session_spawn` besides the tools below. Reading and `session_send` are
  allowed from the start, the rest is up to the agent's permission settings. onlybash uses its own `send_message`.
- To give these tools to a session you open yourself, add `rsap mcp --all` as an MCP server to that agent's settings. Messages from
  such a session have no return address, because RSAP cannot know who sent them.
- `rsap spawn` in the shell of such a session is held to the same limits as its tools. onlybash is the exception: RSAP cannot tell
  its shell from yours.
- `rsap move` moves only sessions of Claude Code. On an SSH host, log in to the agent there, or give the host this machine's login: see
  "Hosts reached by SSH".
- `agents.<name> = "off"` in the settings leaves an agent alone; a path there names the program to use.

## Messages

Every session has an address, `uds:…/<machine>-<id>.sock`, which the spawn's reply and `rsap ls` show. Claude passes it to
`SendMessage`. In the same directory, `alias:<alias>.sock` leads to the session with that alias, `group:<name>.sock` to a group,
`machine:<name>.sock` to every session of a machine and `all.sock` to every session of the mesh. Claude Code refuses an address with an `@`,
one that begins with `~`, and one that is a symlink. So give the whole path, and use these names instead of the older ones with an `@`,
which are for scripts. If the path of your home itself has an `@`, set `RSAP_HOME` to a directory without one. In a shell, `rsap send` takes the address, the ID (`box2/6a6dc353`) or the alias (`@builder`). A message to a
stopped session starts it again. A shell has no address of its own, so a session answers it as text: `rsap send --wait 60`
prints that answer.

Claude Code drops messages that reach one session faster than about one a second. RSAP therefore writes to a session at most
once per `delivery.interval` and merges what arrives in between into one message, in order, each part headed by its sender.
`rsap msg <msg_id>` says what became of a message: accepted, queued, written, seen in the transcript, or dropped, and why.

## Hosts reached by SSH

A machine with `sshd`, an account and a logged-in Claude Code can run sessions without an install or a join:

```
rsap ssh add gpu1 user@gpu1
rsap spawn remote --machine gpu1 "Train the model in ~/run and report the loss."
```

- The first session there copies `rsap` to `~/.rsap-guest` and starts a guest daemon, which ends after
  `ssh.guest_idle_exit` without sessions and without its sponsor, the machine that connects to it.
- `rsap ssh add ... --forward-settings` gives the host this machine's `~/.rsap/claude-settings.json` and the logins of the other coding agents
  that the host has (Codex `~/.codex/auth.json`, fdx `~/.fdx/auth/credentials.json`, onlybash `~/.onlybash/auth.json`, OpenCode
  `~/.local/share/opencode/auth.json`). Everybody who can read your files there can use them. They go over SSH when the guest starts or is attached.
  - A login that the host has already, or that has changed there since, is never replaced. `rsap ssh rm --purge` removes what RSAP put there, and names
    a login it left because it was changed.
  - Not given: keys in environment variables or in an agent's settings, and a Codex login kept in the system's keyring.
  - With a login that renews itself (a ChatGPT account), one machine may have to log in again after the other renewed it. An API key has no such limit.
  - A host registered with 2.12.0 or older gets only the Claude settings until you add it again with this option.
- Every machine of the mesh can use a registered host. The host itself gets no mesh certificate.
- Connections use your own `ssh` and its configuration. The host is unreachable while its sponsor is down; messages wait, and
  `rsap ssh attach <name> --takeover` lets another machine with SSH access step in.
- `rsap ssh promote <name>` makes the host a full member. `rsap ssh rm <name> --purge` stops its sessions and deletes what
  RSAP wrote there.
- Claude can name only registered hosts, unless you set `ssh.allow_adhoc = true`.

## Settings

`~/.rsap/config.toml`; every key is optional. `rsap config example` prints a commented file, `rsap config show` every value
and where it came from, and `rsap config check` validates the file. `RSAP_<SECTION>_<KEY>` in the daemon's environment
overrides it. Keys marked "yes" apply with `rsap config reload`, the others after `rsap restart`.

| key | default | reloads | meaning |
|---|---|---|---|
| `machine.name` |  |  | this machine's name (default: the mesh identity, else the hostname) |
| `machine.tags` |  |  | tags this machine advertises (spawn --tag) |
| `claude.bin` | `claude` |  | the claude binary sessions are started with (default: from PATH) |
| `claude.home` |  |  | Claude Code's home: session files, transcripts (default: ~/.claude) |
| `agents.codex` |  |  | the codex program for RemoteCodexSession and `rsap spawn --with codex` (default: from PATH; off: do not use it) |
| `agents.fdx` |  |  | the same for fdx |
| `agents.onlybash` |  |  | the same for onlybash |
| `agents.opencode` |  |  | the same for OpenCode |
| `hook.addr` | `127.0.0.1:47318` |  | loopback address of the PreToolUse http hook |
| `limits.max_entities` | `20000` | yes | spawns are refused once the mesh holds this many sessions |
| `spool.min_free` | `536870912` | yes | bytes of free disk below which the spool refuses messages |
| `delivery.interval` | `1.2s` | yes | least time between two messages written to one session; what waits is merged into one (0s: write at once, never merge) |
| `delivery.max_batch_bytes` | `65536` | yes | largest merged message |
| `delivery.inbox_max` | `1000` | yes | messages that may wait for one session before more are refused |
| `delivery.receipt_ttl` | `24h` | yes | how long `rsap msg` remembers what became of a message |
| `mesh.reach_every` | `10m` |  | how often two machines are asked to dial this one back; when they cannot, it becomes outbound-only (0s: never) |
| `spawn.max_depth` | `3` |  | how deep sessions may start sessions (1: only sessions you started yourself may) |
| `spawn.max_tree` | `16` |  | live sessions started by spawned sessions, per tree |
| `spawn.max_tree_total` | `64` |  | the same over a tree's life, ended sessions included |
| `spawn.max_count` | `16` | yes | sessions that one call may start (spawn --count, --each, --each-file) |
| `group.gc_after` | `24h` | yes | forget a group this long after its last session is gone from the mesh (0: never) |
| `session.default_timeout` | `0` | yes | stop new sessions this long after they were started, like spawn --timeout (0: never) |
| `session.default_idle_stop` | `0` | yes | stop new sessions after this long without work, like spawn --idle-stop; a message wakes them (0: never) |
| `session.max_running` | `0` | yes | sessions started by RSAP that may run here at once: one more stops the one idle longest, or is refused (0: no limit) |
| `session.gc_after` | `0` | yes | once a day, run `rsap gc` for sessions stopped longer than this, such as 14d (0: never) |
| `workspace.max_bytes` | `536870912` | yes | largest hand-off, fetch, copy or move of files; both machines check |
| `workspace.cache_bytes` | `2147483648` | yes | repository history kept from earlier hand-offs, so that the next one is small |
| `workspace.exclude` | `.env,*.pem,*.key,id_rsa*,id_dsa*,id_ecdsa*,id_ed25519*` | yes | file names (patterns) that never leave this machine in a hand-off, fetch, directory copy or move |
| `mcp.enabled` | `true` |  | `rsap mcp` offers its tools to Claude Code sessions; read when a session starts |
| `ssh.binary` | `ssh` |  | the ssh client |
| `ssh.allow_adhoc` | `false` |  | Agent calls may name any ssh://[user@]host, not only registered hosts: a model can then reach every machine your keys open |
| `ssh.connect_timeout` | `10s` |  | how long ssh may take to connect |
| `ssh.guest_idle_exit` | `30m` |  | a guest on an SSH host ends after this long without sessions and without its sponsor (0s: never) |
| `link.weight_reg` | `1` | yes | frames of registry updates per round when every class has frames queued (1 to 16) |
| `link.weight_msg` | `4` | yes | frames of messages per round (1 to 16) |
| `link.weight_rpc` | `2` | yes | frames of spawn/stop calls per round (1 to 16) |
| `link.weight_bulk` | `1` | yes | frames of bulk transfers per round (1 to 16) |
| `log.level` | `info` | yes | debug, info, warn or error |
| `log.payloads` | `false` | yes | log message bodies and prompts (a debug switch: keep it off) |
| `obs.off` | `false` |  | no metrics or trace events (measures what observability costs) |
| `metrics.port` | `0` |  | serve Prometheus metrics on this port (0: off) |
| `metrics.addr` | `127.0.0.1` |  | address of the metrics endpoint (not loopback: bearer token required) |
| `otel.endpoint` |  |  | OTLP/HTTP JSON traces endpoint (empty: off) |
| `upgrade.repo` | `jymchng/remote-subagent-plugin` |  | GitHub repository `rsap upgrade` downloads from |

## Errors

A refused Agent call answers `[RSAP ERROR <code>]`, `rsap spawn` prints `[<code>]`; no session is started. The codes you are most likely to see:

| code | what to do |
|---|---|
| `unknown_flag`, `bad_flag_value`, `empty_task` | correct the call; the message names the flag |
| `alias_taken` | another session of the mesh has this name: choose another |
| `depth_exceeded` | the caller may not start sessions, or not this deep: see [above](#sessions-that-start-sessions) |
| `tree_budget` | the tree is full: stop finished sessions, or let the caller do the rest itself |
| `fan_out_limit` | one call may start `spawn.max_count` sessions |
| `partly_started`, `none_started` | of a call for several sessions: some, or all, did not start; each is listed with its own code |
| `machine_full` | the machine runs as many sessions as `session.max_running` allows, and none is idle: wait, stop one, or use another machine |
| `time_limit_reached`, `turn_budget_exhausted` | the session has used up its `--timeout` or `--max-turns`: `rsap policy set` gives it more |
| `workspace_too_large`, `workspace_excluded`, `no_repository`, `git_missing` | the repository of `--repo` cannot be sent; the message says why |
| `fetch_conflict`, `unrelated_repository` | `rsap fetch` would overwrite work, or this is another repository: use `--branch` or `--into` |
| `bad_path` | `rsap cp` takes only paths inside the working directory of the session |
| `session_busy` | only an idle session can be moved: `rsap wait` for it |
| `move_ambiguous` | the link broke during the move. RSAP goes on asking; `rsap ls` shows where the session is |
| `unsupported` | a machine runs an older RSAP: `rsap upgrade` there |
| `caller_unknown` | the calling session is too new to be known here: try again in a few seconds |

`rsap status` and `rsap doctor` check the daemon, the links and the installed Claude Code version; `rsap tail` shows messages
and spawns as they happen, and `~/.rsap/audit.log` records every spawn, stop, move, hand-off, fetch, copy, join, revocation, alias change, policy change and clean-up.
