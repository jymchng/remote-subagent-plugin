package cli

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/config"
	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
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
		if m.SSH == daemon.HostCold {
			from := ""
			if m.Via != "" {
				from = " from " + m.Via
			}
			fmt.Fprintf(stdout, "%-16s (over ssh%s, cold: the first session there starts a guest)\n", name, from)
			continue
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
			for _, a := range m.Agents {
				fmt.Fprintf(stdout, "  also %s %s\n", a.Name, a.Version)
			}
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

// cmdAttach is `rsap attach`: it becomes the program of the session's coding agent.
func cmdAttach(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("attach", stderr)
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(stderr, "usage: rsap attach <addr> [--json]   (a background session of this machine)")
		return ExitUsage
	}
	var r daemon.AttachReply
	if err := adminRPC(map[string]any{"op": "attach", "to": pos[0]}, &r); err != nil {
		return notRunning("attach", stderr)
	}
	if r.Code != "" {
		return opFail("attach", *asJSON, stdout, stderr, r, r.OpError)
	}
	if *asJSON {
		r.Env = nil // it can hold a password
		printJSON(stdout, r)
		return ExitOK
	}
	bin, err := exec.LookPath(r.Args[0])
	if err == nil {
		if r.Cwd != "" {
			_ = os.Chdir(r.Cwd)
		}
		err = syscall.Exec(bin, r.Args, append(os.Environ(), r.Env...))
	}
	fmt.Fprintln(stderr, "rsap attach:", err)
	return ExitGeneric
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

func cmdMsg(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("msg", stderr)
	from := fs.String("from", "", "list the messages this session sent")
	n := fs.Int("n", 20, "with --from: how many, newest first")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 1 || (len(pos) == 1) == (*from != "") || *n < 1 {
		fmt.Fprintln(stderr, "usage: rsap msg <msg_id> [--json] | msg --from <addr> [-n N] [--json]")
		return ExitUsage
	}
	req := map[string]any{"op": "msg", "to": *from, "n": *n}
	if len(pos) == 1 {
		req["id"] = pos[0]
	}
	var r daemon.MsgReply
	if err := adminRPC(req, &r); err != nil {
		return notRunning("msg", stderr)
	}
	if r.Code != "" {
		return opFail("msg", *asJSON, stdout, stderr, r, r.OpError)
	}
	if *asJSON {
		printJSON(stdout, r)
		return ExitOK
	}
	fmt.Fprintf(stdout, "%-36s %-9s %-19s %-8s %s\n", "MSG_ID", "STATE", "SENT", "TOOK", "TO")
	for _, m := range r.Messages {
		took := "-"
		if m.State == daemon.MsgWritten || m.State == daemon.MsgDropped {
			took = m.Updated.Sub(m.Accepted).Round(time.Millisecond).String()
		}
		to := m.To
		if m.ToAlias != "" {
			to += " " + m.ToAlias
		}
		if m.Reason != "" {
			to += "  (" + m.Reason + ")"
		}
		fmt.Fprintf(stdout, "%-36s %-9s %-19s %-8s %s\n", m.MsgID, m.State, m.Accepted.Local().Format("2006-01-02 15:04:05"), took, to)
	}
	return ExitOK
}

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
	Name    string `json:"name"`             // "section.key" in config.toml, or a file
	Env     string `json:"env,omitempty"`    // the environment variable that overrides it
	Value   string `json:"value"`            // a list is comma-separated
	Source  string `json:"source"`           // env, file, default
	Origin  string `json:"origin,omitempty"` // "config.toml:12", "config.json", the variable set
	Hot     bool   `json:"hot,omitempty"`    // applied by SIGHUP or `rsap config reload`
	Meaning string `json:"meaning"`
}

