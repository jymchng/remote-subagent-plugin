package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/sshhost"
)

// rsap ssh: hosts that are no machines of the mesh, on which sessions run all the same (PRD-35).

const sshUsage = `usage: rsap ssh add <name> <[user@]host> [--port P] [--identity FILE] [--auto true|false|cold] [--forward-settings]
                    [--discover] [--guest-dir DIR] [--claude-path FILE] [--no-probe]
       rsap ssh ls [--json]
       rsap ssh test <name> [--json]
       rsap ssh attach <name> [--takeover] [--json]
       rsap ssh promote <name> [--token TOKEN] [--json]
       rsap ssh rm <name> [--purge] [--yes] [--json]`

func cmdSSH(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	usage := func() int { fmt.Fprintln(stderr, sshUsage); return ExitUsage }
	if len(args) == 0 {
		return usage()
	}
	sub, args := args[0], args[1:]
	fs, asJSON := newFlags("ssh "+sub, stderr)
	var h sshhost.Host
	var noProbe, takeover, purge, yes bool
	var token string
	want := 1
	switch sub {
	case "add":
		want = 2
		fs.IntVar(&h.Port, "port", 0, "the SSH port (default: what your ssh configuration says)")
		fs.StringVar(&h.Identity, "identity", "", "private key file")
		fs.StringVar(&h.Auto, "auto", "", "may --machine auto choose this host: true (while its guest runs), false, or cold (it may start one)")
		fs.BoolVar(&h.ForwardSettings, "forward-settings", false, "give the sessions there this machine's claude-settings.json (it may hold a token) and the logins of its other coding agents")
		fs.BoolVar(&h.Discover, "discover", false, "also list sessions on the host that RSAP did not start")
		fs.StringVar(&h.GuestDir, "guest-dir", "", "where the guest lives on the host (default ~/.rsap-guest)")
		fs.StringVar(&h.ClaudePath, "claude-path", "", "the claude to run there (default: the login shell's)")
		fs.BoolVar(&noProbe, "no-probe", false, "register the host without connecting to it")
	case "ls":
		want = 0
	case "test":
	case "attach":
		fs.BoolVar(&takeover, "takeover", false, "take a guest away from the machine it works for now")
	case "promote":
		fs.StringVar(&token, "token", "", "a join token of the founder (not needed on the founder)")
	case "rm":
		fs.BoolVar(&purge, "purge", false, "stop the sessions there and delete everything RSAP wrote on the host")
		fs.BoolVar(&yes, "yes", false, "do not ask")
	default:
		return usage()
	}
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return ExitUsage
	}
	if len(pos) != want {
		return usage()
	}
	var ls daemon.SSHReply
	if err := adminRPC(map[string]any{"op": "ssh", "sub": "ls"}, &ls); err != nil {
		return notRunning("ssh "+sub, stderr)
	}
	if ls.Code != "" {
		return opFail("ssh "+sub, *asJSON, stdout, stderr, ls, ls.OpError)
	}
	call := func(req map[string]any) (daemon.SSHReply, int) {
		req["op"], req["sub"], req["agent_sock"] = "ssh", sub, os.Getenv("SSH_AUTH_SOCK")
		var r daemon.SSHReply
		if err := adminRPCTimeout(req, &r, 2*sshhost.BootstrapTimeout); err != nil {
			fmt.Fprintf(stderr, "rsap ssh %s: %v\n", sub, err)
			return r, ExitGeneric
		}
		if r.Code != "" {
			return r, opFail("ssh "+sub, *asJSON, stdout, stderr, r, r.OpError)
		}
		return r, ExitOK
	}
	switch sub {
	case "ls":
		if *asJSON {
			printJSON(stdout, map[string]any{"hosts": ls.Hosts})
			return ExitOK
		}
		printHosts(stdout, ls.Hosts)
		return ExitOK
	case "add":
		h.Name, h.Dest, h.ForwardLogins = pos[0], pos[1], h.ForwardSettings
		if h.Identity, err = absPath(h.Identity); err == nil {
			err = h.Validate()
		}
		if err != nil {
			fmt.Fprintln(stderr, "rsap ssh add:", err)
			return ExitUsage
		}
		var p *sshhost.Probe
		if !noProbe {
			if p, err = probeHost(h, ls.MeshID, stdin); err != nil {
				e := daemon.OpError{Code: errCode(err), Error: err.Error() + " (not registered; --no-probe registers a host that cannot be reached now)"}
				return opFail("ssh add", *asJSON, stdout, stderr, daemon.SSHReply{OpError: e, Probe: p}, e)
			}
		}
		if _, code := call(map[string]any{"host": h}); code != ExitOK {
			return code
		}
		if *asJSON {
			printJSON(stdout, daemon.SSHReply{Probe: p})
			return ExitOK
		}
		if p != nil {
			printProbe(stdout, h, *p)
		}
		fmt.Fprintf(stdout, "%s is registered: every machine of the mesh can now start sessions there (--machine %s)\n", h.Name, h.Name)
		return ExitOK
	}

	var row *daemon.SSHHostRow
	for i := range ls.Hosts {
		if ls.Hosts[i].Name == pos[0] {
			row = &ls.Hosts[i]
		}
	}
	if row == nil || row.Dest == "" {
		e := daemon.OpError{Code: "not_found", Error: fmt.Sprintf("no SSH host is registered as %q here (see `rsap ssh ls`)", pos[0])}
		if row != nil {
			e.Error = fmt.Sprintf("%s is registered on %s: run this there", pos[0], row.Sponsor)
		}
		return opFail("ssh "+sub, *asJSON, stdout, stderr, daemon.SSHReply{OpError: e}, e)
	}
	req := map[string]any{"machine": pos[0]}
	switch sub {
	case "test":
		p, err := probeHost(row.Host, ls.MeshID, stdin)
		if err != nil {
			e := daemon.OpError{Code: errCode(err), Error: err.Error()}
			if p != nil && !*asJSON {
				printProbe(stdout, row.Host, *p)
			}
			return opFail("ssh test", *asJSON, stdout, stderr, daemon.SSHReply{OpError: e, Probe: p}, e)
		}
		if *asJSON {
			printJSON(stdout, daemon.SSHReply{Probe: p})
		} else {
			printProbe(stdout, row.Host, *p)
		}
		return ExitOK
	case "attach":
		req["all"] = takeover
	case "promote":
		req["text"] = token
	case "rm":
		if purge {
			what := fmt.Sprintf("%s: its sessions (%d) are stopped, and the guest and all it wrote there are deleted", pos[0], row.Sessions)
			if code := confirm(yes, stdin, stderr, "ssh rm --purge", what, "Purge "+pos[0]+"?"); code != ExitOK {
				return code
			}
		} else if row.Sessions > 0 {
			fmt.Fprintf(stderr, "note: %d session(s) keep running on %s and can no longer be reached (--purge stops them)\n", row.Sessions, pos[0])
		}
		req["all"] = purge
	}
	r, code := call(req)
	if code != ExitOK {
		return code
	}
	if *asJSON {
		printJSON(stdout, r)
		return ExitOK
	}
	switch sub {
	case "attach":
		if r.Note == "" {
			r.Note = "already attached"
		}
		fmt.Fprintf(stdout, "%s: %s\n", pos[0], r.Note)
	case "promote":
		fmt.Fprintf(stdout, "%s is a machine of the mesh now, under the same name; its sessions went on running\n", pos[0])
		if r.Note != "" {
			fmt.Fprintln(stdout, r.Note)
		}
	case "rm":
		if purge {
			fmt.Fprintf(stdout, "%s: purged and forgotten. What stays there is yours:\n", pos[0])
			for _, l := range r.Left {
				fmt.Fprintln(stdout, "  "+l)
			}
		} else {
			fmt.Fprintf(stdout, "%s: forgotten\n", pos[0])
		}
	}
	return ExitOK
}

func absPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		u, err := os.UserHomeDir()
		return filepath.Join(u, rest), err
	}
	return filepath.Abs(p)
}

func errCode(err error) string {
	if ce, ok := err.(interface{ ErrorCode() string }); ok {
		return ce.ErrorCode()
	}
	return "error"
}

// probeHost connects as the daemon will, that is without a question. On a terminal it first lets ssh ask when that is
// what is missing: an unknown host key, a key's passphrase.
func probeHost(h sshhost.Host, meshID string, stdin io.Reader) (*sshhost.Probe, error) {
	open := func(interactive bool, most time.Duration) (*sshhost.Probe, error) {
		ctx, cancel := context.WithTimeout(context.Background(), most)
		defer cancel()
		c := sshhost.Client{Host: h, MeshShort: sshhost.MeshShort(meshID), Interactive: interactive}
		s, err := c.Open(ctx, "")
		if err != nil {
			return nil, err
		}
		defer s.Close()
		return &s.Probe, s.Check()
	}
	p, err := open(false, time.Minute)
	if code := errCode(err); err != nil && (code == sshhost.CodeHostKey || code == sshhost.CodeAuth) && isTerminal(stdin) &&
		!strings.Contains(err.Error(), "accepted earlier") {
		if _, ierr := open(true, 5*time.Minute); ierr == nil || p != nil {
			p, err = open(false, time.Minute)
		}
	}
	return p, err
}

