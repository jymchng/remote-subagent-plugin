package hook

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/obs"
)

// Admin-socket framing for the command-hook fallback. One request, one reply, each a single
// JSON line:
//
//	{"op":"hook","event":"sessionstart","payload":<the Claude Code payload>}
//	{"output":"<hook JSON, or empty to proceed>","error":"<text, optional>"}
//
// The daemon wires its admin socket to ServeAdminConn (or calls Dispatch directly).

// Dialer opens a connection to the daemon's admin socket.
type Dialer interface {
	Dial(ctx context.Context) (net.Conn, error)
}

// DialerFunc adapts a function to Dialer.
type DialerFunc func(ctx context.Context) (net.Conn, error)

func (f DialerFunc) Dial(ctx context.Context) (net.Conn, error) { return f(ctx) }

// UnixDialer dials a unix socket path.
func UnixDialer(path string) Dialer {
	return DialerFunc(func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	})
}

type adminReq struct {
	Op      string          `json:"op"`
	Event   string          `json:"event"`
	Payload json.RawMessage `json:"payload"`
	// AgentSock is SSH_AUTH_SOCK of the calling session: a daemon run as a service has none (PRD-35 P35-R13).
	AgentSock  string `json:"agent_sock,omitempty"`
	SpawnDepth string `json:"spawn_depth,omitempty"` // RSAP_SPAWN_DEPTH of the calling session (PRD-29)
}

type adminResp struct {
	Output string `json:"output"`
	Error  string `json:"error,omitempty"`
}

// SpawnDepthEnv is set in every session RSAP starts, to the levels it may start itself.
const SpawnDepthEnv = "RSAP_SPAWN_DEPTH"

// Dispatch runs one hook event for the admin socket. event is "sessionstart" or
// "pretooluse" (case-insensitive). It returns the hook JSON, or "" to let Claude proceed.
func (h *Handler) Dispatch(ctx context.Context, event string, raw []byte) (string, error) {
	p, err := DecodePayload(raw)
	if err != nil {
		return "", fmt.Errorf("hook: bad payload: %w", err)
	}
	p.SpawnDepth = callerEnv(ctx).SpawnDepth
	switch strings.ToLower(event) {
	case "sessionstart":
		t0 := time.Now()
		out := h.SessionStart(p)
		obs.HookSeconds.Since(t0)
		dec := decContext
		if out == "" {
			dec = decPass
		}
		obs.HookRequests.With("sessionstart", dec).Inc()
		return out, nil
	case "pretooluse":
		return h.PreToolUse(ctx, p), nil
	}
	return "", fmt.Errorf("hook: unknown event %q", event)
}

type callerEnvKey struct{}

func withCallerEnv(ctx context.Context, r adminReq) context.Context {
	return context.WithValue(ctx, callerEnvKey{}, r)
}

func callerEnv(ctx context.Context) adminReq { r, _ := ctx.Value(callerEnvKey{}).(adminReq); return r }
func agentSock(ctx context.Context) string   { return callerEnv(ctx).AgentSock }

// ServeAdminConn serves one request on conn and closes it.
func (h *Handler) ServeAdminConn(ctx context.Context, conn net.Conn) error {
	defer conn.Close()
	line, err := bufio.NewReaderSize(io.LimitReader(conn, maxBody+4096), 64<<10).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return err
	}
	var req adminReq
	resp := adminResp{}
	if err := json.Unmarshal(line, &req); err != nil || req.Op != "hook" {
		resp.Error = "bad request"
	} else if out, err := h.Dispatch(withCallerEnv(ctx, req), req.Event, req.Payload); err != nil {
		resp.Error = err.Error()
	} else {
		resp.Output = out
	}
	b, _ := json.Marshal(resp)
	_, err = conn.Write(append(b, '\n'))
	return err
}

// DialTimeout bounds the connection attempt in HookCommand. A daemon that is up accepts at
// once; waiting longer would only slow Claude Code down.
const DialTimeout = 2 * time.Second

// HookCommand is `rsap hook <event>`: Claude Code runs it as a command hook, so the payload
// is on stdin and the answer goes to stdout. It forwards the payload to the daemon over the
// admin socket and prints the daemon's answer.
//
// SessionStart must use this path: Claude Code ignores http hooks for that event. PreToolUse
// can use it as the fallback when http hooks are unsupported.
//
// If the daemon is not running, HookCommand prints nothing and returns nil, so Claude Code
// proceeds. For SessionStart that means no RSAP context. For PreToolUse on one of our
// subagent types it means the call fails with "Agent type 'LocalClaudeSession' not found",
// because only this hook makes the type callable (PRD-14 P14-R5); the fix is `rsap up`.
// Other subagent types still run as ordinary local subagents.
func HookCommand(event string, stdin io.Reader, stdout io.Writer, admin Dialer) error {
	raw, err := io.ReadAll(io.LimitReader(stdin, maxBody))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return errors.New("hook: empty payload on stdin")
	}
	if !json.Valid(raw) {
		return errors.New("hook: payload on stdin is not JSON")
	}
	ev := strings.ToLower(event)
	if ev != "sessionstart" && ev != "pretooluse" {
		return fmt.Errorf("hook: unknown event %q (want sessionstart or pretooluse)", event)
	}
	if admin == nil {
		return nil
	}
	dctx, cancel := context.WithTimeout(context.Background(), DialTimeout)
	conn, err := admin.Dial(dctx)
	cancel()
	if err != nil {
		return nil // daemon down: print nothing, Claude proceeds
	}
	defer conn.Close()
	b, _ := json.Marshal(adminReq{Op: "hook", Event: ev, Payload: json.RawMessage(raw), AgentSock: os.Getenv("SSH_AUTH_SOCK"), SpawnDepth: os.Getenv(SpawnDepthEnv)})
	wait := 30 * time.Second
	if ev == "pretooluse" {
		wait = DefaultHookTimeout + 30*time.Second
	}
	_ = conn.SetDeadline(time.Now().Add(wait))
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return nil
	}
	line, err := bufio.NewReaderSize(conn, 64<<10).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return nil // daemon went away mid-call: treat as down
	}
	var resp adminResp
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	if resp.Output != "" {
		_, err = io.WriteString(stdout, resp.Output+"\n")
	}
	return err
}
