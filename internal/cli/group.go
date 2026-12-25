package cli

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
)

// `rsap group` and the fan-out flags of `rsap spawn` (PRD-30).

func isGroup(addr string) bool {
	return strings.HasPrefix(addr, "@group:") || strings.HasPrefix(addr, "group:") || strings.Contains(addr, "/@group:")
}

// fanFlags adds the flags of a fan-out. into puts them in the request; n is how many sessions are asked for, as far as this
// side knows.
func fanFlags(fs *flag.FlagSet) (into func(req map[string]any, wait time.Duration) (timeout time.Duration, err error)) {
	fs.String("count", "", "start this many sessions with the same prompt")
	fs.String("each", "", `start one session per item, as in "a|b|c"; {item} and {index} in the prompt stand for it`)
	fs.String("each-file", "", "the same with the lines of this file")
	fs.String("group", "", "put the sessions in this group (default with several: one named after --name)")
	fs.String("spread", "", "with --machine auto, machine: no machine gets a second session before every other has one")
	return func(req map[string]any, wait time.Duration) (time.Duration, error) {
		given := map[string]string{}
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "count", "each", "each-file", "group", "spread":
				given[f.Name] = f.Value.String()
			}
		})
		if len(given) == 0 {
			return wait, nil
		}
		f, err := hook.ParseFan(given)
		if err != nil {
			return 0, err
		}
		if f.EachFile != "" {
			if f.EachFile, err = filepath.Abs(f.EachFile); err != nil {
				return 0, err
			}
			wait += 5 * time.Minute
		}
		req["fan"] = f
		return wait + time.Duration(max(f.Count, len(f.Each)))*20*time.Second, nil
	}
}

// printFan prints the reply to a fan-out: what started, what did not and why.
func printFan(r daemon.SpawnReply, asJSON bool, stdout, stderr io.Writer) int {
	exit := ExitOK
	if !r.OK {
		exit = exitForCode(r.Code)
	}
	if asJSON {
		printJSON(stdout, r)
		return exit
	}
	started := 0
	for _, s := range r.Sessions {
		name := s.Alias
		if s.Item != "" {
			name += " {" + s.Item + "}"
		}
		if !s.OK {
			fmt.Fprintf(stderr, "not started: %s: [%s] %s\n", name, s.Code, s.Error)
			continue
		}
		started++
		fmt.Fprintf(stdout, "spawned [%s] %s on %s\n  id:      %s\n  address: %s\n", s.Label, name, s.Machine, s.ID, s.Address)
		if s.Placement != "" {
			fmt.Fprintf(stdout, "  placed:  %s\n", s.Placement)
		}
		if s.Branch != "" {
			fmt.Fprintf(stdout, "  branch:  %s\n  cwd:     %s\n", s.Branch, s.Cwd)
		}
		if s.Note != "" {
			fmt.Fprintf(stdout, "  note:    %s\n", s.Note)
		}
		if s.FirstReply != "" {
			fmt.Fprintf(stdout, "  first reply:\n%s\n", s.FirstReply)
		}
	}
	if started > 0 {
		fmt.Fprintf(stdout, "group %s: %d session(s), %s\nwait for their answers with: rsap wait @group:%s\n", r.Group, started, r.GroupAddress, r.Group)
	}
	if !r.OK {
		fmt.Fprintf(stderr, "rsap spawn: [%s] %s\n", r.Code, r.Error)
	}
	return exit
}

func cmdGroup(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("group", stderr)
	pos, err := parseInterspersed(fs, args)
	ok := err == nil && len(pos) > 0
	if ok {
		switch pos[0] {
		case "ls":
			ok = len(pos) <= 2
		case "add", "rm":
			ok = len(pos) >= 3
		default:
			ok = false
		}
	}
	if !ok {
		fmt.Fprintln(stderr, "usage: rsap group ls [<group>] [--json] | group add|rm <group> <addr>... [--json]")
		return ExitUsage
	}
	req := map[string]any{"op": "group", "sub": pos[0]}
	if len(pos) > 1 {
		req["to"], req["addrs"] = pos[1], pos[2:]
	}
	var r daemon.GroupReply
	if err := adminRPC(req, &r); err != nil {
		return notRunning("group", stderr)
	}
	if r.Code != "" {
		return opFail("group "+pos[0], *asJSON, stdout, stderr, r, r.OpError)
	}
	if *asJSON {
		if r.Groups == nil {
			r.Groups = []daemon.GroupInfo{}
		}
		printJSON(stdout, r)
		return ExitOK
	}
	for _, g := range r.Groups {
		fmt.Fprintf(stdout, "%s (%d)  %s\n", g.Name, len(g.Members), g.Address)
		for _, m := range g.Members {
			fmt.Fprintf(stdout, "  %-24s %-20s %s\n", m.ID, orDash(m.Alias), m.Status)
		}
		for _, a := range g.Starting {
			fmt.Fprintf(stdout, "  %-24s %-20s %s\n", "-", a, "being started, or lost")
		}
	}
	if len(r.Groups) == 0 {
		fmt.Fprintln(stdout, "no groups")
	}
	return ExitOK
}
