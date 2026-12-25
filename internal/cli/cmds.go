package cli

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// ExitAuth is "permission or auth" (P16-R5): also used when rsap refuses an action.
const ExitAuth = 7

// parseInterspersed parses flags that may come before or after positional arguments, so
// `rsap stop a --yes` and `rsap stop --yes a` both work. A literal "--" ends flag parsing.
func parseInterspersed(fs *flag.FlagSet, args []string) (pos []string, err error) {
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" { // fs.Parse already consumed one "--" when it came first
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// exitForCode maps a stable error code to an exit code (P16-R5).
func exitForCode(code string) int {
	switch code {
	case "bad_alias", "bad_machine", "bad_request", "bad_flag_value", "unknown_machine", "model_rejected", "agent_unknown":
		return ExitUsage
	case "spawn_timeout", "resume_failed":
		return ExitTimeout
	case "not_found", "unknown_session":
		return ExitNotFound
	case "not_trusted", "fan_out_limit", "depth_exceeded", "tree_budget", "foreground_session", "not_stoppable", "forbidden_role", "bad_path":
		return ExitAuth
	}
	return ExitGeneric
}

func printJSON(w io.Writer, v any) {
	b, _ := json.Marshal(v)
	fmt.Fprintln(w, string(b))
}

func orPending(s string) string {
	if s == "" {
		return "pending (not yet visible in the transcript)"
	}
	return s
}

// cmdSpawn is `rsap spawn local ...` (PRD-16 P16-R1, PRD-12).
func cmdSpawn(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, `usage: rsap spawn local [--name ALIAS] [--model M] [--mode MODE] [--agent TYPE] [--cwd DIR] [--wait SECONDS] [--json] "<prompt>"`)
		return ExitUsage
	}
	kind, args := args[0], args[1:]
	switch kind {
	case "local":
	case "remote":
		return cmdSpawnRemote(args, stdin, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "rsap spawn: unknown kind %q (want local or remote)\n", kind)
		return ExitUsage
	}
	fs := flag.NewFlagSet("spawn local", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", "", "alias for the session (default <machine>-local-<4hex>)")
	model := fs.String("model", "", "model, saved with the session")
	mode := fs.String("mode", "", "permission mode (default auto; for another agent than Claude Code, the one in its settings)")
	agent := fs.String("agent", "", "agent type, saved with the session")
	with := fs.String("with", "", "the coding agent: claude (default), codex, fdx, onlybash or opencode")
	cwd := fs.String("cwd", "", "working directory (default the daemon's work dir)")
	wait := fs.Float64("wait", 20, "seconds to wait for the first reply; 0 returns at once")
	allow := fs.Int("allow-spawn", 0, "let the session start sessions itself, this many levels deep")
	notify := fs.String("notify", "", "when a session runs this command: message it at the end of the first turn (auto), of every turn, or off")
	worktree := fs.String("worktree", "", "make a Git worktree and branch for the session from this branch or commit")
	repo := fs.String("repo", "", "give the session a copy of this Git repository of yours, uncommitted changes included")
	untracked := fs.Bool("repo-untracked", false, "with --repo: send untracked files too")
	machine := fs.String("machine", "", "not allowed for local sessions")
	policy, fan := policyFlags(fs), fanFlags(fs)
	asJSON := fs.Bool("json", false, "machine-readable output")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return ExitUsage
	}
	fail := func(code, msg string, exit int) int {
		if *asJSON {
			printJSON(stdout, daemon.SpawnReply{Code: code, Error: msg})
		} else {
			fmt.Fprintf(stderr, "rsap spawn: [%s] %s\n", code, msg)
		}
		return exit
	}
	if *machine != "" {
		return fail("bad_machine", fmt.Sprintf("a Local session always runs on this machine (%s); --machine is only for Remote sessions (D16)", MachineName()), ExitUsage)
	}
	prompt, err := promptText(pos, stdin)
	if err != nil || strings.TrimSpace(prompt) == "" {
		fmt.Fprintln(stderr, `usage: rsap spawn local [flags] "<prompt>"`)
		return ExitUsage
	}
	if a := entity.StripLabel(*name); a != "" {
		if err := entity.ValidAlias(a); err != nil {
			return fail("bad_alias", fmt.Sprintf("%q cannot be an alias: use 1-32 lowercase letters, digits, '-' or '_', starting with a letter or digit, and not rsap or all", *name), ExitUsage)
		}
	}
	if *wait < 0 {
		return fail("bad_request", "--wait must be 0 or more", ExitUsage)
	}
	if *worktree != "" && *cwd == "" {
		*cwd, _ = os.Getwd()
	}
	if *repo != "" {
		*repo, _ = filepath.Abs(*repo)
	}
	req := map[string]any{
		"repo": *repo, "repo_untracked": *untracked,
		"op": "spawn", "prompt": prompt, "alias": *name, "model": *model,
		"mode": *mode, "agent": *agent, "with": *with, "cwd": *cwd, "wait": *wait,
		"allow_spawn": *allow, "notify": *notify, "worktree": *worktree, "caller_session": shellCaller(),
	}
	policy(req)
	patience, err := fan(req, time.Duration(*wait*float64(time.Second))+120*time.Second)
	if err != nil {
		return fail("bad_request", err.Error(), ExitUsage)
	}
	var r daemon.SpawnReply
	if err := adminRPCTimeout(req, &r, patience); err != nil {
		if !running() {
			msg := "daemon not running (start it with `rsap up`)"
			if *asJSON {
				printJSON(stdout, daemon.SpawnReply{Code: "daemon_down", Error: msg})
			} else {
				fmt.Fprintln(stderr, "rsap spawn:", msg)
			}
			return ExitNotRunning
		}
		return fail("spawn_timeout", "no reply from the daemon: "+err.Error(), ExitTimeout)
	}
	if len(r.Sessions) > 0 {
		return printFan(r, *asJSON, stdout, stderr)
	}
	if !r.OK {
		return fail(r.Code, r.Error, exitForCode(r.Code))
	}
	if *asJSON {
		printJSON(stdout, r)
		return ExitOK
	}
	fmt.Fprintf(stdout, "spawned [%s] %s\n", r.Label, r.Alias)
	fmt.Fprintf(stdout, "  id:      %s\n", r.ID)
	fmt.Fprintf(stdout, "  label:   %s\n", r.Label)
	if own := "the one in its settings"; r.With != "" {
		fmt.Fprintf(stdout, "  with:    %s\n  mode:    %s\n  model:   %s\n", r.With, cmp.Or(r.Mode, own), cmp.Or(r.Model, own))
	} else {
		fmt.Fprintf(stdout, "  mode:    %s\n  model:   %s\n  agent:   %s\n", r.Mode, orPending(r.Model), orPending(r.Agent))
	}
	fmt.Fprintf(stdout, "  address: %s\n", r.Address)
	fmt.Fprintf(stdout, "  also:    %s\n", r.AliasAddress)
	if r.Group != "" {
		fmt.Fprintf(stdout, "  group:   %s\n", r.GroupAddress)
	}
	if r.Branch != "" {
		fmt.Fprintf(stdout, "  branch:  %s\n  cwd:     %s\n", r.Branch, r.Cwd)
	}
	if r.Note != "" {
		fmt.Fprintf(stdout, "  note:    %s\n", r.Note)
	}
	switch {
	case r.FirstReply != "":
		fmt.Fprintf(stdout, "first reply:\n%s\n", r.FirstReply)
	case *wait > 0:
		fmt.Fprintf(stdout, "no reply within %gs; it keeps working. Wait for its answer with: rsap wait %s\n", *wait, r.Alias)
	}
	return ExitOK
}

