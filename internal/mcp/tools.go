package mcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
)

// Daemon asks the local daemon. ErrDown: it does not run.
type Daemon func(ctx context.Context, req map[string]any, out any, timeout time.Duration) error

// ErrDown is returned by a Daemon that cannot be reached.
var ErrDown = errors.New("the RSAP daemon is not running on this machine: start it with `rsap up`")

// Env is what the tools know of the session they serve.
type Env struct {
	Ask    Daemon
	Caller func() string // Claude's session ID, "" when unknown
	Cwd    string
	All    bool // with session_spawn and session_send, for agents that have no RSAP plugin (PRD-37)
}

// call is the call that a tool is running for. It tells the daemon which session it comes from, when several share
// this server.
type call struct {
	tool string
	args json.RawMessage
}

type callKey struct{}

const (
	defaultWait = 60
	maxWait     = 300
	maxText     = 40 << 10
	quick       = 30 * time.Second
	long        = 45 * time.Minute
)

func schema(required string, props ...string) json.RawMessage {
	req := ""
	if required != "" {
		req = `,"required":["` + strings.ReplaceAll(required, " ", `","`) + `"]`
	}
	return json.RawMessage(`{"type":"object","properties":{` + strings.Join(props, ",") + `}` + req + `,"additionalProperties":false}`)
}

const (
	session        = `"session":{"type":"string","description":"alias or ID"}`
	sessionOrGroup = `"session":{"type":"string","description":"alias, ID or @group:<name>"}`
)

func isGroup(addr string) bool {
	return strings.HasPrefix(addr, "@group:") || strings.HasPrefix(addr, "group:") || strings.Contains(addr, "/@group:")
}

var readOnly = map[string]any{"readOnlyHint": true, "openWorldHint": false}

func run[A any](f func(context.Context, A) (string, any, error)) func(context.Context, json.RawMessage) (string, any, error) {
	return func(ctx context.Context, raw json.RawMessage) (string, any, error) {
		var a A
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&a); err != nil {
			return "", nil, fmt.Errorf("bad arguments: %w", err)
		}
		return f(ctx, a)
	}
}

func opError(e daemon.OpError) error {
	if e.Code == "" {
		return nil
	}
	return fmt.Errorf("[%s] %s", e.Code, e.Error)
}

func cut(s string) string {
	if len(s) > maxText {
		return strings.ToValidUTF8(s[:maxText], "") + "\n[cut: `rsap result` in a shell prints all of it]"
	}
	return s
}

type bySession struct {
	Session string `json:"session"`
}

// Tools are the tools of the server.
func Tools(e Env) []Tool {
	ts := e.tools()
	if e.All {
		ts = append(ts, e.more()...)
	}
	for i := range ts {
		name, run := ts[i].Name, ts[i].Run
		ts[i].Run = func(ctx context.Context, args json.RawMessage) (string, any, error) {
			return run(context.WithValue(ctx, callKey{}, call{name, args}), args)
		}
	}
	return ts
}

