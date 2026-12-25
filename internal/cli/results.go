package cli

import (
	"cmp"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// result, wait and `send --wait` (PRD-24).

// ExitNeedsInput: the session has stopped to ask something.
const ExitNeedsInput = 9

// promptText is what the arguments say, or standard input for a single "-".
func promptText(args []string, stdin io.Reader) (string, error) {
	if len(args) != 1 || args[0] != "-" || stdin == nil {
		return strings.Join(args, " "), nil
	}
	b, err := io.ReadAll(io.LimitReader(stdin, 8<<20))
	return strings.TrimRight(string(b), "\r\n"), err
}

func stateExit(r daemon.ResultReply) int {
	switch {
	case r.Code != "":
		return opExit(r.Code)
	case r.State == spawn.TurnWorking:
		return ExitTimeout
	case r.State == spawn.TurnNeedsInput:
		return ExitNeedsInput
	case r.State == spawn.TurnDone:
		return ExitOK
	}
	return ExitGeneric
}

func stateText(r daemon.ResultReply) string {
	if r.Dialog == "" {
		return r.State
	}
	return r.State + " (" + r.Dialog + "; answer it with `rsap attach` on its machine)"
}

func resultName(r daemon.ResultReply) string {
	if r.Alias != "" {
		return r.Alias
	}
	return r.ID
}

func cmdResult(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("result", stderr)
	turn := fs.Int("turn", 0, "the answer of this turn, from 1 (default the last finished one)")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 1 || *turn < 0 {
		fmt.Fprintln(stderr, "usage: rsap result <addr> [--turn N] [--json]")
		return ExitUsage
	}
	if daemon.IsGroup(pos[0]) {
		if *turn != 0 {
			fmt.Fprintln(stderr, "rsap result: --turn is for one session")
			return ExitUsage
		}
		return printWait("result", pos, false, true, 0, *asJSON, stdout, stderr)
	}
	var r daemon.ResultReply
	if err := adminRPCTimeout(map[string]any{"op": "result", "to": pos[0], "n": *turn}, &r, 2*time.Minute); err != nil {
		if !running() {
			return notRunning("result", stderr)
		}
		fmt.Fprintln(stderr, "rsap result:", err)
		return ExitTimeout
	}
	if r.Code != "" {
		return opFail("result", *asJSON, stdout, stderr, r, r.OpError)
	}
	exit := stateExit(r)
	if r.State == spawn.TurnWorking && r.Turn > 0 {
		exit = ExitOK // there is an answer to print, the one before
	}
	if *asJSON {
		printJSON(stdout, r)
		return exit
	}
	fmt.Fprintf(stderr, "%s: %s, turn %d of %d\n", resultName(r), stateText(r), r.Turn, r.Turns)
	if r.Text != "" {
		fmt.Fprintln(stdout, r.Text)
	}
	return exit
}

func cmdWait(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("wait", stderr)
	anyOne := fs.Bool("any", false, "return as soon as one of the sessions is done")
	all := fs.Bool("all", false, "wait for all of them (the default)")
	timeout := fs.Duration("timeout", 10*time.Minute, "give up after this long, such as 90s or 2h")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) == 0 || *timeout < 0 || *all && *anyOne {
		fmt.Fprintln(stderr, "usage: rsap wait <addr>|@group:<name>... [--all | --any] [--timeout DURATION] [--json]")
		return ExitUsage
	}
	return printWait("wait", pos, *anyOne, false, *timeout, *asJSON, stdout, stderr)
}

// printWait is `rsap wait`, and with working and no time `rsap result` for a group: also what a session that is at work
// answered before.
func printWait(cmd string, pos []string, anyOne, working bool, timeout time.Duration, asJSON bool, stdout, stderr io.Writer) int {
	var r daemon.WaitReply
	req := map[string]any{"op": "wait", "addrs": pos, "any": anyOne, "wait": timeout.Seconds()}
	if err := adminRPCTimeout(req, &r, timeout+2*time.Minute); err != nil {
		if !running() {
			return notRunning(cmd, stderr)
		}
		fmt.Fprintf(stderr, "rsap %s: %v\n", cmd, err)
		return ExitTimeout
	}
	if asJSON {
		printJSON(stdout, r)
	}
	for i, x := range r.Results {
		if asJSON {
			break
		}
		if x.Code != "" {
			name := cmp.Or(x.Alias, x.Addr)
			if name == "" && i < len(pos) { // a daemon from before groups
				name = pos[i]
			}
			fmt.Fprintf(stderr, "rsap %s: %s: [%s] %s\n", cmd, name, x.Code, x.Error)
			continue
		}
		if len(r.Results) > 1 || x.Group != "" {
			fmt.Fprintf(stdout, "== %s: %s\n", resultName(x), stateText(x))
		} else {
			fmt.Fprintf(stderr, "%s: %s\n", resultName(x), stateText(x))
		}
		if x.Text != "" && (working || x.State != spawn.TurnWorking) {
			fmt.Fprintln(stdout, x.Text)
		}
	}
	return waitExit(r.Results, anyOne)
}

