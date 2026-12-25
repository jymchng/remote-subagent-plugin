// Package cli is the `rsap` command line (PRD-16), W1 subset. Commands talk to the daemon
// over its admin socket, except those that need no daemon (version, hook when it is down).
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/config"
	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/sshconn"
)

// Exit codes (PRD-16 P16-R5).
const (
	ExitOK         = 0
	ExitGeneric    = 1
	ExitUsage      = 2
	ExitRunning    = 3 // already running
	ExitNotRunning = 4
	ExitNotFound   = 6
	ExitTimeout    = 8
)

// Home resolves RSAP_HOME, default ~/.rsap.
func Home() string {
	if h := os.Getenv("RSAP_HOME"); h != "" {
		return h
	}
	u, err := os.UserHomeDir()
	if err != nil {
		return ".rsap"
	}
	return filepath.Join(u, ".rsap")
}

// MachineName is machine.name (RSAP_MACHINE_NAME, RSAP_MACHINE or config.toml); else the name in
// this machine's mesh identity (so that
// `rsap mesh init --name gpu1` is enough: the daemon, the hooks and the CLI all keep calling
// the machine gpu1 whatever its hostname is); else the sanitised hostname.
func MachineName() string {
	if m := setting("machine.name"); m != "" {
		return m
	}
	if id, err := pki.Load(Home()); err == nil && id.Machine != "" {
		return id.Machine
	}
	h, _ := os.Hostname()
	h = strings.ToLower(h)
	var b strings.Builder
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '.' || r == '_':
			b.WriteRune('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > 32 {
		s = s[:32]
	}
	if !entity.ValidMachine(s) {
		return "local"
	}
	return s
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage: rsap <command> [args]

  serve [--foreground]   run the daemon in this process (JSON log in RSAP_HOME/log/rsapd.log;
                   --foreground: human-readable log on stderr)
  up               start the daemon in the background
  down             stop the daemon (sessions keep running)
  status [--json]  daemon health, component checks and alerts
  log-level [debug|info|warn|error]   show or change the daemon's log level at runtime
  trace <msg_id|trace_id> [--json]    the hop timeline of one message, from every machine it touched
  top [--once] [--interval S]         live view: members and RTT, queues, message rate, talkers
  metrics          print the daemon's Prometheus metrics
  debug pprof cpu|heap|goroutine|allocs [--seconds N] [-o FILE]
                   take a profile over the admin socket (never TCP)
  ls [--tree] [--json]   list sessions (--tree: under the sessions that started them)
  machines [--detail] [--json]   the machines of the mesh: RAM, disk, load, sessions
                   (--detail: CPUs, CPU%, OS, Claude version, round-trip time)
  resolve <addr> [--json]        what an address (ID, alias, @alias, uds: path) leads to
  alias ls | set <addr> <alias> | rm <addr>   list, change or remove session aliases
  send [--wait SECONDS] <addr> <text|->   send a message to a session (-: from standard input);
                   --wait prints its answer
  result <addr> [--turn N] [--json]       what a session answered last
  wait <addr>... [--any] [--timeout D] [--json]   wait until sessions are done, print their answers
  group ls [<group>] | add|rm <group> <addr>...   groups of sessions: send, wait, result and stop
                   take @group:<name>
  peek <addr> [--json]   what a session is doing: last tool calls, last text
  attach <addr> [--json]         open a background session of this machine in this terminal
  fetch <addr> [--into REPO] [--branch NAME] [--json]
                   bring a session's work into your Git repository, as branch rsap/<alias>
  cp <addr>:<path> <local> | <local> <addr>:<path>   copy files from or to a session's directory
  move <addr> <machine>|auto [--cwd DIR] [--json]    move an idle session to another machine
  tail [<addr>] [-n N] [--json]  watch messages and spawns as they happen
  spawn local [--name ALIAS] [--model M] [--mode MODE] [--agent TYPE] [--with AGENT]
              [--cwd DIR] [--wait SECONDS] [--allow-spawn N] [--notify auto|every|off]
              [--worktree BASE | --repo DIR [--repo-untracked]]
              [--timeout D] [--idle-stop D] [--max-turns N]
              [--count N | --each "A|B" | --each-file FILE] [--group NAME] [--json] "<prompt>"|-
                   start a [LOCAL] background session on this machine (--with codex, fdx,
                   onlybash or opencode: of that coding agent). --count and --each start
                   several, {item} and {index} in the prompt stand for the item
  stop [--tree] <addr> [--yes] [--json]   stop a background session (asks on a terminal;
                   --tree: and every session below it)
                   --keep-workdir: rsap gc never deletes its work dir
  policy show <addr>             what stops a session by itself, and when
  policy set <addr> [--timeout D] [--idle-stop D] [--max-turns N]   change it
  gc [--dry-run] [--ignored] [--older-than 7d] [--json]
                   remove what stopped sessions of this machine left: their entry and the
                   work dir RSAP made. Work that is nowhere else is kept
  resume <addr> [message] [--json]   start a stopped background session again
  msg <msg_id> | --from <addr>   what became of a message (queued, written, seen, dropped)
  spool ls|stats [--json]        messages queued for other machines
  spool purge (<addr>|--all) [--yes]   drop queued messages (asks on a terminal)
  config show [--json]           every setting, its value and where it came from
  config check|reload|example    validate config.toml; apply its hot settings (as SIGHUP
                   does); print a commented config.toml
  completion bash|zsh|fish       shell completion script
  doctor [--json] [--wire] [--fix] [--hooks FILE...]
                   self-checks. --wire tests the Claude wire formats (no daemon or model).
                   --fix applies safe repairs only: modes 0700/0600, stale hook.port and
                   rsapd.pid, and (with --hooks FILE) an http SessionStart hook rewritten
                   to 'rsap hook sessionstart' after saving FILE.bak. It never starts or
                   stops the daemon.
  mesh init|token|join|ls   create, join and list a mesh of machines
  mesh peer [<machine> <address>]   the address this one dials another on (host:port or ssh://user@host)
  mesh revoke|unrevoke <machine> [--yes]   on the founder: shut a machine out (revoke asks)
  ssh add <name> <[user@]host>   let sessions run on a machine that has only sshd and Claude Code
  ssh ls|test|attach|promote|rm [<name>]   list such hosts, check one, connect, make it a
                   machine of the mesh, forget it (--purge: delete all RSAP wrote there)
  guest serve|attach|status   the far end of 'ssh'; other machines run it, you need not
  trust DIR...     mark folders trusted for Claude Code
  upgrade          install the newest release (checksum + cosign checked), restart the daemon
  uninstall        stop the daemon, remove service, plugin and binary (--purge: and RSAP_HOME)
  restart          down, then up
  ping             does every machine in the mesh answer?
  install-plugin   write and register the Claude Code plugin
  install-service  run the daemon at login (systemd user unit / launchd agent)
  mcp              MCP server for Claude Code sessions, started by the plugin
  hook <event>     Claude Code command hook (sessionstart | pretooluse)
  version

settings: RSAP_HOME (default ~/.rsap) holds config.toml; RSAP_<SECTION>_<KEY> overrides it
(see 'rsap config show'). 'rsap <command> --help' describes one command and its exit codes.
`)
}

// Run executes one command and returns the process exit code.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return ExitUsage
	}
	cmd, rest := args[0], args[1:]
	if wantsHelp(cmd, rest) && printHelp(stdout, cmd) {
		return ExitOK
	}
	switch cmd {
	case "serve":
		return cmdServe(rest, stderr)
	case "up":
		return cmdUp(rest, stdout, stderr)
	case "down":
		return cmdDown(stdout, stderr)
	case "status":
		return cmdStatus(rest, stdout, stderr)
	case "ls":
		return cmdLs(rest, stdout, stderr)
	case "send":
		return cmdSend(rest, stdin, stdout, stderr)
	case "spawn":
		return cmdSpawn(rest, stdin, stdout, stderr)
	case "stop":
		return cmdStop(rest, stdin, stdout, stderr)
	case "doctor":
		return cmdDoctor(rest, stdout, stderr)
	case "hook":
		return cmdHook(rest, stdin, stdout, stderr)
	case "mesh":
		configureSSH() // a join may go over ssh://
		return cmdMeshIO(rest, stdin, stdout, stderr)
	case "machines":
		return cmdMachines(rest, stdout, stderr)
	case "resume":
		return cmdResume(rest, stdout, stderr)
	case "tail":
		return cmdTail(rest, stdout, stderr)
	case "group":
		return cmdGroup(rest, stdout, stderr)
	case "policy":
		return cmdPolicy(rest, stdout, stderr)
	case "gc":
		return cmdGC(rest, stdout, stderr)
	case "alias":
		return cmdAlias(rest, stdout, stderr)
	case "resolve":
		return cmdResolve(rest, stdout, stderr)
	case "attach":
		return cmdAttach(rest, stdout, stderr)
	case "result":
		return cmdResult(rest, stdout, stderr)
	case "wait":
		return cmdWait(rest, stdout, stderr)
	case "peek":
		return cmdPeek(rest, stdout, stderr)
	case "fetch":
		return cmdFetch(rest, stdout, stderr)
	case "cp":
		return cmdCopy(rest, stdout, stderr)
	case "move":
		return cmdMove(rest, stdout, stderr)
	case "mcp":
		return cmdMCP(rest, stdin, stdout, stderr)
	case "msg":
		return cmdMsg(rest, stdout, stderr)
	case "spool":
		return cmdSpool(rest, stdin, stdout, stderr)
	case "config":
		return cmdConfig(rest, stdout, stderr)
	case "completion":
		return cmdCompletion(rest, stdout, stderr)
	case "ssh":
		configureSSH()
		return cmdSSH(rest, stdin, stdout, stderr)
	case "guest":
		return cmdGuest(rest, stdin, stdout, stderr)
	case "trust":
		return cmdTrust(rest, stdout, stderr)
	case "restart":
		return cmdRestart(rest, stdout, stderr)
	case "ping":
		return cmdPing(rest, stdout, stderr)
	case "upgrade":
		return cmdUpgrade(rest, stdout, stderr)
	case "uninstall":
		return cmdUninstall(rest, stdin, stdout, stderr)
	case "install-plugin":
		return cmdInstallPlugin(rest, stdout, stderr)
	case "install-service":
		return cmdInstallService(rest, stdout, stderr)
	case "log-level":
		return cmdLogLevel(rest, stdout, stderr)
	case "trace":
		return cmdTrace(rest, stdout, stderr)
	case "top":
		return cmdTop(rest, stdout, stderr)
	case "metrics":
		return cmdMetrics(rest, stdout, stderr)
	case "debug":
		return cmdDebug(rest, stdout, stderr)
	case "help":
		return cmdHelp(rest, stdout, stderr)
	case "-h", "--help":
		usage(stdout)
		return ExitOK
	default:
		fmt.Fprintf(stderr, "rsap: unknown command %q\n", cmd)
		usage(stderr)
		return ExitUsage
	}
}

// daemonConfig is the daemon's configuration from config.toml and the environment (P16-R4).
// A bad config.toml leaves defaults for what it got wrong; `serve` and `up` refuse it first.
func daemonConfig() daemon.Config {
	s, _ := loadSettings()
	return daemon.Config{
		Machine: MachineName(), Home: Home(),
		ClaudeBin: s.String("claude.bin"), ClaudeHome: s.String("claude.home"),
		Agents: agentPrograms(s), AgentMCP: agentMCP(),
		SettingsFile: settingsFile(),
		HookAddr:     s.String("hook.addr"),
		Tags:         s.List("machine.tags"),
		MaxEntities:  int(s.Int("limits.max_entities")),
		SpoolMinFree: uint64(s.Int("spool.min_free")), ReachEvery: s.Duration("mesh.reach_every"),
		Tree:       daemon.TreeLimits{Depth: int(s.Int("spawn.max_depth")), Live: int(s.Int("spawn.max_tree")), Total: int(s.Int("spawn.max_tree_total"))},
		AllowAdhoc: s.Bool("ssh.allow_adhoc"), GuestIdleExit: s.Duration("ssh.guest_idle_exit"), FetchBinary: fetchBinary,
		Settings: s,
	}
}

// agentPrograms are the settings of section agents.
func agentPrograms(s *config.Settings) map[string]string {
	m := map[string]string{}
	for _, i := range agent.Infos {
		m[i.Name] = s.String("agents." + i.Name)
	}
	return m
}

// agentMCP is the MCP server that RSAP gives to the sessions it starts with other agents.
func agentMCP() []string {
	bin, err := os.Executable()
	if err != nil {
		bin = "rsap"
	}
	return []string{bin, "mcp", "--all"}
}

// settingsFile is ~/.rsap/claude-settings.json when it exists (the gateway environment
// travels there, AGENTS.md).
func settingsFile() string {
	p := filepath.Join(Home(), "claude-settings.json")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

func cmdServe(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	foreground := fs.Bool("foreground", false, "log human-readable text to stderr instead of JSON to RSAP_HOME/log/rsapd.log")
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	// P16-R4: a typo in config.toml stops the daemon before it starts, naming the line.
	if _, err := loadSettings(); err != nil {
		fmt.Fprintln(stderr, "rsap serve: bad configuration:", err)
		return ExitUsage
	}
	return serveDaemon(daemonConfig(), *foreground, stderr, nil)
}

// configureSSH applies the ssh settings to this process. Only commands that may start ssh pay for reading them.
func configureSSH() {
	if s, err := loadSettings(); err == nil {
		sshconn.Configure(s.String("ssh.binary"), s.Duration("ssh.connect_timeout"))
	}
}

// serveDaemon runs a daemon in this process until a signal, or until quit is closed.
func serveDaemon(cfg daemon.Config, foreground bool, stderr io.Writer, quit <-chan struct{}) int {
	configureSSH()
	if cfg.Settings.Bool("obs.off") {
		obs.SetEnabled(false) // no metrics or trace events (P18-R11)
	}
	closeLog, err := setupLogging(&cfg, foreground, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "rsap serve:", err)
		return ExitGeneric
	}
	defer closeLog()
	// Process hardening (P22-R5): only here, in the daemon process itself; it changes the whole
	// process, so in-process test daemons never call it.
	for _, step := range daemon.Harden() {
		cfg.Logger.Info("hardening", "component", "daemon", "step", step)
	}
	// Open-file limit (P19-R9): every session costs a peer socket and connections, so lift the
	// soft limit towards 65,536 and say so when fewer fit.
	if l, err := daemon.RaiseNoFile(); err != nil {
		cfg.Logger.Warn("open-file limit not raised", "component", "daemon", "err", err, "limit", l.String())
	} else if !l.Enough() {
		cfg.Logger.Warn("open-file limit below 65,536: fewer sessions fit", "component", "daemon", "soft", l.Soft, "hard", l.Hard)
	} else {
		cfg.Logger.Info("open-file limit", "component", "daemon", "limit", l.String())
	}
	d, err := daemon.New(cfg)
	if err != nil {
		fmt.Fprintln(stderr, "rsap serve:", err)
		return ExitGeneric
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// The daemon runs on its own context, not the signal's: cancelling the signal context would
	// drop the mesh links before Close can announce a graceful leave (PRD-05 P05-R5).
	if err := d.Start(context.Background()); err != nil {
		d.Close()
		fmt.Fprintln(stderr, "rsap serve:", err)
		if strings.Contains(err.Error(), "already served") {
			return ExitRunning
		}
		return ExitGeneric
	}
	fmt.Fprintf(stderr, "rsapd: machine %s, hook %s, admin %s\n", cfg.Machine, d.HookURL(), cfg.AdminSocket())
	// SIGHUP reloads the settings that can change in a running daemon (P16-R4).
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go func() {
		for range hup {
			r := d.Reload()
			fmt.Fprintln(stderr, "rsapd: SIGHUP:", reloadSummary(r))
		}
	}()
	select {
	case <-ctx.Done():
	case <-quit:
	}
	// Drain within 10s (P02-R3).
	done := make(chan struct{})
	go func() { d.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		fmt.Fprintln(stderr, "rsapd: shutdown timed out")
		return ExitTimeout
	}
	return ExitOK
}

func adminDial() (net.Conn, error) {
	return net.DialTimeout("unix", daemonConfig().AdminSocket(), 2*time.Second)
}

func running() bool {
	c, err := adminDial()
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func cmdUp(args []string, stdout, stderr io.Writer) int {
	if running() {
		fmt.Fprintln(stdout, "rsap: already running")
		return ExitRunning
	}
	if _, err := loadSettings(); err != nil {
		fmt.Fprintln(stderr, "rsap up: bad configuration:", err)
		return ExitUsage
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, "rsap up:", err)
		return ExitGeneric
	}
	if err := os.MkdirAll(filepath.Join(Home(), "log"), 0o700); err != nil {
		fmt.Fprintln(stderr, "rsap up:", err)
		return ExitGeneric
	}
	// The daemon writes its JSON log to rsapd.log itself (rotated, PRD-18 P18-R1). Its stdout and
	// stderr, which only ever carry the startup line and a crash, go to rsapd.out.
	logf, err := os.OpenFile(filepath.Join(Home(), "log", "rsapd.out"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(stderr, "rsap up:", err)
		return ExitGeneric
	}
	defer logf.Close()
	c := exec.Command(exe, append([]string{"serve"}, args...)...)
	c.Stdout, c.Stderr = logf, logf
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // survive the terminal
	if err := c.Start(); err != nil {
		fmt.Fprintln(stderr, "rsap up:", err)
		return ExitGeneric
	}
	go c.Wait() // reap if it exits early
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if running() {
			fmt.Fprintf(stdout, "rsap: up (pid %d), log %s\n", c.Process.Pid, filepath.Join(Home(), "log", "rsapd.log"))
			return ExitOK
		}
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Fprintf(stderr, "rsap up: daemon did not answer within 10s; see %s\n", logf.Name())
	return ExitTimeout
}

func readPID() (int, error) {
	b, err := os.ReadFile(daemonConfig().PIDFile())
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

func cmdDown(stdout, stderr io.Writer) int {
	pid, err := readPID()
	if err != nil {
		// A daemon that is already gone is not an error (AGENTS.md: rsap down tolerates it).
		fmt.Fprintln(stdout, "rsap: not running")
		return ExitOK
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		fmt.Fprintln(stderr, "rsap down:", err)
		return ExitGeneric
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil && !running() {
			fmt.Fprintln(stdout, "rsap: stopped (sessions keep running)")
			return ExitOK
		}
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Fprintln(stderr, "rsap down: daemon did not exit within 15s")
	return ExitTimeout
}

// adminRPC sends one {"op":...} line to the daemon and decodes one reply line.
func adminRPC(req map[string]any, out any) error {
	return adminRPCTimeout(req, out, 10*time.Second)
}

// adminRPCTimeout is adminRPC with its own reply deadline, for ops that wait (spawn).
func adminRPCTimeout(req map[string]any, out any, timeout time.Duration) error {
	c, err := adminDial()
	if err != nil {
		return err
	}
	defer c.Close()
	b, _ := json.Marshal(req)
	if _, err := c.Write(append(b, '\n')); err != nil {
		return err
	}
	c.SetReadDeadline(time.Now().Add(timeout))
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return err
	}
	return json.Unmarshal(line, out)
}

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	var st daemon.Status
	if err := adminRPC(map[string]any{"op": "status"}, &st); err != nil {
		if *asJSON {
			fmt.Fprintf(stdout, "{\"schema_version\":%d,\"running\":false}\n", daemon.StatusSchemaVersion)
		} else {
			fmt.Fprintln(stdout, "rsap: not running (start it with `rsap up`)")
		}
		return ExitNotRunning
	}
	if *asJSON {
		b, _ := json.Marshal(st)
		fmt.Fprintln(stdout, string(b))
		return ExitOK
	}
	fmt.Fprintf(stdout, "running  machine %s  pid %d  uptime %s\n", st.Machine, st.PID, (time.Duration(st.UptimeSeconds) * time.Second).String())
	fmt.Fprintf(stdout, "hook     %s\n", st.HookURL)
	fmt.Fprintf(stdout, "sessions %d (%d local-spawned)\n", st.Sessions, st.Spawned)
	if st.Claude != "" {
		fmt.Fprintf(stdout, "claude   %s\n", st.Claude)
	} else {
		fmt.Fprintln(stdout, "claude   not found: install Claude Code, spawning will fail")
	}
	if st.Inventory != "" {
		fmt.Fprintln(stdout, st.Inventory)
	}
	if st.Reachable != "" {
		fmt.Fprintf(stdout, "reachable: %s\n", reachableText(st.Reachable))
	}
	if st.CertExpires != "" {
		fmt.Fprintf(stdout, "cert     expires %s\n", st.CertExpires)
	}
	if st.CertError != "" {
		fmt.Fprintf(stdout, "WARNING: the certificate was not renewed: %s\n", st.CertError)
	}
	printHealthAndAlerts(stdout, st)
	return ExitOK
}

func cmdLs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "machine-readable output")
	tree := fs.Bool("tree", false, "indent sessions under the ones that started them")
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	var r daemon.ListReply
	if err := adminRPC(map[string]any{"op": "ls", "policies": true}, &r); err != nil {
		fmt.Fprintln(stderr, "rsap ls: daemon not running (start it with `rsap up`)")
		return ExitNotRunning
	}
	sort.Slice(r.Entities, func(i, j int) bool { return r.Entities[i].ID < r.Entities[j].ID })
	if *asJSON {
		b, _ := json.Marshal(r)
		fmt.Fprintln(stdout, string(b))
		return ExitOK
	}
	fmt.Fprintf(stdout, "%-20s %-24s %-3s %-8s %-8s %s\n", "ID", "ALIAS", "ROLE", "STATUS", "LABEL", "ADDRESS")
	depth, now := map[string]int{}, time.Now()
	if *tree {
		r.Entities, depth = treeOrder(r.Entities)
	}
	for _, e := range r.Entities {
		e.ID = strings.Repeat("  ", depth[e.ID]) + e.ID
		fmt.Fprintf(stdout, "%-20s %-24s %-3s %-8s %-8s %s\n", e.ID, e.Alias, e.Role, e.Status, e.Label, strings.TrimSpace(e.Address+"  "+e.With)+deadlines(e, now))
	}
	return ExitOK
}

// treeOrder puts every session under the one that started it. What started a session may be gone: it then stands at the
// top. It returns how far each is indented.
func treeOrder(all []daemon.Listed) ([]daemon.Listed, map[string]int) {
	have, below := map[string]bool{}, map[string][]daemon.Listed{}
	for _, e := range all {
		have[e.ID] = true
	}
	for _, e := range all {
		p := e.Parent
		if !have[p] || p == e.ID {
			p = ""
		}
		below[p] = append(below[p], e)
	}
	var out []daemon.Listed
	depth := map[string]int{}
	var walk func(p string, n int)
	walk = func(p string, n int) {
		for _, e := range below[p] {
			depth[e.ID] = n
			out = append(out, e)
			walk(e.ID, n+1)
		}
	}
	walk("", 0)
	return out, depth
}

// cmdHook is `rsap hook <event>`, a Claude Code command hook (stdin payload, stdout answer).
// With the daemon down it prints nothing and exits 0 so Claude proceeds (hook.HookCommand).
func cmdHook(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: rsap hook sessionstart|pretooluse")
		return ExitUsage
	}
	if err := hook.HookCommand(args[0], stdin, stdout, hook.UnixDialer(daemonConfig().AdminSocket())); err != nil {
		fmt.Fprintln(stderr, "rsap hook:", err)
		return ExitGeneric
	}
	return ExitOK
}
