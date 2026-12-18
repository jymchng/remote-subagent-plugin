package cli

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// The PRD-16 commands machines, resolve, alias, resume, tail, spool, config and completion
// (P16-R1, R9), and the confirmation that destructive commands share (P16-R10).

// ExitNotInMesh is "not in a mesh" (P16-R5).
const ExitNotInMesh = 5

// opExit maps an op reply's code to an exit code: exitForCode plus the codes only these ops use.
func opExit(code string) int {
	switch code {
	case "":
		return ExitOK
	case "not_in_mesh":
		return ExitNotInMesh
	case "not_owner", "confirmation_required":
		return ExitAuth
	}
	return exitForCode(code)
}

// opFail reports an op failure on stderr (or as JSON on stdout) and returns its exit code.
func opFail(cmd string, asJSON bool, stdout, stderr io.Writer, reply any, e daemon.OpError) int {
	if asJSON {
		printJSON(stdout, reply)
	} else {
		fmt.Fprintf(stderr, "rsap %s: [%s] %s\n", cmd, e.Code, e.Error)
	}
	return opExit(e.Code)
}

func notRunning(cmd string, stderr io.Writer) int {
	fmt.Fprintf(stderr, "rsap %s: daemon not running (start it with `rsap up`)\n", cmd)
	return ExitNotRunning
}

// confirm implements P16-R10: --yes goes ahead, a terminal is asked [y/N], anything else is refused.
// It returns ExitOK to go ahead, otherwise the exit code to stop with.
func confirm(yes bool, stdin io.Reader, stderr io.Writer, cmd, what, question string) int {
	if yes {
		return ExitOK
	}
	if !isTerminal(stdin) {
		fmt.Fprintf(stderr, "rsap %s: [confirmation_required] %s needs confirmation: run it on a terminal or pass --yes (P16-R10)\n", cmd, what)
		return ExitAuth
	}
	fmt.Fprintf(stderr, "%s [y/N] ", question)
	line, _ := bufio.NewReader(stdin).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
		fmt.Fprintln(stderr, "nothing done")
		return ExitGeneric
	}
	return ExitOK
}

func newFlags(name string, stderr io.Writer) (*flag.FlagSet, *bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs, fs.Bool("json", false, "machine-readable output")
}

// --- machines -------------------------------------------------------------------------------

func cmdMachines(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("machines", stderr)
	detail := fs.Bool("detail", false, "CPU, load, OS, Claude version, sessions and RTT of each machine")
	if pos, err := parseInterspersed(fs, args); err != nil || len(pos) != 0 {
		fmt.Fprintln(stderr, "usage: rsap machines [--detail] [--json]")
		return ExitUsage
	}
	var r daemon.MachinesReply
	if err := adminRPC(map[string]any{"op": "machines"}, &r); err != nil {
		return notRunning("machines", stderr)
	}
	if *asJSON {
		printJSON(stdout, r)
		return ExitOK
	}
	if *detail {
		fmt.Fprintf(stdout, "%-16s %-11s %-11s %5s %5s %-14s %-12s %-9s %-11s %s\n",
			"MACHINE", "RAM FREE", "DISK FREE", "CPUS", "CPU%", "LOAD 1/5/15", "OS", "CLAUDE", "SESSIONS", "RTT")
	} else {
		fmt.Fprintf(stdout, "%-16s %-15s %-15s %5s %-10s %s\n", "MACHINE", "RAM FREE/TOTAL", "DISK FREE/TOTAL", "LOAD", "SESSIONS", "TAGS")
	}
	for _, m := range r.Machines {
		name := m.Name
		if m.Self {
			name += " *"
		}
		if !m.Known {
			fmt.Fprintf(stdout, "%-16s (no inventory received yet)\n", name)
			continue
		}
		sess := fmt.Sprintf("%d/%d/%d", m.Sessions.Busy, m.Sessions.Idle, m.Sessions.Other)
		if *detail {
			rtt := "-"
			if m.RTTMs > 0 {
				rtt = fmt.Sprintf("%.1fms", m.RTTMs)
			}
			cpu := "-"
			if m.CPUUtilPct >= 0 {
				cpu = fmt.Sprintf("%.0f", m.CPUUtilPct)
			}
			fmt.Fprintf(stdout, "%-16s %-11s %-11s %5.1f %5s %-14s %-12s %-9s %-11s %s\n", name, human(m.FreeRAM), human(m.FreeDisk),
				m.CPUs, cpu, fmt.Sprintf("%.1f/%.1f/%.1f", m.Load1, m.Load5, m.Load15), m.OS+"/"+m.Arch,
				orDash(m.ClaudeVersion), sess, rtt)
			continue
		}
		fmt.Fprintf(stdout, "%-16s %-15s %-15s %5.1f %-10s %s\n", name, human(m.FreeRAM)+"/"+human(m.TotalRAM),
			human(m.FreeDisk)+"/"+human(m.TotalDisk), m.Load1, sess, strings.Join(m.Tags, ","))
	}
	fmt.Fprintln(stdout, "(* this machine; sessions busy/idle/other)")
	if !r.InMesh {
		fmt.Fprintln(stdout, "(this machine is not in a mesh: only the local machine is listed)")
	}
	return ExitOK
}

