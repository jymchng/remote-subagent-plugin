package cli

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// exitMeaning is P16-R5's table, as `--help` prints it.
var exitMeaning = map[int]string{
	ExitOK:         "ok",
	ExitGeneric:    "failed (the message says why)",
	ExitUsage:      "usage error, bad argument or bad config.toml",
	ExitRunning:    "the daemon is already running",
	ExitNotRunning: "the daemon is not running (start it with `rsap up`)",
	ExitNotInMesh:  "this machine is not in a mesh",
	ExitNotFound:   "no such session, machine or message",
	ExitAuth:       "refused: not allowed, not the owner, or not confirmed",
	ExitTimeout:    "timed out",
	ExitNeedsInput: "the session has stopped to ask something",
}

type helpEntry struct {
	usage   string // after "usage: rsap "; several lines allowed
	summary string
	exits   []int
}

// helpTable is `rsap <command> --help` (PRD-16 acceptance: every command has --help, a golden
// test and documented exit codes). TestHelpCoversEveryCommand keeps it equal to commandTree.
var helpTable = map[string]helpEntry{
	"serve": {"serve [--foreground]",
		"Run the daemon in this process, as the service files do. It logs JSON to RSAP_HOME/log/rsapd.log, or text to stderr with --foreground. A bad config.toml stops it before it starts, naming the line. SIGHUP reloads the settings that can change while it runs (see `rsap config reload`); SIGINT and SIGTERM drain and stop it within 10 s.",
		[]int{0, 1, 2, 3, 8}},
	"up": {"up",
		"Start the daemon in the background and wait, up to 10 s, until its admin socket answers. config.toml is checked first.",
		[]int{0, 1, 2, 3, 8}},
	"down": {"down",
		"Stop the daemon and wait for it to drain. Sessions keep running. A daemon that is already gone is not an error.",
		[]int{0, 1, 8}},
	"restart": {"restart",
		"`rsap down`, then `rsap up`.",
		[]int{0, 1, 2, 3, 8}},
	"status": {"status [--json]",
		"Daemon health: machine, pid, uptime, hook, sessions, Claude version, certificate, component checks and alerts. With the daemon down it prints {\"schema_version\":1,\"running\":false} (--json) and exits 4. The --json output follows docs/schemas/status.schema.json.",
		[]int{0, 2, 4}},
	"ls": {"ls [--tree] [--json]",
		"Every session the mesh knows: ID, alias, role, status, label and uds: address, and for a session with a policy when it will be stopped (see `rsap policy`). --tree puts each under the session that started it.",
		[]int{0, 2, 4}},
	"machines": {"machines [--detail] [--json]",
		"One row per machine of the mesh: free and total RAM and disk, load, sessions busy/idle/other, tags. --detail adds CPUs, CPU use, load 1/5/15, OS, Claude version and round-trip time.",
		[]int{0, 1, 2, 4}},
	"send": {"send [--wait SECONDS] <addr> <text>|-",
		"Send a message to a session by ID, alias, @alias or uds: address; - reads it from standard input. Prints delivered or queued. --wait instead waits until the background session has read the message and finished the turn, and prints what it answered.",
		[]int{0, 1, 2, 4, 6, 7, 8, 9}},
	"result": {"result <addr> [--turn N] [--json]\nresult @group:<name> [--json]",
		"What a background session of any machine answered in its last finished turn, or in turn N. The answer goes to stdout, the state to stderr: working (it prints the answer before that), done, needs_input (it has stopped to ask something), failed (an API error) or ended (it stopped in the middle of a turn). Exits 8 when no turn has finished yet. For a group it prints the answer of every member, with the exit codes of `rsap wait`.",
		[]int{0, 1, 2, 4, 6, 7, 8, 9}},
	"wait": {"wait <addr>|@group:<name>... [--all | --any] [--timeout DURATION] [--json]",
		"Wait until every session given, on any machine, is done with what it is working on, or one of them with --any, and print the answers. A group stands for the background sessions that are in it when the command starts. Exits 0 when all are done, 1 when one failed or ended early, 8 when --timeout (default 10m) passed, 9 when one has stopped to ask something.",
		[]int{0, 1, 2, 4, 6, 7, 8, 9}},
	"spawn": {"spawn local [--name ALIAS] [--model M] [--mode MODE] [--agent TYPE] [--with AGENT] [--cwd DIR] [--wait SECONDS] [--allow-spawn N] [--notify auto|every|off] [--worktree BASE | --repo DIR [--repo-untracked]] [--timeout D] [--idle-stop D] [--max-turns N] [--count N | --each \"A|B|C\" | --each-file FILE] [--group NAME] [--json] \"<prompt>\"|-\nspawn remote --machine NAME|auto|ssh:NAME|ssh://[USER@]HOST[:PORT] [--min-ram N] [--min-disk N] [--tag T] [--exclude M] [--spread machine] [same flags] \"<prompt>\"",
		"Start a [LOCAL] background session on this machine, or a [REMOTE] one on a machine of the mesh (auto: the one with the most free resources that matches; ssh: a registered SSH host, or any host by address, see `rsap ssh`). --with starts a session of another coding agent, codex, fdx, onlybash or opencode, instead of Claude Code; it must be installed on that machine. Waits --wait seconds (default 20, 0: not at all) for the first reply. --allow-spawn N lets the session start sessions itself, N levels deep (default 0: it cannot), within spawn.max_depth, spawn.max_tree and spawn.max_tree_total. The same limits hold when a session runs this command. --notify says when that session is told what became of the work: auto (default: at the end of the first turn, if the first reply was not there in time), every (turn) or off. --worktree BASE gives the new session a Git worktree of its own under .claude/worktrees of the repository at --cwd, on a new branch rsap/ALIAS made from BASE; both stay when it stops. --repo DIR gives it a copy of your repository instead, on any machine, with your uncommitted changes (and with --repo-untracked the untracked files), on a branch rsap/ALIAS; `rsap fetch ALIAS` brings its work back. --timeout D stops the session D after its start, whatever it does; --idle-stop D stops it when it has had no work for D, and a message wakes it again; --max-turns N stops it after N turns, and it takes no more messages. D is a time such as 90s, 30m, 2h or 7d, and 0 means never. Without them session.default_timeout and session.default_idle_stop decide, which are off; see `rsap policy`. --count N starts N sessions with the same prompt, named ALIAS-1 to ALIAS-N; --each starts one per item and --each-file one per line of a file, with {item} and {index} (from 1) in the prompt replaced. Every session has its own time limits, directory and branch. They are placed together before the first one starts, and the call is refused when there is no room for all, when it asks for more than spawn.max_count, or when a session may not start that many; after that each one stands alone, and one that fails is listed and does not undo the others. --spread machine gives no machine a second session before every other that can take one has one. The sessions of such a call are a group, named ALIAS or --group NAME, which can also be used for a single session; see `rsap group`. A prompt of - is read from standard input.",
		[]int{0, 1, 2, 4, 6, 7, 8}},
	"attach": {"attach <addr> [--json]",
		"Open a background session of this machine in this terminal, with the program of its coding agent (for Claude Code: `claude attach`). This is how a person answers a question for permission. --json prints the command instead.",
		[]int{0, 1, 2, 4, 6, 7}},
	"peek": {"peek <addr> [--json]",
		"What a background session of any machine is doing: its state, how long the turn has run, its last tool calls and the last thing it said.",
		[]int{0, 1, 2, 4, 6, 7}},
	"fetch": {"fetch <addr> [--into REPO] [--branch NAME] [--json]",
		"Bring the work of a background session, its commits and its uncommitted changes, into the Git repository REPO (default: the one you are in) as the branch NAME (default rsap/ALIAS). The branch that is checked out and your files are not touched. A branch of that name with other work on it is left alone and is an error.",
		[]int{0, 1, 2, 4, 6, 7}},
	"cp": {"cp <addr>:<path> <local path> [--json]\ncp <local path> <addr>:<path> [--json]",
		"Copy a file or directory from or to the working directory of a background session on any machine. The session's side is a path inside that directory; nothing outside it can be named. In a directory, files that match workspace.exclude are left out.",
		[]int{0, 1, 2, 4, 6, 7}},
	"move": {"move <addr> <machine>|auto [--cwd DIR] [--json]",
		"Move an idle background session to another machine of the mesh, with its conversation, its files and its alias. Of a Git repository the commits and all changes go along, but not files that Git ignores; any other directory goes as it is. --cwd DIR sends no files and continues in DIR, which exists there. Messages for the old address follow the session. If anything fails, it stays where it was. A session in the middle of a turn is refused: `rsap wait` for it first. Every machine of the mesh needs 2.10.1.",
		[]int{0, 1, 2, 4, 5, 6, 7}},
	"mcp": {"mcp [--all]",
		"An MCP server on standard input and output, which the plugin starts in every Claude Code session: tools to list machines and sessions, read, wait for and stop sessions, and fetch their work. --all adds tools to start sessions and send messages, for coding agents that have no RSAP plugin: `rsap mcp --all` is what to enter in their settings. mcp.enabled = false (or RSAP_MCP=0) turns it off.",
		[]int{0, 1, 2}},
	"stop": {"stop [--tree | --keep-workdir] <addr> [--yes] [--json]\nstop @group:<name> [--yes] [--json]",
		"Stop a background session. --tree also stops every session below it, the deepest first; given a foreground session it stops only those below. --keep-workdir keeps its work dir from `rsap gc` and session.gc_after for good; it also works on a session that is stopped already. On a terminal it asks; elsewhere it needs --yes. A foreground session is refused; one already stopped is left alone.",
		[]int{0, 1, 2, 4, 6, 7, 8}},
	"group": {"group ls [<group>] [--json]\ngroup add <group> <addr>... [--json]\ngroup rm <group> <addr>... [--json]",
		"Groups of sessions, on any machines: list them, put sessions in one (it is made when there is none) or take them out, which does not stop them. `rsap send`, `wait`, `result` and `stop` take @group:<name>; a session writes with SendMessage to the address that this command shows, uds:<RSAP_HOME>/peers/group:<name>.sock, and the message goes to every member but itself. The same name on two machines is one group. A group is forgotten group.gc_after (default 24h) after its last session is gone.",
		[]int{0, 1, 2, 4, 6}},
	"policy": {"policy show <addr> [--json]\npolicy set <addr> [--timeout D] [--idle-stop D] [--max-turns N] [--json]",
		"What stops a background session by itself, on any machine of the mesh. show: its time limit, its idle stop, its turns, and when each is due. set changes what is given and leaves the rest: a new --timeout counts from now, a new --max-turns from the turns there have been, and 0 means never. A session that has reached its time limit or its last turn refuses messages and `rsap resume` until set gives it more. Policies survive a restart of the daemon, `rsap resume` and `rsap move`.",
		[]int{0, 1, 2, 4, 6, 7}},
	"gc": {"gc [--dry-run] [--ignored] [--older-than 7d] [--json]",
		"Remove what sessions of this machine left that have been stopped for longer than --older-than (default 7d): their entry in `rsap ls` with the alias, and the work dir if RSAP itself made it. A directory given with --cwd is never deleted, nor a transcript, nor a work dir after `rsap stop --keep-workdir`. A session whose directory holds files that are not committed, or commits that were not fetched with `rsap fetch`, is kept, and named with the reason. So is one with files that Git ignores, such as a .env, a local database or build output, because `rsap fetch` does not bring those either: --ignored accepts their loss, and only theirs. --dry-run only lists. session.gc_after does this once a day, never with --ignored.",
		[]int{0, 1, 2, 4}},
	"resume": {"resume <addr> [message] [--json]",
		"Start a stopped background session again by sending it a message (default: a note that it was resumed). A session that is not stopped is left alone; a foreground one is refused.",
		[]int{0, 1, 2, 4, 6, 7, 8}},
	"tail": {"tail [<addr>] [-n N] [--json]",
		"Stream message and spawn events as they happen (ingress, spooled, link_sent, owner_recv, delivered, acked, spawn_start, spawn_done), for every session or one. -n stops after N events. Only metadata, never a message's text.",
		[]int{0, 1, 2, 4, 6}},
	"alias": {"alias ls [--json]\nalias set <addr> <alias> [--json]\nalias rm <addr> [--json]",
		"List, change or remove session aliases. Only the machine that owns a session changes its alias; a new alias is reserved mesh-wide first.",
		[]int{0, 1, 2, 4, 6, 7}},
	"resolve": {"resolve <addr> [--json]",
		"What an address leads to: the session (ID, alias, machine, label, role, status, uds: address, local or not), a broadcast or an @machine: target.",
		[]int{0, 2, 4, 6}},
	"msg": {"msg <msg_id> [--json]\nmsg --from <addr> [-n N] [--json]",
		"What became of a message sent from this machine: accepted (waiting for the session's next delivery slot), queued (for another machine), written (to the session), seen (in its transcript) or dropped, with the reason. --from: the last N (default 20) messages of a session. Kept for delivery.receipt_ttl, not across a restart of the daemon.",
		[]int{0, 2, 4, 6}},
	"spool": {"spool ls|stats [--json]\nspool purge (<addr>|--all) [--yes] [--json]",
		"The durable queue of messages for other machines. purge counts first, asks on a terminal (elsewhere it needs --yes), then drops.",
		[]int{0, 1, 2, 4, 5, 6, 7}},
	"config": {"config show [--json]\nconfig check [--json]\nconfig reload [--json]\nconfig example",
		"Settings live in RSAP_HOME/config.toml; RSAP_<SECTION>_<KEY> in the environment overrides a key. show: every setting, its value and where it came from. check: validate config.toml and the environment (exit 2 names the line). reload: the running daemon reads config.toml again and applies limits.max_entities, spool.min_free, delivery.*, link.weight_*, log.level, log.payloads and session.*, as SIGHUP does; other changes are listed as needing a restart. example: a commented config.toml with every default.",
		[]int{0, 2, 4}},
	"completion": {"completion bash|zsh|fish",
		"Print a shell completion script. bash: rsap completion bash > ~/.local/share/bash-completion/completions/rsap.",
		[]int{0, 2}},
	"doctor": {"doctor [--json] [--wire] [--fix] [--hooks FILE...]",
		"Self-checks; they work with the daemon down. --wire tests the Claude wire formats (no daemon or model). --fix applies safe repairs only (modes, stale files, an http SessionStart hook after saving FILE.bak) and never starts or stops the daemon. Exits 1 when a check failed.",
		[]int{0, 1, 2}},
	"hook": {"hook sessionstart|pretooluse",
		"The Claude Code command hook: reads the payload on stdin and prints the answer. With the daemon down it prints nothing and exits 0, so Claude goes on.",
		[]int{0, 1, 2}},
	"mesh": {"mesh init [--name N] [--listen HOST:PORT | --no-listen]\nmesh token (--host H | --join-at MACHINE [--host H] | --join-via ssh://USER@HOST) [--ttl D] [--uses N] [--replace MACHINE]\nmesh join <token> [--name N] [--listen HOST:PORT | --no-listen] [--join-via ssh://USER@HOST] [--replace]\nmesh ls [--json]\nmesh peer [<machine> <host:port | ssh://[user@]host[:port][/mesh-port]> | <machine> --rm] [--json]\nmesh revoke <machine> [--yes]\nmesh unrevoke <machine>",
		"Create a mesh, mint a one-time join token, join with it, list the members. revoke (on the founder) shuts a machine out and asks first; unrevoke lifts the block. --no-listen is for a machine nobody can dial: it dials the others. --join-at lets a member take the join for a founder nobody can dial; the founder still checks the token. An ssh:// address carries the link inside the system's ssh client, with your SSH configuration. peer sets the address this machine dials another on.",
		[]int{0, 1, 2, 4, 6, 7}},
	"ssh": {"ssh add <name> <[user@]host> [--port P] [--identity FILE] [--auto true|false|cold] [--forward-settings] [--discover] [--guest-dir DIR] [--claude-path FILE] [--no-probe] [--json]\nssh ls [--json]\nssh test <name> [--json]\nssh attach <name> [--takeover] [--json]\nssh promote <name> [--token TOKEN] [--json]\nssh rm <name> [--purge] [--yes] [--json]",
		"Run sessions on a machine that is not in the mesh: it needs sshd, an account and Claude Code. The first session there copies rsap to ~/.rsap-guest and starts a guest daemon; every machine of the mesh can use the host while it is registered. add connects first, and on a terminal lets ssh ask about an unknown host key. attach starts the guest without a session; --takeover takes it from another machine of the mesh. promote makes the host a member; its sessions go on. rm forgets the host; --purge stops its sessions and deletes what RSAP wrote there, and asks first.",
		[]int{0, 1, 2, 4, 5, 6, 7}},
	"guest": {"guest serve --home DIR [--foreground]\nguest attach --home DIR\nguest status --home DIR [--json]",
		"The far end of `rsap ssh`: other machines run it over SSH. serve reads one request on stdin and starts the guest daemon; attach joins stdin and stdout to that daemon; status says whose guest it is and whether it runs.",
		[]int{0, 1, 2, 6}},
	"trust": {"trust DIR...",
		"Mark folders as trusted for Claude Code, so sessions started there do not stop at the trust prompt.",
		[]int{0, 1, 2}},
	"ping": {"ping",
		"Ask every machine of the mesh to answer, with its round-trip time.",
		[]int{0, 1, 4}},
	"upgrade": {"upgrade [--check] [--version V] [--force] [--yes]",
		"Download the newest release (or --version), check its checksum and cosign signature, swap the binary and restart the daemon. --check only reports.",
		[]int{0, 1, 2}},
	"uninstall": {"uninstall [--purge] [--keep-binary] [--yes]",
		"Stop the daemon and remove the service, the plugin and the binary; --purge removes RSAP_HOME too. On a terminal it asks; elsewhere it needs --yes (exit 2 without it).",
		[]int{0, 1, 2, 8}},
	"install-plugin": {"install-plugin",
		"Write the Claude Code plugin (hooks and launcher) and register it with claude.",
		[]int{0, 1, 2}},
	"install-service": {"install-service [--no-enable]",
		"Run the daemon at login: a systemd user unit on Linux, a launchd agent on macOS.",
		[]int{0, 1, 2}},
	"log-level": {"log-level [debug|info|warn|error]",
		"Show or change the daemon's log level until it restarts (log.level in config.toml sets it for good).",
		[]int{0, 1, 2, 4}},
	"trace": {"trace <msg_id|trace_id> [--json]",
		"The hop timeline of one message, gathered from every machine it touched.",
		[]int{0, 2, 4, 6}},
	"top": {"top [--once] [--interval S]",
		"Live view: members and round-trip times, queues, message rate, top talkers.",
		[]int{0, 2, 4}},
	"metrics": {"metrics",
		"Print the daemon's Prometheus metrics.",
		[]int{0, 4}},
	"debug": {"debug pprof cpu|heap|goroutine|allocs [--seconds N] [-o FILE]",
		"Take a profile over the admin socket (never TCP).",
		[]int{0, 1, 2, 4}},
	"version": {"version",
		"Build, protocol and tested Claude Code range.",
		[]int{0}},
	"help": {"help [<command>]",
		"The command list, or one command's help (the same as `rsap <command> --help`).",
		[]int{0, 2}},
}

