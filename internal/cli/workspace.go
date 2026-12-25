package cli

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"github.com/jymchng/remote-subagent-plugin/internal/workspace"
)

// fetch, cp and move (PRD-25), peek (PRD-27).

// ask sends one request and reports what became of it: ExitOK when r holds an answer.
func ask(cmd string, req map[string]any, r any, timeout time.Duration, stderr io.Writer) int {
	if err := adminRPCTimeout(req, r, timeout); err != nil {
		if !running() {
			return notRunning(cmd, stderr)
		}
		fmt.Fprintf(stderr, "rsap %s: %v\n", cmd, err)
		return ExitTimeout
	}
	return ExitOK
}

func cmdPeek(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("peek", stderr)
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(stderr, "usage: rsap peek <addr> [--json]")
		return ExitUsage
	}
	var r daemon.PeekReply
	if x := ask("peek", map[string]any{"op": "peek", "to": pos[0]}, &r, 7*time.Minute, stderr); x != ExitOK {
		return x
	}
	switch {
	case r.Code != "":
		return opFail("peek", *asJSON, stdout, stderr, r, r.OpError)
	case *asJSON:
		printJSON(stdout, r)
	default:
		fmt.Fprint(stdout, daemon.PeekText(r))
	}
	return ExitOK
}

const transferTimeout = 45 * time.Minute

func cmdFetch(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("fetch", stderr)
	into := fs.String("into", ".", "the Git repository to fetch into")
	branch := fs.String("branch", "", "name of the branch (default rsap/<alias>)")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(stderr, "usage: rsap fetch <addr> [--into REPO] [--branch NAME] [--json]")
		return ExitUsage
	}
	dir, err := filepath.Abs(*into)
	if err != nil {
		fmt.Fprintln(stderr, "rsap fetch:", err)
		return ExitGeneric
	}
	var r daemon.FetchReply
	if x := ask("fetch", map[string]any{"op": "fetch", "to": pos[0], "repo": dir, "branch": *branch}, &r, transferTimeout, stderr); x != ExitOK {
		return x
	}
	switch {
	case r.Code != "":
		return opFail("fetch", *asJSON, stdout, stderr, r, r.OpError)
	case *asJSON:
		printJSON(stdout, r)
	default:
		fmt.Fprint(stdout, daemon.FetchText(r))
	}
	return ExitOK
}

// sessionPath splits "<addr>:<path>". An address may hold colons only at its start (uds:) and in the
// name of a socket (alias:builder.sock).
var sessionPath = lazyre.New(`^((?:uds:)?(?:[^:]*/alias:)?[^:]+):(.*)$`)

func splitSide(s string) (addr, path string, remote bool) {
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, ".") {
		return "", s, false
	}
	if m := sessionPath.FindStringSubmatch(s); m != nil {
		return m[1], m[2], true
	}
	return "", s, false
}

func cmdCopy(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("cp", stderr)
	pos, err := parseInterspersed(fs, args)
	usage := func() int {
		fmt.Fprintln(stderr, "usage: rsap cp <addr>:<path> <local path> [--json]\n       rsap cp <local path> <addr>:<path> [--json]   (write ./NAME for a local name with a colon)")
		return ExitUsage
	}
	if err != nil || len(pos) != 2 {
		return usage()
	}
	from, src, down := splitSide(pos[0])
	to, dst, up := splitSide(pos[1])
	if down == up {
		return usage()
	}
	addr, remote, local := from, src, dst
	if up {
		addr, remote, local = to, dst, src
	}
	abs, err := filepath.Abs(local)
	if err != nil || local == "" {
		return usage()
	}
	if strings.HasSuffix(local, "/") && abs != "/" {
		abs += "/"
	}
	var r daemon.CopyReply
	if x := ask("cp", map[string]any{"op": "cp", "to": addr, "path": remote, "local": abs, "upload": up}, &r, transferTimeout, stderr); x != ExitOK {
		return x
	}
	switch {
	case r.Code != "":
		return opFail("cp", *asJSON, stdout, stderr, r, r.OpError)
	case *asJSON:
		printJSON(stdout, r)
	default:
		fmt.Fprintf(stdout, "%d file(s), %s sent, to %s\n", r.Files, workspace.Size(r.Bytes), r.To)
		if len(r.Excluded) > 0 {
			fmt.Fprintf(stderr, "left out because of workspace.exclude: %s\n", strings.Join(r.Excluded, ", "))
		}
		if len(r.Skipped) > 0 {
			fmt.Fprintf(stderr, "skipped (links that lead outside, special files): %s\n", strings.Join(r.Skipped, ", "))
		}
	}
	return ExitOK
}

func cmdMove(args []string, stdout, stderr io.Writer) int {
	fs, asJSON := newFlags("move", stderr)
	cwd := fs.String("cwd", "", "send no files: continue in this directory, which exists on the new machine")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 2 {
		fmt.Fprintln(stderr, "usage: rsap move <addr> <machine>|auto [--cwd DIR] [--json]")
		return ExitUsage
	}
	var r daemon.MoveReply
	if x := ask("move", map[string]any{"op": "move", "to": pos[0], "machine": pos[1], "cwd": *cwd}, &r, transferTimeout, stderr); x != ExitOK {
		return x
	}
	switch {
	case r.Code != "":
		return opFail("move", *asJSON, stdout, stderr, r, r.OpError)
	case *asJSON:
		printJSON(stdout, r)
	default:
		fmt.Fprintln(stdout, daemon.MoveText(r))
	}
	return ExitOK
}