func human(n int64) string {
	const g = 1 << 30
	if n >= g {
		return fmt.Sprintf("%.1fG", float64(n)/g)
	}
	return fmt.Sprintf("%dM", n>>20)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// --- resolve --------------------------------------------------------------------------------

func cmdResolve(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("resolve", stderr)
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(stderr, "usage: rsap resolve <addr> [--json]   (an ID, alias, @alias, uds: path, @all or @machine:NAME)")
		return ExitUsage
	}
	var r daemon.ResolveReply
	if err := adminRPC(map[string]any{"op": "resolve", "to": pos[0]}, &r); err != nil {
		return notRunning("resolve", stderr)
	}
	if r.Code != "" {
		return opFail("resolve", *asJSON, stdout, stderr, r, r.OpError)
	}
	if *asJSON {
		printJSON(stdout, r)
		return ExitOK
	}
	switch r.Kind {
	case "broadcast":
		fmt.Fprintln(stdout, "@all: every session of the mesh")
	case "machine":
		fmt.Fprintf(stdout, "@machine:%s: every session on %s\n", r.Machine, r.Machine)
	default:
		where := "on " + r.Machine
		if r.Local {
			where += " (this machine)"
		}
		fmt.Fprintf(stdout, "%s  alias %s  [%s] %s  %s %s\n  address %s\n", r.ID, orDash(r.Alias), r.Label, r.Role, r.Status, where, r.Address)
	}
	return ExitOK
}

// --- alias ----------------------------------------------------------------------------------

func cmdAlias(args []string, stdout, stderr io.Writer) int {
	const use = "usage: rsap alias ls [--json] | alias set <addr> <alias> [--json] | alias rm <addr> [--json]"
	if len(args) == 0 {
		fmt.Fprintln(stderr, use)
		return ExitUsage
	}
	sub := args[0]
	fs, asJSON := newFlags("alias "+sub, stderr)
	pos, err := parseInterspersed(fs, args[1:])
	want := map[string]int{"ls": 0, "set": 2, "rm": 1}
	n, known := want[sub]
	if err != nil || !known || len(pos) != n {
		fmt.Fprintln(stderr, use)
		return ExitUsage
	}
	req := map[string]any{"op": "alias", "sub": sub}
	if n > 0 {
		req["to"] = pos[0]
	}
	if sub == "set" {
		req["alias"] = pos[1]
	}
	var r daemon.AliasReply
	if err := adminRPC(req, &r); err != nil {
		return notRunning("alias", stderr)
	}
	if r.Code != "" {
		return opFail("alias "+sub, *asJSON, stdout, stderr, r, r.OpError)
	}
	if *asJSON {
		printJSON(stdout, r)
		return ExitOK
	}
	switch sub {
	case "ls":
		fmt.Fprintf(stdout, "%-24s %-20s %-16s %s\n", "ALIAS", "ID", "MACHINE", "STATUS")
		for _, a := range r.Aliases {
			fmt.Fprintf(stdout, "%-24s %-20s %-16s %s\n", a.Alias, a.ID, a.Machine, a.Status)
		}
	case "set":
		if r.OldAlias == r.Alias {
			fmt.Fprintf(stdout, "%s is already %q\n", r.ID, r.Alias)
		} else {
			fmt.Fprintf(stdout, "%s is now %q (was %q); address it as @%s\n", r.ID, r.Alias, r.OldAlias, r.Alias)
		}
	case "rm":
		if r.OldAlias == "" {
			fmt.Fprintf(stdout, "%s has no alias\n", r.ID)
		} else {
			fmt.Fprintf(stdout, "%s no longer has the alias %q; address it by its ID\n", r.ID, r.OldAlias)
		}
	}
	return ExitOK
}