// wantsHelp says whether args (after the command) ask for help. Only a whole "--help" or "-h"
// counts, and for send and hook only in first place: what follows send's address is message text.
func wantsHelp(cmd string, args []string) bool {
	isHelp := func(a string) bool { return a == "--help" || a == "-h" || a == "-help" }
	if cmd == "send" || cmd == "hook" {
		return len(args) > 0 && isHelp(args[0])
	}
	for _, a := range args {
		if a == "--" {
			return false
		}
		if isHelp(a) {
			return true
		}
	}
	return false
}

func printHelp(w io.Writer, cmd string) bool {
	h, ok := helpTable[cmd]
	if !ok {
		return false
	}
	lines := strings.Split(h.usage, "\n")
	fmt.Fprintf(w, "usage: rsap %s\n", lines[0])
	for _, l := range lines[1:] {
		fmt.Fprintf(w, "       rsap %s\n", l)
	}
	fmt.Fprintf(w, "\n%s\n\nexit codes:\n", wrap(h.summary, 92))
	codes := append([]int(nil), h.exits...)
	sort.Ints(codes)
	for _, c := range codes {
		fmt.Fprintf(w, "  %d  %s\n", c, exitMeaning[c])
	}
	return true
}

func cmdHelp(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stdout)
		return ExitOK
	}
	if len(args) == 1 && printHelp(stdout, args[0]) {
		return ExitOK
	}
	fmt.Fprintf(stderr, "rsap help: unknown command %q\n", strings.Join(args, " "))
	return ExitUsage
}

func wrap(s string, width int) string {
	var b strings.Builder
	n := 0
	for _, w := range strings.Fields(s) {
		if n > 0 && n+1+len(w) > width {
			b.WriteByte('\n')
			n = 0
		} else if n > 0 {
			b.WriteByte(' ')
			n++
		}
		b.WriteString(w)
		n += len(w)
	}
	return b.String()
}