func (e Env) tools() []Tool {
	return []Tool{
		{Name: "mesh_machines", Annotations: readOnly, Schema: schema(""),
			Description: "Machines of the mesh: free RAM and disk, load, tags, number of sessions.",
			Run:         run(e.machines)},
		{Name: "mesh_sessions", Annotations: readOnly,
			Description: "Coding agent sessions on all machines, with alias, state, parent and the address for messages.",
			Schema: schema("", `"machine":{"type":"string"}`, `"status":{"type":"string","enum":["starting","busy","idle","stopped"]}`,
				`"parent":{"type":"string","description":"only sessions started by this one; \"me\" for yours"}`),
			Run: run(e.sessions)},
		{Name: "session_result", Annotations: readOnly,
			Description: "Last answer of a background session, and whether it still works.",
			Schema:      schema("session", sessionOrGroup, `"turn":{"type":"integer","minimum":1,"description":"an earlier turn"}`),
			Run:         run(e.result)},
		{Name: "session_wait", Annotations: readOnly,
			Description: "Wait until background sessions are done with their turn and return their answers. With timed_out, call it again.",
			Schema: schema("sessions", `"sessions":{"type":"array","items":{"type":"string"},"minItems":1,"description":"aliases, IDs or @group:<name>"}`,
				`"any":{"type":"boolean","description":"return when one is done"}`,
				fmt.Sprintf(`"seconds":{"type":"number","minimum":0,"maximum":%d,"description":"default %d"}`, maxWait, defaultWait)),
			Run: run(e.wait)},
		{Name: "session_peek", Annotations: readOnly,
			Description: "What a background session is doing now: time in the turn, last tool calls, last text.",
			Schema:      schema("session", session), Run: run(e.peek)},
		{Name: "session_stop", Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": true, "openWorldHint": false},
			Description: "Stop a background session that you started. A message starts it again.",
			Schema:      schema("session", sessionOrGroup, `"force":{"type":"boolean","description":"also one you did not start; only when the user asked for it"}`),
			Run:         run(e.stop)},
		{Name: "message_status", Annotations: readOnly,
			Description: "What became of messages you sent to sessions: queued, written, seen or dropped.",
			Schema:      schema("", `"msg_id":{"type":"string","description":"default: your latest messages"}`),
			Run:         run(e.message)},
		{Name: "workspace_fetch", Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false},
			Description: "Bring a session's commits and uncommitted changes into your Git repository as a branch. Your checked-out branch and files stay as they are.",
			Schema: schema("session", session, `"into":{"type":"string","description":"repository, default the current one"}`,
				`"branch":{"type":"string","description":"default rsap/<alias>"}`),
			Run: run(e.fetch)},
	}
}

func (e Env) machines(ctx context.Context, _ struct{}) (string, any, error) {
	var r daemon.MachinesReply
	if err := e.Ask(ctx, map[string]any{"op": "machines"}, &r, quick); err != nil {
		return "", nil, err
	}
	var b strings.Builder
	for _, m := range r.Machines {
		fmt.Fprintf(&b, "%s", m.Name)
		if m.Self {
			b.WriteString(" (this machine)")
		}
		switch {
		case m.SSH == daemon.HostCold:
			b.WriteString(": over SSH, nothing runs there yet\n")
		case !m.Known:
			b.WriteString(": no figures received yet\n")
		default:
			fmt.Fprintf(&b, ": RAM %s of %s free, disk %s of %s free, load %.1f, %d busy and %d idle sessions", gib(m.FreeRAM), gib(m.TotalRAM), gib(m.FreeDisk), gib(m.TotalDisk), m.Load1, m.Sessions.Busy, m.Sessions.Idle)
			if len(m.Tags) > 0 {
				b.WriteString(", tags " + strings.Join(m.Tags, ","))
			}
			for _, a := range m.Agents {
				b.WriteString(", " + a.Name + " " + a.Version)
			}
			b.WriteString("\n")
		}
	}
	return b.String(), r, nil
}

func gib(n int64) string { return fmt.Sprintf("%.1fG", float64(n)/(1<<30)) }

func (e Env) list(ctx context.Context) ([]daemon.Listed, error) {
	var r daemon.ListReply
	err := e.Ask(ctx, map[string]any{"op": "ls"}, &r, quick)
	return r.Entities, err
}

// me is the entity ID of the session that this server belongs to.
func (e Env) me(ctx context.Context) (string, error) {
	id := e.Caller()
	if id == "" {
		return "", errors.New("[caller_unknown] RSAP cannot tell which session this is")
	}
	r, err := e.who(ctx, id)
	return r.ID, err
}

func (e Env) who(ctx context.Context, caller string) (r daemon.ResolveReply, err error) {
	c, _ := ctx.Value(callKey{}).(call)
	if err := e.Ask(ctx, map[string]any{"op": "whoami", "caller_session": caller, "tool": c.tool, "input": c.args}, &r, quick); err != nil {
		return r, err
	}
	return r, opError(r.OpError)
}

