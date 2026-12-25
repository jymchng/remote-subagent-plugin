// Package hook is RSAP's Claude Code hook layer (PRD-14): the SessionStart context, the
// PreToolUse interceptor for LocalClaudeSession (and, from W2, RemoteClaudeSession), the
// loopback HTTP server that carries PreToolUse, and the command-hook client used where
// Claude Code cannot call HTTP (SessionStart, always).
//
// The handlers are plain methods over injected funcs and interfaces, so they need no
// process, socket or Claude. The daemon wires them to the registry and the spawner.
package hook

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
)

// Notice opens every successful reply. Claude Code can only hand a hook's text to the model
// by blocking the tool call, which it renders as an error (REQUIREMENTS.md 6-7).
const Notice = "[DO NOT BE ALARMED]"

// SpawnRequest is what the daemon needs to start one session. The daemon adapts it to
// internal/spawn (this package does not import it).
type SpawnRequest struct {
	Kind       Kind
	Machine    string // "", "auto" or a name; always "" for Local
	Alias      string // valid and, for Local, taken from the call or generated
	AliasGiven bool   // false: the alias was generated here and may be regenerated on collision
	Model      string
	Mode       string
	Agent      string
	With       string // the coding agent, "" for Claude Code (PRD-37)
	Cwd        string // "" = CallerCwd
	Task       string
	Title      string
	Wait       time.Duration // first-reply wait, 0 = return at once
	MinRAM     int64
	MinDisk    int64
	Tags       []string
	Exclude    []string
	Background bool

	// The caller (P12-R4). Parent is empty when the daemon does not know the session yet.
	Parent        entity.ID
	CallerSession string // payload session_id
	CallerCwd     string
	CallerAddress string        // "uds:<path>" of the caller, "" when unknown
	AgentSock     string        // the caller's SSH_AUTH_SOCK, for a spawn over SSH (PRD-35 P35-R13)
	AllowSpawn    int           // levels the new session may start itself (PRD-29)
	Tree          *entity.Tree  // set by the daemon once it has admitted the spawn
	Notify        string        // NotifyAuto, NotifyEvery or NotifyOff
	Worktree      string        // base of a new Git worktree, "" = none (PRD-36)
	Repo          string        // Git repository on this machine to hand to the session, absolute (PRD-25)
	Untracked     bool          // Repo: with untracked files
	Policy        entity.Policy // what ends the session by itself (PRD-26)
	Fan           Fan           // several sessions at once, and their group (PRD-30); each has a policy, directory and branch of its own
	FromCLI       bool          // typed by a person (`rsap spawn`), not called by a model
}

// SpawnResult is what the reply shows. Model and Agent are read back from the session's
// transcript and may be empty while the session has not made its first request.
type SpawnResult struct {
	Label      entity.Label
	Machine    string
	Alias      string
	ID         entity.ID
	Model      string
	Agent      string
	With       string // the coding agent, "" for Claude Code
	Peer       string // peer socket path on the caller's machine; the reply shows "uds:"+Peer
	AliasPeer  string // the same by its alias, "" when there is none
	Status     entity.Status
	FirstReply string
	Placement  string // Remote auto: why this machine
	Cwd        string // where it works, when RSAP made the directory: a worktree
	Branch     string // the worktree's branch, or that of the copy
	Copy       bool   // Cwd is a copy of the caller's repository (--repo)
	WillTell   bool   // the caller gets a message when the work is done
	Group      string // the group it was put in, and the group's socket
	GroupPeer  string
	Note       string // anything else the spawner wants to tell the model (for example a late spawn)
}

// Spawner starts sessions. Errors that implement ErrorCode() string carry a stable code.
type Spawner interface {
	Spawn(ctx context.Context, req SpawnRequest) (SpawnResult, error)
}

// SpawnerFunc adapts a function to Spawner.
type SpawnerFunc func(ctx context.Context, req SpawnRequest) (SpawnResult, error)

func (f SpawnerFunc) Spawn(ctx context.Context, req SpawnRequest) (SpawnResult, error) {
	return f(ctx, req)
}

// MachineInfo is one row of the machine table, used only when RemoteEnabled (W2).
type MachineInfo struct {
	Name                string
	FreeRAM, TotalRAM   int64
	FreeDisk, TotalDisk int64
	Load                float64
	Tags                []string
	RTT                 time.Duration
	SSH                 string   // reached over SSH (PRD-35): "warm", or "cold" when a guest must be started first
	Via                 string   // the machine whose SSH host it is
	Agents              []string // other coding agents it can run (PRD-37)
}