// --- resume ---------------------------------------------------------------------------------

func cmdResume(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("resume", stderr)
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) < 1 {
		fmt.Fprintln(stderr, "usage: rsap resume <addr> [message] [--json]   (a stopped background session)")
		return ExitUsage
	}
	var r daemon.ResumeReply
	// A resume runs `claude --bg --resume`, after waiting for the old process to be gone.
	if err := adminRPCTimeout(map[string]any{"op": "resume", "to": pos[0], "text": strings.Join(pos[1:], " ")}, &r, 90*time.Second); err != nil {
		if !running() {
			return notRunning("resume", stderr)
		}
		fmt.Fprintln(stderr, "rsap resume:", err)
		return ExitTimeout
	}
	if r.Code != "" {
		return opFail("resume", *asJSON, stdout, stderr, r, r.OpError)
	}
	if *asJSON {
		printJSON(stdout, r)
		return ExitOK
	}
	if r.Result == "not_stopped" {
		fmt.Fprintf(stdout, "%s (%s) is not stopped: nothing to resume\n", r.ID, r.Alias)
	} else {
		fmt.Fprintf(stdout, "resumed %s (%s)\n", r.ID, r.Alias)
	}
	return ExitOK
}

// --- tail -----------------------------------------------------------------------------------

func cmdTail(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("tail", stderr)
	count := fs.Int("n", 0, "exit after this many events (0: until interrupted)")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 1 {
		fmt.Fprintln(stderr, "usage: rsap tail [<addr>] [-n COUNT] [--json]   (message and spawn events as they happen)")
		return ExitUsage
	}
	req := map[string]any{"op": "tail"}
	if len(pos) == 1 {
		req["to"] = pos[0]
	}
	c, err := adminDial()
	if err != nil {
		return notRunning("tail", stderr)
	}
	defer c.Close()
	b, _ := json.Marshal(req)
	if _, err := c.Write(append(b, '\n')); err != nil {
		return notRunning("tail", stderr)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() { <-sig; c.Close() }()
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	seen := 0
	for sc.Scan() {
		line := sc.Bytes()
		var head struct {
			daemon.OpError
			Event string `json:"event"`
		}
		_ = json.Unmarshal(line, &head)
		if head.Code != "" {
			return opFail("tail", *asJSON, stdout, stderr, head.OpError, head.OpError)
		}
		if head.Event == "tail_started" {
			if !*asJSON {
				fmt.Fprintln(stderr, "watching (Ctrl-C to stop)")
			}
			continue
		}
		if *asJSON {
			fmt.Fprintln(stdout, string(line))
		} else {
			var ev obs.Event
			if json.Unmarshal(line, &ev) != nil {
				continue
			}
			fmt.Fprintln(stdout, formatEvent(ev))
		}
		seen++
		if *count > 0 && seen >= *count {
			return ExitOK
		}
	}
	return ExitOK
}

func formatEvent(ev obs.Event) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %-10s %-12s", ev.TS.Local().Format("15:04:05.000"), ev.Machine, ev.Name)
	for _, kv := range [][2]string{{"to", ev.Entity}, {"peer", ev.Peer}, {"msg", ev.MsgID}, {"result", ev.Result}} {
		if kv[1] != "" {
			fmt.Fprintf(&b, " %s=%s", kv[0], kv[1])
		}
	}
	if ev.Bytes > 0 {
		fmt.Fprintf(&b, " bytes=%d", ev.Bytes)
	}
	return b.String()
}