func printProbe(w io.Writer, h sshhost.Host, p sshhost.Probe) {
	name := h.Name
	claude := "no Claude Code found"
	if p.Claude != "" {
		claude = strings.TrimSpace("claude " + p.ClaudeVersion + " at " + p.Claude)
	}
	if len(p.Agents) > 0 {
		claude += ", also " + strings.Join(p.Agents, ", ")
	}
	ram := ""
	if p.RAMFree > 0 {
		ram = human(p.RAMFree) + " RAM and "
	}
	fmt.Fprintf(w, "%s: %s/%s, %s%s disk free, %s, guest: %s\n", name, p.OS, p.Arch, ram, human(p.DiskFree), claude, p.Guest)
	if p.Claude != "" && p.Login == "no" && !h.ForwardSettings {
		fmt.Fprintf(w, "note: Claude Code seems not to be logged in on %s. Log in there, or register it with --forward-settings.\n", name)
	}
	if h.ForwardLogins {
		have := agent.Logins(p.Agents, os.Environ())
		for _, a := range p.Agents {
			if _, ok := have[a]; ok {
				fmt.Fprintf(w, "%s: this machine's login goes there with the first session, unless it has its own\n", agent.Title(a))
			} else {
				fmt.Fprintf(w, "note: no login of %s to give: there is no %s here\n", agent.Title(a), agent.LoginFile(a, os.Environ()))
			}
		}
	}
}

func printHosts(w io.Writer, hosts []daemon.SSHHostRow) {
	if len(hosts) == 0 {
		fmt.Fprintln(w, "no SSH hosts (rsap ssh add NAME DEST registers one)")
		return
	}
	fmt.Fprintf(w, "%-20s %-12s %-9s %-16s %s\n", "HOST", "STATE", "SESSIONS", "SPONSOR", "DESTINATION")
	for _, h := range hosts {
		dest := orDash(h.Dest)
		if h.Port != 0 {
			dest += fmt.Sprintf(" port %d", h.Port)
		}
		if h.AdHoc {
			dest += " (not registered)"
		}
		fmt.Fprintf(w, "%-20s %-12s %-9d %-16s %s\n", h.Name, h.State, h.Sessions, h.Sponsor, dest)
		if h.Error != "" {
			fmt.Fprintf(w, "  %s\n", h.Error)
		}
	}
}