// isTerminal reports whether r is an interactive terminal. A variable so tests can fake it.
var isTerminal = func(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	// /dev/null is a character device too, and is what a script's missing stdin becomes.
	if null, err := os.Stat(os.DevNull); err == nil && os.SameFile(st, null) {
		return false
	}
	return true
}

// cmdStop is `rsap stop <addr> [--yes]` (PRD-16 P16-R1, R10, PRD-11 P11-R8).
// stopTree is `rsap stop --tree` (P29-R5) and `rsap stop @group:<name>` (P30-R5).
func stopTree(addr string, yes, asJSON bool, stdin io.Reader, stdout, stderr io.Writer) int {
	op := func(dry bool) (r daemon.StopReply, code int) {
		if err := adminRPCTimeout(map[string]any{"op": "stop", "to": addr, "tree": !daemon.IsGroup(addr), "dry_run": dry}, &r, 5*time.Minute); err != nil {
			if !running() {
				return r, notRunning("stop", stderr)
			}
			fmt.Fprintln(stderr, "rsap stop:", err)
			return r, ExitGeneric
		}
		if r.Code != "" {
			if !asJSON {
				for _, s := range r.Tree {
					if s.Error != "" {
						fmt.Fprintf(stderr, "  %s (%s): [%s] %s\n", s.ID, s.Alias, s.Code, s.Error)
					}
				}
			}
			return r, opFail("stop", asJSON, stdout, stderr, r, daemon.OpError{Code: r.Code, Error: r.Error})
		}
		return r, ExitOK
	}
	r, code := op(true)
	if code != ExitOK {
		return code
	}
	if len(r.Tree) > 0 {
		var names []string
		for _, s := range r.Tree {
			names = append(names, s.ID+" ("+s.Alias+")")
		}
		what := fmt.Sprintf("stopping %d session(s): %s", len(names), strings.Join(names, ", "))
		cmd := "stop --tree"
		if r.Group != "" {
			cmd = "stop"
		}
		if code := confirm(yes, stdin, stderr, cmd, what, "Stop "+strings.Join(names, ", ")+"?"); code != ExitOK {
			return code
		}
		if r, code = op(false); code != ExitOK {
			return code
		}
	}
	if asJSON {
		printJSON(stdout, r)
		return ExitOK
	}
	for _, s := range r.Tree {
		fmt.Fprintf(stdout, "stopped %s (%s)\n", s.ID, s.Alias)
	}
	if len(r.Tree) == 0 {
		if r.Group != "" {
			fmt.Fprintf(stdout, "nothing runs in the group %s\n", r.Group)
		} else {
			fmt.Fprintf(stdout, "nothing runs in the tree of %s\n", r.ID)
		}
	}
	return ExitOK
}

