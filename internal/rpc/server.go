// Package rpc carries RemoteClaudeSession's spawn, stop and inventory calls (PRD-13).
//
// The server side runs on the machine that hosts the session and drives the spawner; the
// client side runs on the caller's machine over an injected transport function, so this
// package does not depend on the link. Placement (which machine) is a pure function, Place.
//
// Security decisions, deliberately conservative because every request comes from another
// machine:
//
//   - The server never creates a directory because a remote caller named it. A caller-supplied
//     Cwd must be an absolute, clean path that already exists as a directory here. Only the
//     default <WorkRoot>/<alias> is created, and its name is a validated alias, so it cannot
//     escape WorkRoot.
//   - The server marks only its own default work dir as trusted, never a directory the caller
//     named. A session started in a caller-named, untrusted directory fails with not_trusted.
//   - Stop only ever touches background sessions this machine owns; foreground sessions are
//     never stopped by a remote request.
package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// Limits.
const (
	// MaxPrompt is the longest prompt accepted. The spawner passes the prompt as ONE argv
	// element, and Linux caps a single argument at MAX_ARG_STRLEN (32 pages = 131,072 bytes
	// with 4 KiB pages), so anything longer fails in exec. Staying 4 KiB under it leaves room
	// for the "--" the spawner may prefix. A longer task has to be written to a file the session
	// can read; refusing here gives the caller a clear error, not an opaque exec failure.
	MaxPrompt = 124 << 10         // bytes
	MaxWait   = 120 * time.Second // cap on WaitMS
	// MaxResultWait is how long one result request is held. The caller asks again.
	MaxResultWait = 15 * time.Second
	// maxHeldResults leaves most of the link's RPC handlers to spawns and stops.
	maxHeldResults = 24
)

// Error codes beyond the spawn package's.
const (
	CodeBadRequest    = "bad_request"
	CodeForbiddenRole = "forbidden_role"
	CodeUnknownSess   = "unknown_session"
	CodeInternal      = "internal"
)

// CodedError is what the server's handlers return. ErrorCode is the stable code the link puts
// into a KindError frame.
type CodedError struct {
	Code string
	Msg  string
	Err  error
}

func (e *CodedError) Error() string {
	if e.Msg == "" {
		return e.Code
	}
	return e.Code + ": " + e.Msg
}
func (e *CodedError) ErrorCode() string { return e.Code }
func (e *CodedError) Unwrap() error     { return e.Err }

func bad(format string, a ...any) error {
	return &CodedError{Code: CodeBadRequest, Msg: fmt.Sprintf(format, a...)}
}

// ServerConfig configures a Server.
type ServerConfig struct {
	Machine   string // this machine's name
	Spawner   *spawn.Spawner
	Registry  *registry.Registry
	Inventory func() (line string, json []byte)
	// WorkRoot holds the default working directory of every spawned session, <WorkRoot>/<alias>.
	// Default: $RSAP_HOME/work, or ~/.rsap/work.
	WorkRoot string
	// Trust makes a directory trusted for claude (REQUIREMENTS #14). nil = no-op.
	Trust func(dir string) error
	// Made is told of a default work dir that was just created, which rsap gc may delete again. nil = no-op.
	Made func(dir string)
	// Tracer records spawn_start and spawn_done for spawns served here (PRD-18). nil = none.
	Tracer *obs.Tracer
	// Admit places a session in its caller's spawn tree or refuses it (PRD-29). done must be called when the spawn is
	// over. nil = every session is a plain one.
	Admit func(ctx context.Context, req meshproto.SpawnRequest) (t entity.Tree, done func(started bool), err error)
	// Watch arranges for req.Parent to hear when the new session is done (PRD-24) and reports whether it will. replied:
	// the answer to this spawn carries the first reply already. nil = never.
	Watch func(id entity.ID, req meshproto.SpawnRequest, replied bool) bool
	// Workspace serves KindWorkspace: files, moves (PRD-25). nil = not served.
	Workspace func(ctx context.Context, body []byte) ([]byte, error)
}

// Server handles the RPC kinds on the machine that hosts the sessions.
type Server struct {
	cfg  ServerConfig
	held atomic.Int32 // result requests that wait
}

// NewServer builds a Server. It performs no I/O.
func NewServer(cfg ServerConfig) *Server {
	if cfg.WorkRoot == "" {
		home := os.Getenv("RSAP_HOME")
		if home == "" {
			if u, err := os.UserHomeDir(); err == nil {
				home = filepath.Join(u, ".rsap")
			}
		}
		cfg.WorkRoot = filepath.Join(home, "work")
	}
	return &Server{cfg: cfg}
}