// --- spool ----------------------------------------------------------------------------------

func cmdSpool(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	const use = "usage: rsap spool ls|stats [--json] | spool purge (<addr> | --all) [--yes] [--json]"
	if len(args) == 0 {
		fmt.Fprintln(stderr, use)
		return ExitUsage
	}
	sub := args[0]
	fs, asJSON := newFlags("spool "+sub, stderr)
	all := fs.Bool("all", false, "purge: every queue")
	yes := fs.Bool("yes", false, "purge: do not ask for confirmation")
	fs.BoolVar(yes, "y", false, "same as --yes")
	pos, err := parseInterspersed(fs, args[1:])
	switch {
	case err != nil:
		return ExitUsage
	case (sub == "ls" || sub == "stats") && len(pos) == 0 && !*all:
	case sub == "purge" && (len(pos) == 1) != *all:
	default:
		fmt.Fprintln(stderr, use)
		return ExitUsage
	}
	req := map[string]any{"op": "spool", "sub": sub, "all": *all, "dry_run": sub == "purge"}
	if len(pos) == 1 {
		req["to"] = pos[0]
	}
	var r daemon.SpoolReply
	if err := adminRPC(req, &r); err != nil {
		return notRunning("spool", stderr)
	}
	if r.Code != "" {
		return opFail("spool "+sub, *asJSON, stdout, stderr, r, r.OpError)
	}
	switch sub {
	case "ls":
		if *asJSON {
			printJSON(stdout, r)
			return ExitOK
		}
		fmt.Fprintf(stdout, "%-24s %-20s %7s %10s %s\n", "DESTINATION", "ALIAS", "QUEUED", "BYTES", "OLDEST")
		for _, d := range r.Dests {
			fmt.Fprintf(stdout, "%-24s %-20s %7d %10d %s\n", d.Dest, orDash(d.Alias), d.Depth, d.Bytes, (time.Duration(d.OldestAgeSec) * time.Second).String())
		}
		if len(r.Dests) == 0 {
			fmt.Fprintln(stdout, "(nothing queued: every message reached its machine)")
		}
		return ExitOK
	case "stats":
		if *asJSON {
			printJSON(stdout, r)
			return ExitOK
		}
		fmt.Fprintf(stdout, "queued %d messages (%d bytes) for %d destinations\n", r.TotalDepth, r.TotalBytes, len(r.Dests))
		fmt.Fprintf(stdout, "since start: appended %d, acknowledged %d, expired %d, refused %d; found %d at start\n",
			r.Appends, r.Acks, r.Expired, r.Rejected, r.Replayed)
		return ExitOK
	}
	// purge: the dry run above counted what would go; now ask
	if r.Purged == 0 {
		if *asJSON {
			printJSON(stdout, r)
		} else {
			fmt.Fprintln(stdout, "nothing queued: nothing to purge")
		}
		return ExitOK
	}
	what := fmt.Sprintf("purging %d queued messages", r.Purged)
	q := fmt.Sprintf("Drop %d queued messages for %d destinations? They will never be delivered.", r.Purged, len(r.Dests))
	if code := confirm(*yes, stdin, stderr, "spool purge", what, q); code != ExitOK {
		return code
	}
	req["dry_run"] = false
	var p daemon.SpoolReply
	if err := adminRPC(req, &p); err != nil {
		return notRunning("spool", stderr)
	}
	if p.Code != "" {
		return opFail("spool purge", *asJSON, stdout, stderr, p, p.OpError)
	}
	if *asJSON {
		printJSON(stdout, p)
		return ExitOK
	}
	fmt.Fprintf(stdout, "purged %d messages\n", p.Purged)
	return ExitOK
}