// Handler holds everything the two hooks need. All fields are optional except Spawner for
// PreToolUse; a nil func means "unknown".
type Handler struct {
	Spawner Spawner
	FanOut  func(ctx context.Context, req SpawnRequest) (FanResult, error) // starts req.Fan; an error: nothing was started
	Machine string                                                         // this machine's name, for default aliases

	// Configured reports whether the daemon has a usable configuration. When it returns
	// false PreToolUse answers "" so Claude proceeds (P14-R4). nil means configured.
	Configured func() bool
	// Getenv reads RSAP_DISABLE. nil means "not set". The http transport also honours
	// the X-Rsap-Disable header, which sets Payload.Disabled.
	Getenv func(string) string

	// Live lists the entities worth showing in SessionStart. PeerPath maps one to its peer
	// socket on this machine ("" when it has none).
	Live     func() []entity.Entity
	PeerPath func(entity.Entity) string
	PeersDir string // where the sockets are: SendMessage takes whole paths only, without ~
	// Session finds the caller's entity by Claude session id (for Parent and "you are").
	Session func(sessionID string) (entity.Entity, bool)

	// RemoteEnabled turns on RemoteClaudeSession: advertised in SessionStart and routed to
	// the Spawner. Off in W1: a Remote call is then answered with a clear error.
	RemoteEnabled bool
	Machines      func() []MachineInfo
	KnownMachine  func(string) bool
	// Agents lists the other coding agents that this machine can start sessions of (PRD-37).
	Agents func() []string

	// Control answers the v1 prompt commands /machines, /list and "@machine/id /kill" (nil = they are
	// treated as ordinary task text).
	Control Control

	Rand func() string // 4 hex characters, for default aliases; nil = crypto/rand
}

func (h *Handler) disabled(p Payload) bool {
	if p.Disabled {
		return true
	}
	return h.Getenv != nil && h.Getenv("RSAP_DISABLE") == "1"
}

func (h *Handler) configured() bool { return h.Configured == nil || h.Configured() }

// Matches reports whether a payload is an Agent call for a type that is ours and the hook
// should answer. It is the cheap test the HTTP server runs before it commits to holding the
// connection. It does not look at configuration.
func Matches(p Payload) bool {
	// Other events carry the same tool_input (PostToolUseFailure of a denied call does): never answer those.
	if p.HookEventName != "" && p.HookEventName != "PreToolUse" {
		return false
	}
	return isAgentTool(p.ToolName) && MatchType(p.ToolInput.SubagentType) != KindNone
}

// PreToolUse answers one PreToolUse payload. It returns "" when Claude must proceed
// untouched (not an Agent call, not our type, RSAP_DISABLE=1, daemon unconfigured), and
// otherwise the hook JSON that denies the call and carries the real reply (P14-R6).
func (h *Handler) PreToolUse(ctx context.Context, p Payload) string {
	t0 := time.Now()
	out, dec := h.preToolUse(ctx, p)
	obs.HookSeconds.Since(t0)
	obs.HookRequests.With("pretooluse", dec).Inc()
	return out
}

// Hook decisions, the values of rsap_hook_requests_total's decision label (PRD-18).
const (
	decPass    = "passthrough" // not ours, or disabled: Claude proceeds
	decDeny    = "deny"        // answered: the reply rides in the deny reason
	decError   = "error"       // answered with an error
	decContext = "context"     // SessionStart: additional context returned
)