func (e Env) sessions(ctx context.Context, a struct {
	Machine string `json:"machine"`
	Status  string `json:"status"`
	Parent  string `json:"parent"`
}) (string, any, error) {
	all, err := e.list(ctx)
	if err != nil {
		return "", nil, err
	}
	if a.Parent == "me" {
		if a.Parent, err = e.me(ctx); err != nil {
			return "", nil, err
		}
	} else if a.Parent != "" {
		var r daemon.ResolveReply
		if err := e.Ask(ctx, map[string]any{"op": "resolve", "to": a.Parent}, &r, quick); err != nil {
			return "", nil, err
		}
		if err := opError(r.OpError); err != nil {
			return "", nil, err
		}
		a.Parent = r.ID
	}
	out := daemon.ListReply{Entities: []daemon.Listed{}}
	var b strings.Builder
	for _, x := range all {
		if a.Machine != "" && !strings.HasPrefix(x.ID, a.Machine+"/") || a.Status != "" && x.Status != a.Status || a.Parent != "" && x.Parent != a.Parent {
			continue
		}
		out.Entities = append(out.Entities, x)
		fmt.Fprintf(&b, "%s", x.ID)
		if x.Alias != "" {
			fmt.Fprintf(&b, " %s", x.Alias)
		}
		kind := "background"
		if x.Role != "bg" {
			kind = "a user's own"
		}
		if x.With != "" {
			kind += " " + x.With
		}
		fmt.Fprintf(&b, " (%s) %s %s", kind, x.Status, x.Address)
		if x.Parent != "" {
			b.WriteString(" started by " + x.Parent)
		}
		b.WriteString("\n")
	}
	if len(out.Entities) == 0 {
		b.WriteString("no such sessions")
	}
	return b.String(), out, nil
}

func resultText(r daemon.ResultReply) string {
	name := r.Alias
	if name == "" {
		name = r.ID
	}
	s := fmt.Sprintf("%s: %s, turn %d of %d", name, r.State, r.Turn, r.Turns)
	if r.Dialog != "" {
		s += ", waits at a " + r.Dialog
	}
	if r.Text == "" {
		return s + "\n"
	}
	return s + "\n" + cut(r.Text) + "\n"
}

func (e Env) result(ctx context.Context, a struct {
	bySession
	Turn int `json:"turn"`
}) (string, any, error) {
	if isGroup(a.Session) {
		if a.Turn != 0 {
			return "", nil, errors.New("[bad_request] turn is for one session, not for a group")
		}
		return e.waitFor(ctx, []string{a.Session}, false, 0)
	}
	var r daemon.ResultReply
	if err := e.Ask(ctx, map[string]any{"op": "result", "to": a.Session, "n": a.Turn}, &r, 2*time.Minute); err != nil {
		return "", nil, err
	}
	if err := opError(r.OpError); err != nil {
		return "", nil, err
	}
	s := resultText(r)
	r.Text = cut(r.Text)
	return s, r, nil
}

func (e Env) wait(ctx context.Context, a struct {
	Sessions []string `json:"sessions"`
	Any      bool     `json:"any"`
	Seconds  *float64 `json:"seconds"`
}) (string, any, error) {
	if len(a.Sessions) == 0 {
		return "", nil, errors.New("bad arguments: sessions is empty")
	}
	secs := float64(defaultWait)
	if a.Seconds != nil {
		secs = min(max(*a.Seconds, 0), maxWait)
	}
	return e.waitFor(ctx, a.Sessions, a.Any, secs)
}

func (e Env) waitFor(ctx context.Context, sessions []string, anyOne bool, secs float64) (string, any, error) {
	var r daemon.WaitReply
	if err := e.Ask(ctx, map[string]any{"op": "wait", "addrs": sessions, "any": anyOne, "wait": secs}, &r, time.Duration(secs*float64(time.Second))+2*time.Minute); err != nil {
		return "", nil, err
	}
	out := struct {
		daemon.WaitReply
		TimedOut bool `json:"timed_out"`
	}{WaitReply: r}
	done := 0
	var b strings.Builder
	for i := range r.Results {
		x := &r.Results[i]
		if x.Finished() {
			done++
		}
		if x.Code != "" {
			name := cmp.Or(x.Alias, x.Addr)
			if name == "" && i < len(sessions) { // a daemon from before groups
				name = sessions[i]
			}
			fmt.Fprintf(&b, "%s: [%s] %s\n", name, x.Code, x.Error)
			continue
		}
		b.WriteString(resultText(*x))
		x.Text = cut(x.Text)
	}
	if out.TimedOut = done < len(r.Results) && !(anyOne && done > 0); out.TimedOut {
		b.WriteString("Not all are done yet: call session_wait again.\n")
	}
	return b.String(), out, nil
}

