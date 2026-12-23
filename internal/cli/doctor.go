package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/discover"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// The spawn guard's default minimums (PRD-11 P11-R12), mirrored here because spawn keeps
// them private.
const (
	guardMinRAM  = 512 << 20
	guardMinDisk = 512 << 20
)

// stringList collects a repeatable flag.
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// DoctorReport is the --json output of `rsap doctor`.
type DoctorReport struct {
	OK     bool          `json:"ok"` // false when any check failed
	Checks []doctorCheck `json:"checks"`
	// Set only with --fix: what it did, what it declined, and the checks before it ran.
	Fixed   []fixAction   `json:"fixed,omitempty"`
	Refused []fixAction   `json:"fix_refused,omitempty"`
	Before  []doctorCheck `json:"before,omitempty"`
}

// cmdDoctor is `rsap doctor [--json] [--wire] [--fix] [--hooks FILE...]` (PRD-16 P16-R1).
// It needs no daemon: with the daemon down it reports that and still runs the file and
// system checks.
func cmdDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "machine-readable output")
	wireCheck := fs.Bool("wire", false, "self-test the Claude-facing wire formats (needs no daemon or model)")
	fix := fs.Bool("fix", false, "apply safe, reversible repairs for what doctor reports")
	var hookFiles stringList
	fs.Var(&hookFiles, "hooks", "lint a Claude Code hooks.json (repeatable; extra FILEs may follow the flag)")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return ExitUsage
	}
	// `--hooks A B`: positional words after --hooks are more hooks files.
	hookFiles = append(hookFiles, pos...)

	cfg := daemonConfig()
	rep := DoctorReport{OK: true, Checks: runChecks(cfg, hookFiles, *wireCheck)}
	if *fix {
		rep.Before = rep.Checks
		rep.Fixed, rep.Refused = applyFixes(cfg, hookFiles)
		rep.Checks = runChecks(cfg, hookFiles, *wireCheck)
	}
	for _, c := range rep.Checks {
		if c.Level == levelFail {
			rep.OK = false
		}
	}
	if *asJSON {
		if *fix && rep.Fixed == nil {
			rep.Fixed = []fixAction{}
		}
		printJSON(stdout, rep)
	} else {
		if *fix {
			printBefore(stdout, rep.Before)
			if len(rep.Fixed) == 0 && len(rep.Refused) == 0 {
				fmt.Fprintln(stdout, "fix: nothing to repair")
			}
			for _, a := range rep.Fixed {
				fmt.Fprintf(stdout, "fixed: %s %s: %s\n", a.Action, a.Path, a.Detail)
			}
			for _, a := range rep.Refused {
				fmt.Fprintf(stdout, "not fixed: %s %s: %s\n", a.Action, a.Path, a.Detail)
			}
			fmt.Fprintln(stdout, "--- checks after --fix ---")
		}
		printChecks(stdout, rep.Checks)
	}
	if !rep.OK {
		return ExitGeneric
	}
	return ExitOK
}

// runChecks runs every check and returns the results in order.
func runChecks(cfg daemon.Config, hookFiles []string, wireToo bool) []doctorCheck {
	var checks []doctorCheck
	add := func(c ...doctorCheck) { checks = append(checks, c...) }

	up := running()
	if up {
		var st daemon.Status
		if err := adminRPC(map[string]any{"op": "status"}, &st); err != nil {
			add(doctorCheck{Name: "daemon", Level: levelFail, Detail: "admin socket accepts connections but status failed: " + err.Error(),
				Fix: "restart it: `rsap down && rsap up`"})
		} else {
			add(doctorCheck{Name: "daemon", Level: levelOK, Detail: fmt.Sprintf("running, machine %s, pid %d", st.Machine, st.PID)})
		}
	} else {
		add(doctorCheck{Name: "daemon", Level: levelFail, Detail: "not reachable on " + cfg.AdminSocket(),
			Fix: "start it with `rsap up`. Until then LocalClaudeSession calls fail with \"Agent type not found\" (PRD-14 P14-R5)"})
	}
	if up {
		add(checkMesh()...)
	}
	add(checkAgents(cfg)...)
	add(checkPermissions(cfg, up)...)
	add(checkHookURL(cfg, up))
	add(checkSessionsDir())
	add(checkResources(cfg)...)
	for _, f := range hookFiles {
		add(lintHooksFile(f)...)
	}
	if wireToo {
		add(checkWire()...)
	}
	return checks
}