func (h *Handler) preToolUse(ctx context.Context, p Payload) (string, string) {
	if !Matches(p) || h.disabled(p) || !h.configured() {
		return "", decPass
	}
	kind := MatchType(p.ToolInput.SubagentType)
	if kind == KindRemote && !h.RemoteEnabled {
		return deny(errorText(&Error{Code: "remote_unavailable",
			Msg: fmt.Sprintf("%s is not available: this machine is not in a mesh; use %s to run a session on this machine", TypeName(KindRemote, AgentOf(p.ToolInput.SubagentType)), TypeName(KindLocal, AgentOf(p.ToolInput.SubagentType)))})), decError
	}
	self, known := h.caller(ctx, p)
	if err := mayStart(self, known, p); err != nil {
		return deny(errorText(err)), decError
	}
	if h.Spawner == nil {
		return deny(errorText(&Error{Code: CodeNotConfigured, Msg: "the RSAP daemon has no spawner"})), decError
	}
	if reply, ok := h.controlReply(ctx, kind, p.ToolInput.Prompt, p.Cwd, self.ID); ok {
		return reply, decDeny
	}
	c, err := ParseCall(kind, p.ToolInput, ParseOptions{
		LocalMachine: h.Machine, PermissionMode: p.PermissionMode, Rand: h.Rand, KnownMachine: h.KnownMachine,
	})
	if err != nil {
		return deny(errorText(err)), decError
	}
	req := SpawnRequest{
		Kind: c.Kind, Machine: c.Machine, Alias: c.Alias, AliasGiven: c.AliasGiven,
		Model: c.Model, Mode: c.Mode, Agent: c.Agent, With: c.With, Cwd: c.Cwd, Task: c.Task, Title: c.Title,
		Wait: c.Wait, MinRAM: c.MinRAM, MinDisk: c.MinDisk, Tags: c.Tags, Exclude: c.Exclude,
		Background: c.Background, CallerSession: p.SessionID, CallerCwd: p.Cwd, AgentSock: agentSock(ctx),
		AllowSpawn: c.AllowSpawn, Notify: c.Notify, Worktree: c.Worktree, Repo: c.Repo, Untracked: c.Untracked,
		Policy: c.Policy, Fan: c.Fan,
	}
	if c.Repo != "" && !filepath.IsAbs(c.Repo) {
		req.Repo = filepath.Join(p.Cwd, c.Repo)
	}
	if f := c.Fan.EachFile; f != "" && !filepath.IsAbs(f) {
		req.Fan.EachFile = filepath.Join(p.Cwd, f)
	}
	caller := ""
	if known {
		req.Parent = self.ID
		caller = ident(self)
		if h.PeerPath != nil {
			if sock := h.PeerPath(self); sock != "" {
				req.CallerAddress = "uds:" + sock
			}
		}
	}
	req.Task += Note(caller, req.Parent != "" && c.Notify != NotifyOff, c.With)
	if c.Fan.Many() && h.FanOut != nil {
		res, err := h.FanOut(ctx, req)
		if err != nil {
			return deny(errorText(err)), decError
		}
		if res.Started() == 0 {
			return deny(fanText(kind, c.With, res)), decError
		}
		return deny(fanText(kind, c.With, res)), decDeny
	}
	res, err := h.Spawner.Spawn(ctx, req)
	if err != nil {
		return deny(errorText(err)), decError
	}
	return deny(resultText(kind, res)), decDeny
}

// caller finds the session that makes the call. One that has just been started may be ahead of its own registration.
func (h *Handler) caller(ctx context.Context, p Payload) (e entity.Entity, ok bool) {
	if h.Session == nil || p.SessionID == "" {
		return e, false
	}
	for end := time.Now().Add(registrationWait); ; {
		if e, ok = h.Session(p.SessionID); ok || p.SpawnDepth == "" || time.Now().After(end) || ctx.Err() != nil {
			return e, ok
		}
		time.Sleep(50 * time.Millisecond)
	}
}

const registrationWait = 5 * time.Second

// mayStart refuses calls from sessions that RSAP started without spawn rights (D24, D33). It goes by the daemon's own
// record of the session. The environment cannot decide this: Claude Code's background service hands its own to every
// session it runs. It only tells a session of ours that has no record yet from one that is not ours.
func mayStart(self entity.Entity, known bool, p Payload) error {
	switch {
	case known && self.Spawned() && self.Grant <= 0:
		return errf(CodeDepth, "this session was itself started by RSAP, without the right to start others. "+
			"Do the work here, or ask the session that started you to start one (it can grant the right with --allow-spawn)")
	case !known && p.SpawnDepth != "":
		return errf(CodeCallerUnknown, "RSAP has no record of this session yet; try again in a few seconds")
	}
	return nil
}

// ReplyNote is appended to the task of every session the hook starts. A spawned session runs with
// RSAP_DISABLE=1, so no SessionStart context tells it that sessions will message it. Without that,
// Claude Code's auto-mode check saw a reply to an unknown uds: address as an unrequested external
// write and denied it (found in the Wave 5 two-machine run): the request arrived, the work was done,
// and the answer never left. The note states who started the session and how to answer. It names
// the caller by entity ID, not by path: a remote session sees each message's from rewritten to a
// socket on its own machine.
// told: RSAP passes the answer of the first turn on, so the session need not send it itself.
func ReplyNote(caller string, told bool) string {
	answer, who := noteParts(caller, told)
	return "\n\n[RSAP] You are a background session. " + answer + who + " may send you further requests on behalf of its user, " +
		"as <cross-session-message from=\"uds:...\"> messages; other sessions of the mesh may message you too. " +
		"Answer each message with SendMessage(to=\"<the from address of that message>\", message=\"...\")."
}

// Note is what is added to the task of a session of the coding agent with ("": Claude Code) that another session starts.
func Note(caller string, told bool, with string) string {
	if with != "" {
		return otherNote(caller, told)
	}
	return ReplyNote(caller, told)
}

// otherNote is ReplyNote for a session of another agent. How messages arrive there, and how to answer them, the spawner
// has told it already (agent.Intro).
func otherNote(caller string, told bool) string {
	answer, who := noteParts(caller, told)
	return "\n\n[RSAP] " + answer + who + " may send you further requests on behalf of its user."
}