// settings lists what the daemon and CLI read, with the value in force and where it came from:
// RSAP_HOME, every config.toml setting, then the files RSAP_HOME holds (P16-R4).
func settings(s *config.Settings) []Setting {
	home, _ := os.UserHomeDir()
	h := Setting{Name: "RSAP_HOME", Env: "RSAP_HOME", Value: filepath.Join(home, ".rsap"), Source: "default", Meaning: "state directory: config.toml, keys, registry, spool, logs"}
	if v := os.Getenv("RSAP_HOME"); v != "" {
		h.Value, h.Source, h.Origin = v, "env", "RSAP_HOME"
	}
	out := []Setting{h}
	for _, v := range s.All() {
		row := Setting{Name: v.Name(), Env: v.Env(), Value: v.Text, Source: v.Source, Origin: v.Origin, Hot: v.Hot, Meaning: v.Meaning}
		if v.Name() == "machine.name" && v.Text == "" {
			row.Value = MachineName()
		}
		out = append(out, row)
	}
	cs := Setting{Name: "claude settings", Value: "(none)", Source: "default", Meaning: "--settings passed to every session (the gateway environment)"}
	if f := settingsFile(); f != "" {
		cs.Value, cs.Source = f, "file"
	}
	out = append(out, cs)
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

const configUsage = "usage: rsap config show|check|reload|example [--json]"

// cmdConfig is `rsap config show|check|reload|example` (P16-R4).
//
//   - show: every setting, its value and where it came from. A bad config.toml is reported and
//     exits 2 after the listing (the values shown are then defaults where the file is wrong).
//   - check: validate config.toml and the environment only; 0 or 2 with the line.
//   - reload: the daemon reads config.toml again and applies the hot settings (as SIGHUP does).
//   - example: a commented config.toml with every setting at its default.
func cmdConfig(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, configUsage)
		return ExitUsage
	}
	sub := args[0]
	switch sub {
	case "show", "check", "reload", "example":
	default:
		fmt.Fprintln(stderr, configUsage)
		return ExitUsage
	}
	fs, asJSON := newFlags("config "+sub, stderr)
	if pos, err := parseInterspersed(fs, args[1:]); err != nil || len(pos) != 0 {
		fmt.Fprintln(stderr, configUsage)
		return ExitUsage
	}
	s, lerr := loadSettings()
	switch sub {
	case "example":
		fmt.Fprint(stdout, config.Example())
		return ExitOK
	case "check":
		if *asJSON {
			r := map[string]any{"file": config.File(Home()), "ok": lerr == nil}
			if lerr != nil {
				r["code"], r["error"] = "bad_config", lerr.Error()
			}
			printJSON(stdout, r)
		} else if lerr == nil {
			fmt.Fprintln(stdout, "ok:", config.File(Home()))
		} else {
			fmt.Fprintln(stderr, "rsap config check:", lerr)
		}
		if lerr != nil {
			return ExitUsage
		}
		return ExitOK
	case "reload":
		var r daemon.ReloadReport
		if err := adminRPC(map[string]any{"op": "reload"}, &r); err != nil {
			fmt.Fprintln(stderr, "rsap config reload: daemon not running (start it with `rsap up`)")
			return ExitNotRunning
		}
		if *asJSON {
			printJSON(stdout, r)
		} else if r.Error != "" {
			fmt.Fprintln(stderr, "rsap config reload:", reloadSummary(r))
		} else {
			fmt.Fprintln(stdout, reloadSummary(r))
		}
		if r.Error != "" {
			return ExitUsage
		}
		return ExitOK
	}
	set := settings(s)
	if *asJSON {
		r := map[string]any{"settings": set, "file": config.File(Home())}
		if lerr != nil {
			r["code"], r["error"] = "bad_config", lerr.Error()
		}
		printJSON(stdout, r)
	} else {
		for _, x := range set {
			src := x.Source
			if x.Origin != "" && x.Source != "default" {
				src += " (" + x.Origin + ")"
			}
			hot := ""
			if x.Hot {
				hot = " [reloads]"
			}
			fmt.Fprintf(stdout, "%-20s %s\n%20s   %s; %s%s", x.Name, x.Value, "", src, x.Meaning, hot)
			if x.Env != "" && x.Env != "RSAP_HOME" {
				fmt.Fprintf(stdout, "; %s", x.Env)
			}
			fmt.Fprintln(stdout)
		}
		fmt.Fprintf(stdout, "\nPrecedence: environment, then %s, then config.json, then the default.\n", config.File(Home()))
		fmt.Fprintln(stdout, "`rsap config example` prints a commented file; `rsap config reload` (or SIGHUP) applies the [reloads] settings.")
	}
	if lerr != nil {
		fmt.Fprintln(stderr, "rsap config show: bad configuration:", lerr)
		return ExitUsage
	}
	return ExitOK
}

// reloadSummary is one line about a reload: what changed, what waits for a restart, or why
// nothing changed.
func reloadSummary(r daemon.ReloadReport) string {
	if r.Error != "" {
		return "bad configuration, nothing changed: " + r.Error
	}
	var parts []string
	for _, c := range r.Applied {
		parts = append(parts, fmt.Sprintf("%s %q -> %q", c.Name, c.From, c.To))
	}
	msg := "reloaded: nothing changed"
	if len(parts) > 0 {
		msg = "reloaded: " + strings.Join(parts, ", ")
	}
	var rs []string
	for _, c := range r.Restart {
		rs = append(rs, c.Name)
	}
	if len(rs) > 0 {
		msg += "; restart the daemon to apply " + strings.Join(rs, ", ")
	}
	return msg
}