// HandleSpawn starts a [REMOTE] background session. body is a JSON meshproto.SpawnRequest; the
// reply is a JSON meshproto.SpawnResponse.
func (s *Server) HandleSpawn(ctx context.Context, body []byte) (out []byte, err error) {
	done := obs.SpawnStarted(string(entity.LabelRemote)) // PRD-18: counted on the machine that runs it
	var w spawnWire
	_ = json.Unmarshal(body, &w)
	trace := w.Trace
	if trace == "" {
		trace = obs.NewTraceID()
	}
	s.cfg.Tracer.Emit(obs.Event{Name: obs.SpanSpawnStart, TraceID: trace, Peer: w.Caller, Bytes: len(w.Prompt)})
	defer func() {
		code := errCode(err)
		done(code)
		ev := obs.Event{Name: obs.SpanSpawnDone, TraceID: trace, Peer: w.Caller, Result: code}
		if code == "" {
			ev.Result = "ok"
			var r meshproto.SpawnResponse
			if json.Unmarshal(out, &r) == nil {
				ev.Entity = string(r.Entity.ID)
			}
		}
		s.cfg.Tracer.Emit(ev)
	}()
	return s.handleSpawn(ctx, body)
}

// errCode is the stable code of err for a metric label; "" for nil.
func errCode(err error) string {
	if err == nil {
		return ""
	}
	var ce interface{ ErrorCode() string }
	if errors.As(err, &ce) && ce.ErrorCode() != "" {
		return ce.ErrorCode()
	}
	return CodeInternal
}

func (s *Server) handleSpawn(ctx context.Context, body []byte) ([]byte, error) {
	var req meshproto.SpawnRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, bad("malformed spawn request: %v", err)
	}
	alias := entity.StripLabel(req.Alias)
	if err := entity.ValidAlias(alias); err != nil {
		return nil, bad("%v", err)
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, bad("empty prompt")
	}
	if len(req.Prompt) > MaxPrompt {
		return nil, bad("prompt is %d bytes, over the %d byte limit", len(req.Prompt), MaxPrompt)
	}
	if req.WaitMS < 0 {
		return nil, bad("negative wait_ms")
	}
	wait := time.Duration(req.WaitMS) * time.Millisecond
	if wait > MaxWait {
		wait = MaxWait
	}

	if req.Worktree != "" && req.Cwd == "" {
		return nil, bad("--worktree needs --cwd: the absolute path of a Git repository on %s", s.cfg.Machine)
	}
	cwd, err := s.workDir(alias, req.Cwd)
	if err != nil {
		return nil, err
	}

	var tree entity.Tree
	if s.cfg.Admit != nil {
		t, done, err := s.cfg.Admit(ctx, req)
		if err != nil {
			return nil, err
		}
		tree = t
		defer func() { done(false) }()
	}
	var policy entity.Policy
	if req.Policy != nil {
		policy = *req.Policy
	}
	res, err := s.cfg.Spawner.Spawn(ctx, spawn.Request{
		Policy: policy, OwnDir: req.Cwd == "",
		Label: entity.LabelRemote, Alias: alias, Prompt: req.Prompt, Model: req.Model,
		Mode: req.Mode, Agent: req.Agent, Cwd: cwd, Parent: req.Parent, Wait: wait, Tree: tree, Worktree: req.Worktree, With: req.With,
	})
	if err != nil {
		return nil, fromSpawn(err)
	}
	e, ok := s.cfg.Registry.Get(res.ID)
	if !ok {
		return nil, &CodedError{Code: CodeInternal, Msg: fmt.Sprintf("session %s started but is not registered", res.ID)}
	}
	tell := s.cfg.Watch != nil && s.cfg.Watch(res.ID, req, res.FirstReply != "")
	out, err := json.Marshal(meshproto.SpawnResponse{
		Entity: *e, Model: res.Model, Agent: res.Agent, Mode: res.Mode, Verified: res.Verified,
		FirstReply: res.FirstReply, ReplyError: res.ReplyError, Branch: res.Branch, WillTell: tell,
	})
	if err != nil {
		return nil, &CodedError{Code: CodeInternal, Msg: err.Error()}
	}
	return out, nil
}