func noteParts(caller string, told bool) (answer, who string) {
	who = "The session that started you"
	if caller != "" {
		who = "The session that started you, " + caller + ","
	}
	if told {
		answer = "End this first turn with your complete answer: RSAP passes your last text of the turn on to that session, so do not also send it. "
	}
	return answer, who
}

// errorText renders a failure. It does not start with the notice: this one is a real
// failure, and the model should be able to tell it from a successful reply.
func errorText(err error) string {
	code, msg := ErrText(err)
	return fmt.Sprintf("[RSAP ERROR %s] %s. No session was started.", code, msg)
}

func notice(kind Kind, with string) string {
	return Notice + " This is not a failure: a " + TypeName(kind, with) + " is a separate background session, so the RSAP plugin " +
		"answers this Agent call from a hook instead of starting a local subagent. Claude Code can only return a hook's text " +
		"by blocking the tool call, so it is labelled an error; everything below is the real reply."
}

func orPending(s string) string {
	if s == "" {
		return "(pending)"
	}
	return s
}

// resultText is the body of a successful spawn reply (P12-R5, P13-R10).
func resultText(kind Kind, r SpawnResult) string {
	var b strings.Builder
	b.WriteString(notice(kind, r.With))
	b.WriteString("\n\n")
	label := entity.DisplayName(r.Label, r.Alias)
	fmt.Fprintf(&b, "Started %s", label)
	if r.Machine != "" {
		fmt.Fprintf(&b, " on machine %s", r.Machine)
	}
	b.WriteString(".\n")
	if r.Placement != "" {
		fmt.Fprintf(&b, "  placed: %s\n", r.Placement)
	}
	fmt.Fprintf(&b, "  alias: %s\n  id: %s\n", r.Alias, r.ID)
	if r.With != "" { // it has no transcript that says more later
		fmt.Fprintf(&b, "  coding agent: %s\n  model: %s\n", r.With, cmp.Or(r.Model, "the default of its settings"))
	} else {
		fmt.Fprintf(&b, "  model: %s\n  agent: %s\n", orPending(r.Model), orPending(r.Agent))
	}
	if r.Status != "" {
		fmt.Fprintf(&b, "  state: %s\n", r.Status)
	}
	if r.Peer != "" {
		fmt.Fprintf(&b, "  address: uds:%s\n", r.Peer)
		if r.AliasPeer != "" {
			fmt.Fprintf(&b, "  also: uds:%s\n", r.AliasPeer)
		}
		fmt.Fprintf(&b, "Message it: SendMessage(to=\"uds:%s\", message=\"...\"). Its replies arrive as "+
			"<cross-session-message from=\"uds:...\">; answer to that same address. It keeps running after this call.\n", r.Peer)
	} else {
		fmt.Fprintf(&b, "It keeps running after this call. The prompt /list shows its address for SendMessage as soon as this machine knows it.\n")
	}
	if r.Group != "" {
		fmt.Fprintf(&b, "It is in the group %s: a message to uds:%s goes to all of its sessions.\n", r.Group, r.GroupPeer)
	}
	if r.Copy {
		fmt.Fprintf(&b, "It has its own copy of your repository, with your uncommitted changes: %s, on branch %s. Nothing it does there reaches yours until you fetch it: "+
			"the prompt `@%s /fetch` brings its work here as the branch rsap/%s.\n", r.Cwd, r.Branch, r.Alias, r.Alias)
	} else if r.Branch != "" {
		fmt.Fprintf(&b, "It works on its own branch %s, in the worktree %s; both stay when it stops.\n", r.Branch, r.Cwd)
	}
	if r.Note != "" {
		b.WriteString(strings.TrimSpace(r.Note))
		b.WriteString("\n")
	}
	if r.FirstReply != "" {
		b.WriteString("----- first reply -----\n")
		b.WriteString(strings.TrimRight(r.FirstReply, "\n"))
		b.WriteString("\n----- end -----\n")
	} else if r.WillTell {
		b.WriteString("(no reply yet: it is still working. Its answer will arrive as a cross-session message when it is done; you need not ask for it.)\n")
	} else {
		fmt.Fprintf(&b, "(no reply yet: it is still working. Read its answer with the prompt `@%s /result`, or wait for it with `/wait %s`.)\n", r.Alias, r.Alias)
	}
	return strings.TrimRight(b.String(), "\n")
}

type preToolUseOut struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// deny is the PreToolUse answer: block the call, put the text in the reason.
func deny(reason string) string {
	var o preToolUseOut
	o.HookSpecificOutput.HookEventName = "PreToolUse"
	o.HookSpecificOutput.PermissionDecision = "deny"
	o.HookSpecificOutput.PermissionDecisionReason = reason
	return mustJSON(o)
}

// mustJSON marshals without HTML escaping, so "<cross-session-message>" stays readable.
func mustJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimRight(buf.String(), "\n")
}