// waitExit is the worst outcome of all sessions, or with --any the outcome of those that are done.
func waitExit(rs []daemon.ResultReply, anyOne bool) int {
	rank := []int{ExitOK, ExitNeedsInput, ExitTimeout, ExitGeneric}
	worst, found := 0, false
	for _, r := range rs {
		if r.Code != "" {
			return opExit(r.Code)
		}
		if anyOne && r.State == spawn.TurnWorking {
			continue
		}
		found = true
		for i, e := range rank {
			if e == stateExit(r) {
				worst = max(worst, i)
			}
		}
	}
	if !found {
		return ExitTimeout
	}
	return rank[worst]
}

func cmdSend(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	fs.SetOutput(stderr)
	wait := fs.Float64("wait", 0, "wait up to this many seconds for the answer and print it")
	err := fs.Parse(args) // stops at the address: the text may start with a dash
	pos := fs.Args()
	if err != nil || len(pos) < 2 || *wait < 0 {
		fmt.Fprintln(stderr, "usage: rsap send [--wait SECONDS] <addr> <text|->")
		return ExitUsage
	}
	text, err := promptText(pos[1:], stdin)
	if err != nil {
		fmt.Fprintln(stderr, "rsap send: reading standard input:", err)
		return ExitGeneric
	}
	before := daemon.ResultReply{}
	if *wait > 0 { // refuses what has no answer to wait for before anything is sent
		if before, err = askResult(pos[0], 0, 0); err == nil && before.Code != "" {
			fmt.Fprintf(stderr, "rsap send: [%s] %s\n", before.Code, before.Error)
			return opExit(before.Code)
		}
	}
	var r daemon.SendReply
	if err := adminRPC(map[string]any{"op": "send", "to": pos[0], "text": text}, &r); err != nil {
		fmt.Fprintln(stderr, "rsap send: daemon not running (start it with `rsap up`)")
		return ExitNotRunning
	}
	if *wait > 0 { // stdout is the answer
		fmt.Fprintln(stderr, r.Result)
	} else {
		fmt.Fprintln(stdout, r.Result)
	}
	if why := whyNotSent(r); why != "" {
		fmt.Fprintln(stderr, "rsap send:", why)
	}
	if r.MsgID != "" {
		fmt.Fprintln(stderr, "msg_id", r.MsgID)
	}
	switch r.Result {
	case "delivered", "queued":
	case "unknown_destination":
		return ExitNotFound
	default:
		return ExitGeneric
	}
	if *wait == 0 {
		return ExitOK
	}
	return awaitAnswer(pos[0], r.MsgID, before.Turns, time.Now().Add(time.Duration(*wait*float64(time.Second))), stdout, stderr)
}

// whyNotSent is the reason to print with the result; the detail of a message that is on its way is of no use to anyone.
func whyNotSent(r daemon.SendReply) string {
	if r.Error == "" && r.Result != "delivered" && r.Result != "queued" {
		return r.Detail
	}
	return r.Error
}

// unmarkedAfter: with delivery.interval at 0 a message carries no mark to find it by. Then the next turn that ends
// counts as its answer.
const unmarkedAfter = 10 * time.Second

func askResult(addr string, after int, wait time.Duration) (r daemon.ResultReply, err error) {
	wait = max(wait, 0)
	err = adminRPCTimeout(map[string]any{"op": "result", "to": addr, "after": after, "wait": wait.Seconds()}, &r, wait+2*time.Minute)
	return r, err
}

// awaitAnswer waits until the message is in the session's transcript, and then for the turn that has it to end.
func awaitAnswer(addr, msgID string, before int, deadline time.Time, stdout, stderr io.Writer) int {
	fail := func(code int, format string, a ...any) int {
		fmt.Fprintf(stderr, "rsap send: "+format+"\n", a...)
		return code
	}
	written := time.Time{}
	for {
		var m daemon.MsgReply
		if err := adminRPCTimeout(map[string]any{"op": "msg", "id": msgID}, &m, 30*time.Second); err != nil {
			return fail(ExitGeneric, "%v", err)
		}
		if m.Code != "" {
			return fail(opExit(m.Code), "[%s] %s", m.Code, m.Error)
		}
		if s := m.Messages[0].State; s == daemon.MsgSeen {
			break
		} else if s == daemon.MsgDropped {
			return fail(ExitGeneric, "the message was dropped: %s", m.Messages[0].Reason)
		} else if s == daemon.MsgWritten && written.IsZero() {
			written = time.Now()
		}
		if !written.IsZero() && time.Since(written) > unmarkedAfter {
			break
		}
		if time.Now().After(deadline) {
			return fail(ExitTimeout, "the session has not read the message yet; see `rsap msg %s`", msgID)
		}
		time.Sleep(300 * time.Millisecond)
	}
	r, err := askResult(addr, before, 0)
	if err == nil && r.Code == "" && r.State == spawn.TurnWorking {
		r, err = askResult(addr, max(before, r.Turns), time.Until(deadline))
	}
	switch {
	case err != nil:
		return fail(ExitGeneric, "%v", err)
	case r.Code != "":
		return fail(opExit(r.Code), "[%s] %s", r.Code, r.Error)
	case r.State == spawn.TurnWorking:
		return fail(ExitTimeout, "no answer yet; it keeps working. Read it later with: rsap result %s", addr)
	case r.State != spawn.TurnDone:
		fmt.Fprintf(stderr, "%s: %s\n", resultName(r), stateText(r))
	}
	fmt.Fprintln(stdout, r.Text)
	return stateExit(r)
}