// --- config show ----------------------------------------------------------------------------

// Setting is one row of `rsap config show`.
type Setting struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	Source  string `json:"source"` // env, file, default
	Meaning string `json:"meaning"`
}

// settings lists what the daemon and CLI read, with the value in force and where it came from.
func settings() []Setting {
	var out []Setting
	env := func(name, def, meaning string) {
		s := Setting{Name: name, Value: def, Source: "default", Meaning: meaning}
		if v, ok := os.LookupEnv(name); ok && v != "" {
			s.Value, s.Source = v, "env"
		}
		out = append(out, s)
	}
	home, _ := os.UserHomeDir()
	env("RSAP_HOME", filepath.Join(home, ".rsap"), "state directory: keys, registry, spool, logs")
	m := Setting{Name: "RSAP_MACHINE", Value: MachineName(), Source: "default", Meaning: "this machine's name (default: the mesh identity, else the hostname)"}
	if v := os.Getenv("RSAP_MACHINE"); v != "" {
		m.Source = "env"
	}
	out = append(out, m)
	env("RSAP_CLAUDE", "claude (from PATH)", "the claude binary sessions are started with")
	env("RSAP_CLAUDE_HOME", filepath.Join(home, ".claude"), "Claude Code's home: session files, transcripts")
	env("RSAP_HOOK_ADDR", "127.0.0.1:47318", "loopback address of the PreToolUse http hook")
	env("RSAP_TAGS", "", "comma-separated tags this machine advertises (spawn --tag)")
	env("RSAP_MAX_ENTITIES", fmt.Sprint(spawn.DefaultMaxEntities), "spawns are refused once the mesh holds this many sessions")
	env("RSAP_SPOOL_MIN_FREE", "536870912", "bytes of free disk below which the spool refuses messages")
	env("RSAP_OBS_OFF", "", "1: no metrics or trace events")
	env("RSAP_REPO", "jymchng/remote-subagent-plugin", "GitHub repository `rsap upgrade` downloads from")
	s := Setting{Name: "claude settings", Value: "(none)", Source: "default", Meaning: "--settings passed to every session (the gateway environment)"}
	if f := settingsFile(); f != "" {
		s.Value, s.Source = f, "file"
	}
	out = append(out, s)
	mc, err := daemon.LoadMeshConfig(filepath.Join(Home(), "mesh.json"))
	l := Setting{Name: "mesh listen", Value: "(not in a mesh)", Source: "default", Meaning: "host:port this machine accepts mesh links on (mesh.json)"}
	p := Setting{Name: "mesh peers", Value: "(none)", Source: "default", Meaning: "machines this one dials (mesh.json)"}
	if err != nil {
		l.Value, l.Source = "unreadable: "+err.Error(), "file"
	} else {
		if mc.Listen != "" {
			l.Value, l.Source = mc.Listen, "file"
		}
		var names []string
		for _, x := range mc.Peers {
			names = append(names, x.Machine+"@"+x.Addr)
		}
		sort.Strings(names)
		if len(names) > 0 {
			p.Value, p.Source = strings.Join(names, ","), "file"
		}
	}
	return append(out, l, p)
}

func cmdConfig(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "show" {
		fmt.Fprintln(stderr, "usage: rsap config show [--json]")
		return ExitUsage
	}
	fs, asJSON := newFlags("config show", stderr)
	if pos, err := parseInterspersed(fs, args[1:]); err != nil || len(pos) != 0 {
		fmt.Fprintln(stderr, "usage: rsap config show [--json]")
		return ExitUsage
	}
	set := settings()
	if *asJSON {
		printJSON(stdout, map[string]any{"settings": set})
		return ExitOK
	}
	for _, s := range set {
		fmt.Fprintf(stdout, "%-20s %-8s %s\n%20s          %s\n", s.Name, s.Source, s.Value, "", s.Meaning)
	}
	fmt.Fprintln(stdout, "\nSettings come from the environment of `rsap serve` (the service file) and RSAP_HOME/mesh.json.")
	return ExitOK
}