func cmdStop(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	fs.SetOutput(stderr)
	yes := fs.Bool("yes", false, "do not ask for confirmation")
	fs.BoolVar(yes, "y", false, "same as --yes")
	asJSON := fs.Bool("json", false, "machine-readable output")
	tree := fs.Bool("tree", false, "also stop every session below it")
	keep := fs.Bool("keep-workdir", false, "never let `rsap gc` or session.gc_after delete its work dir")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return ExitUsage
	}
	if len(pos) != 1 || *keep && *tree || daemon.IsGroup(pos[0]) && (*keep || *tree) {
		fmt.Fprintln(stderr, "usage: rsap stop [--tree | --keep-workdir] <addr> | @group:<name> [--yes] [--json]")
		return ExitUsage
	}
	addr := pos[0]
	if *tree || daemon.IsGroup(addr) {
		return stopTree(addr, *yes, *asJSON, stdin, stdout, stderr)
	}
	report := func(r daemon.StopReply, exit int) int {
		if *asJSON {
			printJSON(stdout, r)
		} else if r.Error != "" {
			fmt.Fprintf(stderr, "rsap stop: [%s] %s\n", r.Code, r.Error)
		}
		return exit
	}
	// First a dry run: resolve and apply the refusals, so a missing session exits 6 and a
	// foreground session is refused before anyone is asked anything.
	var r daemon.StopReply
	if err := adminRPC(map[string]any{"op": "stop", "to": addr, "dry_run": true}, &r); err != nil {
		fmt.Fprintln(stderr, "rsap stop: daemon not running (start it with `rsap up`)")
		return ExitNotRunning
	}
	if r.Code != "" {
		return report(r, exitForCode(r.Code))
	}
	if r.Result == "already_stopped" && *keep {
		if err := adminRPCTimeout(map[string]any{"op": "stop", "to": addr, "keep": true}, &r, 60*time.Second); err != nil {
			return notRunning("stop", stderr)
		}
		if r.Code != "" {
			return report(r, exitForCode(r.Code))
		}
	}
	if r.Result == "already_stopped" {
		if !*asJSON {
			fmt.Fprintf(stdout, "%s (%s) is already stopped\n", r.ID, r.Alias)
		}
		return report(r, ExitOK)
	}
	if !*yes {
		if !isTerminal(stdin) {
			r.Code, r.Error = "confirmation_required", fmt.Sprintf("stopping %s needs confirmation: run it on a terminal or pass --yes (P16-R10)", r.ID)
			return report(r, ExitAuth)
		}
		fmt.Fprintf(stderr, "Stop %s (%s)? The session can be resumed by sending it a message. [y/N] ", r.ID, r.Alias)
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			fmt.Fprintln(stderr, "not stopped")
			return ExitGeneric
		}
	}
	var s daemon.StopReply
	if err := adminRPCTimeout(map[string]any{"op": "stop", "to": addr, "keep": *keep}, &s, 60*time.Second); err != nil {
		if !running() {
			fmt.Fprintln(stderr, "rsap stop: daemon not running (start it with `rsap up`)")
			return ExitNotRunning
		}
		var ne interface{ Timeout() bool }
		if errors.As(err, &ne) && ne.Timeout() {
			fmt.Fprintln(stderr, "rsap stop: timed out waiting for the session to exit")
			return ExitTimeout
		}
		fmt.Fprintln(stderr, "rsap stop:", err)
		return ExitGeneric
	}
	if s.Code != "" {
		return report(s, exitForCode(s.Code))
	}
	if !*asJSON {
		fmt.Fprintf(stdout, "stopped %s (%s)\n", s.ID, s.Alias)
		return ExitOK
	}
	return report(s, ExitOK)
}
