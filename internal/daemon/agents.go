package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/inventory"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// Sessions of other coding agents (PRD-37): what the daemon does beside the spawner.

const (
	agentScan   = 20 * time.Second
	agentDetect = 5 * time.Minute
)

func (d *Daemon) agentList() (l []inventory.Agent, any bool) {
	if p := d.agents.Load(); p != nil {
		l = *p
	}
	return l, d.cfg.Agents != nil
}

// agentLoop looks which agents are installed and which sessions of theirs the user has open.
func (d *Daemon) agentLoop(ctx context.Context) {
	if d.cfg.Agents == nil {
		return
	}
	select {
	case <-d.settled: // our own sessions are known now
	case <-ctx.Done():
		return
	}
	var at time.Time
	for ctx.Err() == nil {
		if time.Since(at) >= agentDetect {
			l := []inventory.Agent{}
			for _, a := range d.Spawner.Agents(ctx) {
				l = append(l, inventory.Agent{Name: a.Name, Version: a.Version})
			}
			if ctx.Err() != nil {
				return
			}
			d.agents.Store(&l)
			at = time.Now()
		}
		if !d.cfg.NoDiscover {
			d.Spawner.ScanOthers(ctx)
		}
		_ = sleep(ctx, agentScan)
	}
}

// keyPrefix marks a caller that is known by the key RSAP gave to its MCP server.
const keyPrefix = "key:"

// callerOp answers "whoami": a session of Claude Code by its ID, one of another agent by its key.
func (d *Daemon) callerOp(ctx context.Context, req adminRequest) ResolveReply {
	key, ok := strings.CutPrefix(req.CallerSession, keyPrefix)
	if !ok {
		e, ok := d.sessionByClaudeID(req.CallerSession)
		if !ok {
			return ResolveReply{OpError: opErr("caller_unknown", "RSAP has no record of this session yet; try again in a few seconds")}
		}
		return d.resolveOp(string(e.ID))
	}
	id, err := d.Spawner.CallerByKey(ctx, key, req.Tool, req.Input)
	if err != nil {
		return ResolveReply{OpError: opErr("caller_unknown", "RSAP cannot tell which session this is: %v", err)}
	}
	return d.resolveOp(string(id))
}

// AttachReply answers "attach" (`rsap attach`): the command that opens a session in a terminal of this machine.
type AttachReply struct {
	OpError
	Args []string `json:"args,omitempty"`
	Env  []string `json:"env,omitempty"`
	Cwd  string   `json:"cwd,omitempty"`
}

func (d *Daemon) attachOp(addr string) (r AttachReply) {
	dest, ok := d.resolve(addr)
	e, found := d.Registry.Get(entity.ID(dest))
	switch {
	case !ok || !found:
		r.OpError = opErr("not_found", "no session matches %q (see `rsap ls`)", addr)
	case e.Machine != d.cfg.Machine:
		r.OpError = opErr("wrong_machine", "%s runs on %s: run `rsap attach %s` there", addr, e.Machine, firstNonEmpty(e.Alias, string(e.ID)))
	case e.With() != "":
		args, env, err := d.Spawner.Attach(e.ID)
		if err != nil {
			r.OpError = opErr(firstNonEmpty(errCode(err), "attach_failed"), "%v", err)
			return r
		}
		r.Args, r.Env, r.Cwd = args, env, e.Cwd
	case e.Role != entity.RoleBG:
		r.OpError = opErr("foreground_session", "%s is open in a terminal already", e.ID)
	default:
		_, short, _ := e.ID.Split()
		r.Args, r.Cwd = []string{firstNonEmpty(d.cfg.ClaudeBin, "claude"), "attach", short}, e.Cwd
	}
	return r
}

// attachHint is the command a person runs to answer a dialog of the session.
func attachHint(e *entity.Entity) string {
	if e.With() != "" {
		return "rsap attach " + firstNonEmpty(e.Alias, string(e.ID))
	}
	_, short, _ := e.ID.Split()
	return "claude attach " + short
}

// socketOp answers a program that speaks the control protocol of onlybash's sockets to a peer socket: one JSON request
// with an "op" for one JSON reply. Its send_message tool does. A message becomes a line for the router: line; answer is
// what the program gets once that is on its way. line nil: only the answer. Lines without an op, those of Claude Code,
// come back as they are, with no answer, and get none (see forwardHandler).
func (d *Daemon) socketOp(dest string, in []byte) (line, answer []byte) {
	var q struct {
		Op      string `json:"op"`
		Type    string `json:"type"`
		From    string `json:"from"`
		ReplyTo string `json:"reply_to"`
		Message string `json:"message"`
		Wait    bool   `json:"wait"`
	}
	if json.Unmarshal(in, &q) != nil || q.Op == "" || q.Type != "" {
		return in, nil
	}
	say := func(v map[string]any) []byte {
		_, failed := v["error"]
		v["ok"] = !failed
		b, _ := json.Marshal(v)
		return append(b, '\n')
	}
	to, ok := d.resolve(dest)
	e, found := d.Registry.Get(entity.ID(to))
	if !ok || !found {
		return nil, say(map[string]any{"error": "no such session"})
	}
	switch q.Op {
	case "ping":
		return nil, say(map[string]any{"session_id": string(e.ID)})
	case "status":
		state := "idle"
		if e.Status == entity.StatusBusy {
			state = "busy"
		}
		return nil, say(map[string]any{"session_id": string(e.ID), "state": state, "title": firstNonEmpty(e.Alias, e.Name)})
	case "send":
	default:
		return nil, say(map[string]any{"error": "unknown op " + q.Op + ": RSAP's sockets take ping, status and send"})
	}
	if q.Wait {
		return nil, say(map[string]any{"error": "RSAP cannot wait for an answer here: it arrives as a message of its own"})
	}
	if strings.TrimSpace(q.Message) == "" {
		return nil, say(map[string]any{"error": "message is empty"})
	}
	from := q.ReplyTo
	if !strings.HasPrefix(strings.TrimPrefix(from, "uds:"), "/") {
		from = filepath.Join(d.cfg.Home, "cli.sock") // nothing listens there
	}
	id := wire.NewMsgID()
	return messageLine(id, "uds:"+strings.TrimPrefix(from, "uds:"), firstNonEmpty(q.From, "a program on this machine"), q.Message),
		say(map[string]any{"session_id": string(e.ID), "status": "queued", "msg_id": id})
}
