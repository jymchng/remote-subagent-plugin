package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/mcp"
)

// cmdMCP is `rsap mcp`, which the plugin starts with every Claude Code session (PRD-28).
func cmdMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	all := len(args) == 1 && args[0] == "--all"
	if len(args) != 0 && !all {
		fmt.Fprintln(stderr, "usage: rsap mcp [--all]")
		return ExitUsage
	}
	if v := strings.ToLower(os.Getenv("RSAP_MCP")); v == "0" || v == "false" || setting("mcp.enabled") == "false" {
		fmt.Fprintln(stderr, "rsap mcp: turned off (mcp.enabled)")
		return ExitGeneric
	}
	cwd, _ := os.Getwd()
	s := mcp.Server{Version: strings.TrimPrefix(versionString(), "v"), All: all, Tools: mcp.Tools(mcp.Env{Ask: askDaemon, Caller: callerSession, Cwd: cwd, All: all})}
	if err := s.Serve(context.Background(), stdin, stdout); err != nil {
		fmt.Fprintln(stderr, "rsap mcp:", err)
		return ExitGeneric
	}
	return ExitOK
}

func askDaemon(ctx context.Context, req map[string]any, out any, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- adminRPCTimeout(req, out, timeout) }()
	select {
	case err := <-done:
		if err != nil && !running() {
			return mcp.ErrDown
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// shellCaller is the session in whose shell this command runs, "" for a person's.
func shellCaller() string {
	return cmp.Or(os.Getenv(agent.CallerEnv), os.Getenv("CLAUDE_CODE_SESSION_ID"))
}

// callerSession is the session whose Claude Code started this process: named in the environment, or found by the
// process ID in Claude's own record of its sessions, which follows the session through /clear and resume.
func callerSession() string {
	if k := os.Getenv("RSAP_AGENT_KEY"); k != "" { // RSAP started this server for a session of another agent
		return "key:" + k
	}
	home, _ := claudeHomeDir()
	b, err := os.ReadFile(filepath.Join(home, "sessions", strconv.Itoa(os.Getppid())+".json"))
	var f struct {
		SessionID string `json:"sessionId"`
	}
	if err == nil && json.Unmarshal(b, &f) == nil && f.SessionID != "" {
		return f.SessionID
	}
	return os.Getenv("CLAUDE_CODE_SESSION_ID")
}