// printBefore summarises the state before --fix ran.
func printBefore(w io.Writer, before []doctorCheck) {
	nf, nw := countLevels(before)
	fmt.Fprintf(w, "before --fix: %d checks, %d failed, %d warnings\n", len(before), nf, nw)
}

// printChecks prints checks and the summary line.
func printChecks(w io.Writer, checks []doctorCheck) {
	for _, c := range checks {
		fmt.Fprintf(w, "%-4s  %-28s %s\n", strings.ToUpper(c.Level), c.Name, c.Detail)
		if c.Fix != "" && c.Level != levelOK {
			fmt.Fprintf(w, "      fix: %s\n", c.Fix)
		}
	}
	nf, nw := countLevels(checks)
	fmt.Fprintf(w, "%d checks, %d failed, %d warnings\n", len(checks), nf, nw)
}

func countLevels(checks []doctorCheck) (nf, nw int) {
	for _, c := range checks {
		switch c.Level {
		case levelFail:
			nf++
		case levelWarn:
			nw++
		}
	}
	return
}

// checkMesh reports peers that cannot be dialled and a mesh that hangs on one listening machine (PRD-32).
func checkMesh() []doctorCheck {
	var r daemon.MeshReply
	if adminRPC(map[string]any{"op": "mesh"}, &r) != nil || !r.InMesh {
		return nil
	}
	var out []doctorCheck
	for a, why := range r.DialErrors {
		out = append(out, doctorCheck{Name: "mesh peer", Level: levelWarn, Detail: "cannot dial " + a + ": " + why})
	}
	listening, members := 0, 0
	for _, m := range r.Machines {
		if m.Left || m.Health != "" {
			continue
		}
		if m.Sponsor != "" {
			continue // an SSH guest
		}
		if members++; !m.OutboundOnly {
			listening++
		}
	}
	c := doctorCheck{Name: "mesh", Level: levelOK, Detail: fmt.Sprintf("%d machines, %d accept connections", members, listening)}
	if members > 2 && listening < 2 {
		c.Level = levelWarn
		c.Fix = "every path between the others runs through one machine: let a second one accept connections"
	}
	return append(append(out, c), checkSSH()...)
}

// checkSSH looks at the SSH hosts registered here, as the daemon reaches them.
func checkSSH() []doctorCheck {
	var ls daemon.SSHReply
	if adminRPC(map[string]any{"op": "ssh", "sub": "ls"}, &ls) != nil || ls.Code != "" {
		return nil
	}
	var out []doctorCheck
	for _, h := range ls.Hosts {
		if h.Dest == "" {
			continue
		}
		if len(out) == 0 {
			if _, err := exec.LookPath(setting("ssh.binary")); err != nil {
				return []doctorCheck{{Name: "ssh", Level: levelFail, Detail: err.Error(), Fix: "install an ssh client, or set ssh.binary"}}
			}
		}
		c := doctorCheck{Name: "ssh host", Level: levelOK, Detail: h.Name + ": " + h.State}
		var r daemon.SSHReply
		if h.State != daemon.HostWarm {
			req := map[string]any{"op": "ssh", "sub": "test", "machine": h.Name, "agent_sock": os.Getenv("SSH_AUTH_SOCK")}
			if err := adminRPCTimeout(req, &r, 40*time.Second); err != nil {
				r.Error = err.Error()
			}
		}
		if r.Error != "" {
			c.Level, c.Detail, c.Fix = levelWarn, h.Name+": "+r.Error, "`rsap ssh test "+h.Name+"` in a terminal tries again"
		}
		out = append(out, c)
	}
	return out
}

