package cli

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
)

// The commands of the session policies (PRD-26): `rsap policy`, `rsap gc`, and the flags of `rsap spawn`.

// policyFlags adds --timeout, --idle-stop and --max-turns. The daemon reads what they say.
func policyFlags(fs *flag.FlagSet) (into func(req map[string]any)) {
	timeout := fs.String("timeout", "", "stop the session this long after its start, whatever it does, e.g. 2h (0: never)")
	idle := fs.String("idle-stop", "", "stop the session when it has had no work for this long, e.g. 30m; a message wakes it (0: never)")
	turns := fs.String("max-turns", "", "stop the session for good after this many turns (0: no limit)")
	return func(req map[string]any) {
		req["timeout"], req["idle_stop"], req["max_turns"] = *timeout, *idle, *turns
	}
}

func cmdPolicy(args []string, stdout, stderr io.Writer) int {
	const use = "usage: rsap policy show <addr> [--json] | policy set <addr> [--timeout D] [--idle-stop D] [--max-turns N] [--json]"
	if len(args) == 0 || args[0] != "show" && args[0] != "set" {
		fmt.Fprintln(stderr, use)
		return ExitUsage
	}
	sub := args[0]
	fs, asJSON := newFlags("policy "+sub, stderr)
	req := map[string]any{"op": "policy", "sub": sub}
	into := func(map[string]any) {}
	if sub == "set" {
		into = policyFlags(fs)
	}
	pos, err := parseInterspersed(fs, args[1:])
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(stderr, use)
		return ExitUsage
	}
	into(req)
	req["to"] = pos[0]
	var r daemon.PolicyReply
	if err := adminRPCTimeout(req, &r, 30*time.Second); err != nil {
		return notRunning("policy", stderr)
	}
	if r.Code != "" {
		return opFail("policy "+sub, *asJSON, stdout, stderr, r, r.OpError)
	}
	if *asJSON {
		printJSON(stdout, r)
		return ExitOK
	}
	printPolicy(stdout, r.PolicyInfo, time.Now())
	return ExitOK
}

func printPolicy(w io.Writer, p daemon.PolicyInfo, now time.Time) {
	fmt.Fprintf(w, "%s (%s) %s\n", p.ID, p.Alias, p.Status)
	runs := p.Status != "stopped" && p.Status != "orphaned"
	line := func(name, val, more string) {
		if val == "" {
			val = "none"
		}
		if more != "" {
			val += ", " + more
		}
		fmt.Fprintf(w, "  %-11s %s\n", name+":", val)
	}
	timeout, idle, turns := "", "", ""
	if p.TimeoutAt != nil && runs {
		timeout = "over " + in(*p.TimeoutAt, now)
	}
	if p.IdleStopAt != nil {
		idle = "due " + in(*p.IdleStopAt, now)
	} else if p.IdleStop != "" && p.IdleStop != "0" && runs {
		idle = "at work now"
	}
	line("timeout", p.Timeout, timeout)
	if p.IdleStop == "0" {
		p.IdleStop, idle = "never", "not even to make room for another session"
	}
	line("idle stop", p.IdleStop, idle)
	n := ""
	if p.TurnsLeft != nil {
		n, turns = fmt.Sprint(p.MaxTurns), fmt.Sprintf("%d left", *p.TurnsLeft)
	}
	line("max turns", n, turns)
	if p.KeepWorkdir {
		line("work dir", "kept by `rsap gc`", "")
	}
	if p.Refuses != "" {
		fmt.Fprintf(w, "  takes no messages (%s): %s\n", p.Refuses, p.Reason)
	}
}

// in says how far away t is: "in 1h5m", or "now".
func in(t, now time.Time) string {
	d := t.Sub(now)
	switch {
	case d < time.Second:
		return "now"
	case d < time.Minute:
		return "in " + d.Round(time.Second).String()
	case d < 48*time.Hour:
		return "in " + strings.TrimSuffix(d.Round(time.Minute).String(), "0s")
	}
	return fmt.Sprintf("in %dd", int(d.Hours()/24))
}

// deadlines is what `rsap ls` puts at the end of a line (P26-R7).
func deadlines(e daemon.Listed, now time.Time) string {
	var l []string
	if e.Refuses != "" {
		l = append(l, e.Refuses)
	} else if e.Status != "stopped" && e.Status != "orphaned" {
		if e.StuckFor != "" {
			l = append(l, "stuck? nothing written for "+e.StuckFor)
		}
		if e.IdleStopAt != nil {
			l = append(l, "idle stop "+in(*e.IdleStopAt, now))
		} else if e.IdleStop != "" && e.IdleStop != "0" {
			l = append(l, "idle stop after "+e.IdleStop)
		}
		if e.TimeoutAt != nil {
			l = append(l, "time limit "+in(*e.TimeoutAt, now))
		}
		if e.TurnsLeft != nil {
			l = append(l, fmt.Sprintf("%d turn(s) left", *e.TurnsLeft))
		}
	}
	if len(l) == 0 {
		return ""
	}
	return "  [" + strings.Join(l, ", ") + "]"
}

func cmdGC(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("gc", stderr)
	dry := fs.Bool("dry-run", false, "only show what would be removed")
	ignored := fs.Bool("ignored", false, "also delete files that Git ignores (.env, databases, build output); without it they keep a session")
	older := fs.String("older-than", "7d", "only sessions stopped for longer than this")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 0 {
		fmt.Fprintln(stderr, "usage: rsap gc [--dry-run] [--ignored] [--older-than 7d] [--json]")
		return ExitUsage
	}
	var r daemon.GCReply
	if err := adminRPCTimeout(map[string]any{"op": "gc", "dry_run": *dry, "ignored": *ignored, "older_than": *older}, &r, 30*time.Minute); err != nil {
		if running() {
			fmt.Fprintln(stderr, "rsap gc:", err)
			return ExitGeneric
		}
		return notRunning("gc", stderr)
	}
	if r.Code != "" {
		return opFail("gc", *asJSON, stdout, stderr, r, r.OpError)
	}
	if *asJSON {
		printJSON(stdout, r)
		return ExitOK
	}
	verb := "removed"
	if r.DryRun {
		verb = "would remove"
	}
	for _, x := range r.Removed {
		what := "its entry"
		if x.Dir != "" {
			what += " and " + x.Dir
		}
		if x.Ignored != "" {
			what += ", with files that Git ignores, such as " + x.Ignored
		}
		fmt.Fprintf(stdout, "%s %s (%s), stopped %s: %s\n", verb, x.ID, x.Alias, x.StoppedAt.Local().Format("2006-01-02 15:04"), what)
	}
	for _, x := range r.Kept {
		at := ""
		if x.Dir != "" {
			at = " with " + x.Dir
		}
		fmt.Fprintf(stdout, "kept %s (%s)%s: %s\n", x.ID, x.Alias, at, x.Why)
	}
	if len(r.Removed)+len(r.Kept) == 0 {
		fmt.Fprintf(stdout, "no session of this machine has been stopped for longer than %s\n", *older)
	}
	return ExitOK
}