// workDir resolves the session's working directory.
func (s *Server) workDir(alias, asked string) (string, error) {
	if asked != "" {
		if !filepath.IsAbs(asked) {
			return "", bad("cwd %q must be absolute: this machine only accepts an absolute directory that already exists", asked)
		}
		for _, part := range strings.Split(filepath.ToSlash(asked), "/") {
			if part == ".." {
				return "", bad("cwd %q contains \"..\"", asked)
			}
		}
		clean := filepath.Clean(asked)
		fi, err := os.Stat(clean)
		if err != nil || !fi.IsDir() {
			return "", bad("cwd %q does not exist as a directory on this machine: a remote caller cannot make this machine create paths", asked)
		}
		return clean, nil
	}
	dir := filepath.Join(s.cfg.WorkRoot, alias)
	_, had := os.Lstat(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", &CodedError{Code: CodeInternal, Msg: fmt.Sprintf("creating work dir: %v", err), Err: err}
	}
	if os.IsNotExist(had) && s.cfg.Made != nil {
		s.cfg.Made(dir)
	}
	if s.cfg.Trust != nil {
		if err := s.cfg.Trust(dir); err != nil {
			return "", &CodedError{Code: string(spawn.CodeNotTrusted), Msg: fmt.Sprintf("trusting %s: %v", dir, err), Err: err}
		}
	}
	return dir, nil
}

// HandleStop stops a background session this machine owns.
func (s *Server) HandleStop(ctx context.Context, body []byte) ([]byte, error) {
	var req meshproto.StopRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, bad("malformed stop request: %v", err)
	}
	if req.ID == "" {
		return nil, bad("missing id")
	}
	e, ok := s.cfg.Registry.Get(req.ID)
	if !ok {
		return nil, &CodedError{Code: CodeUnknownSess, Msg: fmt.Sprintf("no session %s", req.ID)}
	}
	if e.Machine != s.cfg.Machine {
		return nil, &CodedError{Code: CodeForbiddenRole, Msg: fmt.Sprintf("session %s is not owned by %s", req.ID, s.cfg.Machine)}
	}
	if e.Role != entity.RoleBG {
		return nil, &CodedError{Code: CodeForbiddenRole, Msg: fmt.Sprintf("session %s has role %q: only background sessions can be stopped remotely", req.ID, e.Role)}
	}
	if err := s.cfg.Spawner.Stop(ctx, req.ID); err != nil {
		return nil, fromSpawn(err)
	}
	out, _ := json.Marshal(meshproto.StopResponse{})
	return out, nil
}

// HandleResult reports a turn of a background session this machine owns, waiting for it when asked to. What is said in
// a foreground session is its user's.
func (s *Server) HandleResult(ctx context.Context, body []byte) ([]byte, error) {
	var req meshproto.ResultRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, bad("malformed result request: %v", err)
	}
	if req.ID == "" {
		return nil, bad("missing id")
	}
	e, ok := s.cfg.Registry.Get(req.ID)
	if !ok {
		return nil, &CodedError{Code: CodeUnknownSess, Msg: fmt.Sprintf("no session %s", req.ID)}
	}
	if e.Machine != s.cfg.Machine || e.Role != entity.RoleBG {
		return nil, &CodedError{Code: CodeForbiddenRole, Msg: fmt.Sprintf("%s is not a background session of %s", req.ID, s.cfg.Machine)}
	}
	wait := min(time.Duration(req.WaitMS)*time.Millisecond, MaxResultWait)
	if wait > 0 {
		if s.held.Add(1) > maxHeldResults {
			wait = 0
		}
		defer s.held.Add(-1)
	}
	r, err := s.cfg.Spawner.Result(ctx, req.ID, req.Turn, req.After, wait)
	if err != nil {
		return nil, fromSpawn(err)
	}
	out, err := json.Marshal(r)
	if err != nil {
		return nil, &CodedError{Code: CodeInternal, Msg: err.Error()}
	}
	return out, nil
}

// HandleWorkspace carries files for sessions, and sessions themselves, between machines.
func (s *Server) HandleWorkspace(ctx context.Context, body []byte) ([]byte, error) {
	if s.cfg.Workspace == nil {
		return nil, &CodedError{Code: "unsupported", Msg: s.cfg.Machine + " does not serve files"}
	}
	return s.cfg.Workspace(ctx, body)
}

// HandleInventory returns the machine's inventory line and JSON. The request body is ignored.
func (s *Server) HandleInventory(ctx context.Context, body []byte) ([]byte, error) {
	var rep meshproto.InventoryReply
	rep.Machine = s.cfg.Machine
	if s.cfg.Inventory != nil {
		rep.Line, rep.JSON = s.cfg.Inventory()
	}
	out, err := json.Marshal(rep)
	if err != nil {
		return nil, &CodedError{Code: CodeInternal, Msg: err.Error()}
	}
	return out, nil
}

// fromSpawn keeps the spawn error code, or maps anything else (a cancelled context included)
// to internal.
func fromSpawn(err error) error {
	if c := spawn.CodeOf(err); c != "" {
		return &CodedError{Code: string(c), Msg: err.Error(), Err: err}
	}
	return &CodedError{Code: CodeInternal, Msg: err.Error(), Err: err}
}