// checkAgents looks at Claude Code and the other coding agents. A machine needs at least one.
func checkAgents(cfg daemon.Config) []doctorCheck {
	claude := checkClaude()
	out := []doctorCheck{claude}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, i := range agent.Infos {
		bin := cfg.Agents[i.Name]
		if bin == "off" {
			continue
		}
		if bin == "" {
			bin = i.Name
		}
		v, err := agent.New(i.Name, agent.Host{Bin: bin, Env: os.Environ()}, "").Version(ctx)
		c := doctorCheck{Name: i.Name, Level: levelOK, Detail: "version " + v}
		var known *agent.Error
		switch {
		case errors.As(err, &known) && known.Code == "agent_missing" && cfg.Agents[i.Name] == "":
			continue // not everybody has it
		case err != nil:
			c.Level, c.Detail, c.Fix = levelWarn, err.Error(), "correct agents."+i.Name+" in config.toml (\"off\": RSAP leaves "+i.Name+" alone)"
		default:
			if err := i.CheckVersion(v); err != nil {
				c.Level, c.Detail, c.Fix = levelWarn, err.Error(), "install a version that fits; until then --with "+i.Name+" is refused"
			}
		}
		out = append(out, c)
	}
	if _, err := exec.LookPath(claudeBin()); err != nil && len(out) > 1 {
		out[0].Level = levelWarn
		out[0].Detail += "; sessions of the other coding agents work without it"
	}
	return out
}

func checkClaude() doctorCheck {
	bin := claudeBin()
	path, err := exec.LookPath(bin)
	if err != nil {
		return doctorCheck{Name: "claude", Level: levelFail, Detail: fmt.Sprintf("%q not found on PATH", bin),
			Fix: "install Claude Code, or set RSAP_CLAUDE to its path"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return doctorCheck{Name: "claude", Level: levelFail, Detail: fmt.Sprintf("%s --version failed: %v", path, err),
			Fix: "run `claude --version` by hand and fix what it reports"}
	}
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return doctorCheck{Name: "claude", Level: levelFail, Detail: path + " printed no version", Fix: "reinstall Claude Code"}
	}
	in, ok := discover.InTestedRange(f[0])
	switch {
	case !ok:
		return doctorCheck{Name: "claude", Level: levelWarn, Detail: fmt.Sprintf("%s: cannot parse version %q", path, f[0]),
			Fix: fmt.Sprintf("RSAP is tested with Claude Code %s to %s", discover.TestedMin, discover.TestedMax)}
	case !in:
		return doctorCheck{Name: "claude", Level: levelWarn, Detail: fmt.Sprintf("%s version %s is outside the tested range %s to %s", path, f[0], discover.TestedMin, discover.TestedMax),
			Fix: fmt.Sprintf("install a Claude Code version from %s to %s if spawning misbehaves", discover.TestedMin, discover.TestedMax)}
	}
	return doctorCheck{Name: "claude", Level: levelOK, Detail: fmt.Sprintf("%s version %s (tested %s to %s)", path, f[0], discover.TestedMin, discover.TestedMax)}
}

// unsafeMode is a non-nil description when a path is accessible to group or others.
func looseMode(path string, want os.FileMode) (string, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return err.Error(), true
	}
	m := st.Mode().Perm()
	if want != 0 {
		return fmt.Sprintf("mode %04o, want %04o", m, want), m != want
	}
	return fmt.Sprintf("mode %04o", m), m&0o077 != 0
}

func checkPermissions(cfg daemon.Config, up bool) []doctorCheck {
	var out []doctorCheck
	if _, err := os.Stat(cfg.Home); err != nil {
		return []doctorCheck{{Name: "permissions", Level: levelWarn, Detail: cfg.Home + " does not exist yet",
			Fix: "`rsap up` creates it with mode 0700"}}
	}
	if d, bad := looseMode(cfg.Home, 0o700); bad {
		out = append(out, doctorCheck{Name: "RSAP_HOME mode", Level: levelFail, Detail: cfg.Home + ": " + d,
			Fix: "chmod 700 " + cfg.Home})
	} else {
		out = append(out, doctorCheck{Name: "RSAP_HOME mode", Level: levelOK, Detail: cfg.Home + ": " + d})
	}
	for _, p := range []struct{ name, path string }{{"hook.token mode", cfg.TokenFile()}, {"admin socket mode", cfg.AdminSocket()}} {
		d, bad := looseMode(p.path, 0)
		_, err := os.Stat(p.path)
		switch {
		case err != nil && os.IsNotExist(err):
			lv := levelWarn
			out = append(out, doctorCheck{Name: p.name, Level: lv, Detail: p.path + " does not exist",
				Fix: "`rsap up` creates it (mode 0600)"})
		case bad:
			out = append(out, doctorCheck{Name: p.name, Level: levelFail, Detail: p.path + ": " + d + " is accessible to group or others",
				Fix: "chmod 600 " + p.path + " (the token and admin socket are the daemon's credentials)"})
		default:
			out = append(out, doctorCheck{Name: p.name, Level: levelOK, Detail: p.path + ": " + d})
		}
	}
	return out
}