func (e Env) peek(ctx context.Context, a bySession) (string, any, error) {
	var r daemon.PeekReply
	if err := e.Ask(ctx, map[string]any{"op": "peek", "to": a.Session}, &r, time.Minute); err != nil {
		return "", nil, err
	}
	return daemon.PeekText(r), r, opError(r.OpError)
}

func (e Env) stop(ctx context.Context, a struct {
	bySession
	Force bool `json:"force"`
}) (string, any, error) {
	me, err := e.me(ctx) // also with force: somebody must answer for it
	if err != nil {
		return "", nil, err
	}
	var r daemon.StopReply
	if err := e.Ask(ctx, map[string]any{"op": "stop", "to": a.Session, "dry_run": true}, &r, quick); err != nil {
		return "", nil, err
	}
	if r.Code != "" {
		return "", nil, fmt.Errorf("[%s] %s", r.Code, r.Error)
	}
	targets := r.Tree // of a group
	if r.Group == "" {
		targets = []daemon.StopReply{r}
	}
	for _, x := range targets {
		if x.ID == me {
			if r.Group != "" {
				return "", nil, fmt.Errorf("[bad_request] this session is in the group %s: stop the others one by one", r.Group)
			}
			return "", nil, errors.New("[bad_request] that is this session")
		}
	}
	if !a.Force {
		all, err := e.list(ctx)
		if err != nil {
			return "", nil, err
		}
		for _, t := range targets {
			for _, x := range all {
				if x.ID == t.ID && x.Parent != me {
					return "", nil, fmt.Errorf("[not_yours] you did not start %s: ask your user, then use force", t.ID)
				}
			}
		}
	}
	r = daemon.StopReply{}
	if err := e.Ask(ctx, map[string]any{"op": "stop", "to": a.Session}, &r, 5*time.Minute); err != nil {
		return "", nil, err
	}
	if r.Code != "" {
		var left strings.Builder
		for _, x := range r.Tree {
			if x.Code != "" {
				fmt.Fprintf(&left, "; %s: [%s] %s", x.ID, x.Code, x.Error)
			}
		}
		return "", nil, fmt.Errorf("[%s] %s%s", r.Code, r.Error, left.String())
	}
	if r.Group != "" {
		var b strings.Builder
		fmt.Fprintf(&b, "group %s: %d session(s) stopped\n", r.Group, len(r.Tree))
		for _, x := range r.Tree {
			fmt.Fprintf(&b, "%s %s\n", x.ID, x.Alias)
		}
		return b.String(), r, nil
	}
	return r.ID + ": " + r.Result, r, nil
}

func (e Env) message(ctx context.Context, a struct {
	ID string `json:"msg_id"`
}) (string, any, error) {
	req := map[string]any{"op": "msg", "id": a.ID}
	if a.ID == "" {
		me, err := e.me(ctx)
		if err != nil {
			return "", nil, err
		}
		req["to"] = me
	}
	var r daemon.MsgReply
	if err := e.Ask(ctx, req, &r, quick); err != nil {
		return "", nil, err
	}
	var b strings.Builder
	for _, m := range r.Messages {
		fmt.Fprintf(&b, "%s to %s: %s", m.MsgID, m.To, m.State)
		if m.Reason != "" {
			b.WriteString(" (" + m.Reason + ")")
		}
		b.WriteString("\n")
	}
	if len(r.Messages) == 0 {
		b.WriteString("no messages")
	}
	return b.String(), r, opError(r.OpError)
}

func (e Env) fetch(ctx context.Context, a struct {
	bySession
	Into   string `json:"into"`
	Branch string `json:"branch"`
}) (string, any, error) {
	if !filepath.IsAbs(a.Into) {
		cwd := e.Cwd
		if id := e.Caller(); strings.HasPrefix(id, "key:") { // this server may run elsewhere
			r, err := e.who(ctx, id)
			if err != nil {
				return "", nil, err
			}
			cwd = r.Cwd
		}
		a.Into = filepath.Join(cwd, a.Into)
	}
	var r daemon.FetchReply
	if err := e.Ask(ctx, map[string]any{"op": "fetch", "to": a.Session, "repo": a.Into, "branch": a.Branch}, &r, long); err != nil {
		return "", nil, err
	}
	return daemon.FetchText(r), r, opError(r.OpError)
}