func checkHookURL(cfg daemon.Config, up bool) doctorCheck {
	missing := levelFail
	if !up {
		missing = levelWarn // the daemon being down is already reported
	}
	b, err := os.ReadFile(cfg.PortFile())
	if err != nil {
		return doctorCheck{Name: "hook endpoint", Level: missing, Detail: cfg.PortFile() + " not found: no daemon has published a hook port",
			Fix: "start the daemon with `rsap up`"}
	}
	port := strings.TrimSpace(string(b))
	url := "http://127.0.0.1:" + port + hook.PathHealthz
	req, _ := http.NewRequest("GET", url, nil)
	if tok, err := hook.LoadToken(cfg.TokenFile()); err == nil {
		req.Header.Set("Authorization", "Bearer "+string(tok))
	}
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return doctorCheck{Name: "hook endpoint", Level: missing, Detail: fmt.Sprintf("GET %s failed: %v", url, err),
			Fix: "the port file is stale or the daemon is down: `rsap restart` is `rsap down && rsap up`"}
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return doctorCheck{Name: "hook endpoint", Level: levelFail, Detail: fmt.Sprintf("GET %s answered %d", url, resp.StatusCode),
			Fix: "check hook.token is the one the daemon loaded: `rsap down && rsap up`"}
	}
	return doctorCheck{Name: "hook endpoint", Level: levelOK, Detail: "GET " + url + " answered 200"}
}

func checkSessionsDir() doctorCheck {
	home := setting("claude.home")
	if home == "" {
		u, err := os.UserHomeDir()
		if err != nil {
			return doctorCheck{Name: "claude sessions dir", Level: levelWarn, Detail: "cannot find the home directory: " + err.Error(),
				Fix: "set RSAP_CLAUDE_HOME"}
		}
		home = filepath.Join(u, ".claude")
	}
	dir := filepath.Join(home, "sessions")
	ents, err := os.ReadDir(dir)
	switch {
	case err == nil:
		return doctorCheck{Name: "claude sessions dir", Level: levelOK, Detail: fmt.Sprintf("%s readable (%d entries)", dir, len(ents))}
	case os.IsNotExist(err):
		return doctorCheck{Name: "claude sessions dir", Level: levelWarn, Detail: dir + " does not exist yet (no Claude Code session has run here)",
			Fix: "run `claude` once, or set RSAP_CLAUDE_HOME if Claude's home is elsewhere"}
	}
	return doctorCheck{Name: "claude sessions dir", Level: levelFail, Detail: fmt.Sprintf("cannot read %s: %v", dir, err),
		Fix: "fix its permissions: discovery cannot see foreground sessions without it"}
}

func checkResources(cfg daemon.Config) []doctorCheck {
	var out []doctorCheck
	dir := cfg.WorkDir
	if dir == "" {
		dir = filepath.Join(cfg.Home, "work")
	}
	for {
		if _, err := os.Stat(dir); err == nil || dir == "/" || dir == "." {
			break
		}
		dir = filepath.Dir(dir)
	}
	if err := spawn.DefaultGuard("", guardMinRAM, 0)(); err != nil {
		out = append(out, doctorCheck{Name: "free RAM", Level: levelFail, Detail: err.Error(),
			Fix: "free memory: spawns are refused below the minimum (resource_exhausted)"})
	} else {
		out = append(out, doctorCheck{Name: "free RAM", Level: levelOK, Detail: fmt.Sprintf("at least the spawn guard minimum (%d MiB) is free", guardMinRAM>>20)})
	}
	if err := spawn.DefaultGuard(dir, 0, guardMinDisk)(); err != nil {
		out = append(out, doctorCheck{Name: "free disk", Level: levelFail, Detail: err.Error(),
			Fix: "free disk space under " + dir + ": spawns are refused below the minimum (resource_exhausted)"})
	} else {
		out = append(out, doctorCheck{Name: "free disk", Level: levelOK, Detail: fmt.Sprintf("at least the spawn guard minimum (%d MiB) is free under %s", guardMinDisk>>20, dir)})
	}
	return out
}
