package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
)

// more are the tools for coding agents that have no RSAP plugin (PRD-37). Claude Code does the same with its Agent and
// SendMessage tools.
func (e Env) more() []Tool {
	names := []string{agent.Claude}
	for _, i := range agent.Infos {
		names = append(names, i.Name)
	}
	enum, _ := json.Marshal(names)
	return []Tool{
		{Name: "session_send", Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": false},
			Description: "Send a message to a session, or answer one. It arrives as a message of its own, and so does any answer: do not wait for it here.",
			Schema:      schema("to message", `"to":{"type":"string","description":"the address a message came from (uds:...), or an alias, ID or @group:<name>"}`, `"message":{"type":"string"}`),
			Run:         run(e.send)},
		{Name: "session_spawn", Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": false},
			Description: "Start a background session of a coding agent on this or another machine. It cannot see this conversation: put all it needs in the prompt. It keeps running; session_wait and session_result give its answers.",
			Schema: schema("prompt", `"prompt":{"type":"string","description":"the full task"}`,
				`"machine":{"type":"string","description":"default this one; a name from mesh_machines, or auto"}`,
				`"with":{"type":"string","enum":`+string(enum)+`,"description":"the coding agent, default claude"}`,
				`"name":{"type":"string","description":"alias: lowercase letters, digits, - and _"}`,
				`"model":{"type":"string"}`, `"mode":{"type":"string","description":"permission mode, such as plan or auto"}`,
				`"cwd":{"type":"string","description":"directory on that machine, absolute"}`,
				`"repo":{"type":"string","description":"give it a copy of this Git repository of yours; . is the current one"}`,
				`"worktree":{"type":"string","description":"give it a Git worktree of cwd made from this branch or commit"}`,
				`"allow_spawn":{"type":"integer","minimum":0,"description":"levels of sessions it may start itself, default 0"}`,
				`"timeout":{"type":"string","description":"stop it this long after its start, e.g. 2h; default never"}`,
				`"idle_stop":{"type":"string","description":"stop it when it has had no work for this long, e.g. 30m; a message wakes it; default never"}`,
				`"max_turns":{"type":"integer","minimum":1,"description":"stop it for good after this many turns; default no limit"}`,
				`"count":{"type":"integer","minimum":1,"description":"start this many, with the same prompt"}`,
				`"each":{"type":"array","items":{"type":"string"},"minItems":1,"description":"start one per item; {item} and {index} in the prompt stand for it"}`,
				`"group":{"type":"string","description":"name of the group to put them in; default with several: name"}`,
				`"spread":{"type":"string","enum":["machine"],"description":"with several and machine auto: spread them evenly over the machines"}`,
				fmt.Sprintf(`"seconds":{"type":"number","minimum":0,"maximum":%d,"description":"wait this long for its first answer, default 20"}`, maxWait)),
			Run: run(e.spawn)},
	}
}

func (e Env) send(ctx context.Context, a struct {
	To      string `json:"to"`
	Message string `json:"message"`
}) (string, any, error) {
	if strings.TrimSpace(a.Message) == "" {
		return "", nil, errors.New("[bad_request] the message is empty")
	}
	req := map[string]any{"op": "send", "to": a.To, "text": a.Message}
	note := ""
	if e.Caller() == "" {
		note = " It has no sender address, because RSAP did not start this session: the answer cannot reach you. Read it with session_result."
	} else {
		me, err := e.me(ctx)
		if err != nil {
			return "", nil, err
		}
		req["caller_id"] = me
	}
	var r daemon.SendReply
	if err := e.Ask(ctx, req, &r, 2*time.Minute); err != nil {
		return "", nil, err
	}
	switch r.Result {
	case "delivered", "queued", "accepted", "waiting":
		return fmt.Sprintf("%s (msg_id %s).%s", r.Result, r.MsgID, note), r, nil
	}
	return "", nil, fmt.Errorf("[%s] not sent: %s", r.Result, strings.TrimSpace(r.Error+" "+r.Detail))
}

func (e Env) spawn(ctx context.Context, a struct {
	Prompt     string   `json:"prompt"`
	Machine    string   `json:"machine"`
	With       string   `json:"with"`
	Name       string   `json:"name"`
	Model      string   `json:"model"`
	Mode       string   `json:"mode"`
	Cwd        string   `json:"cwd"`
	Repo       string   `json:"repo"`
	Worktree   string   `json:"worktree"`
	AllowSpawn int      `json:"allow_spawn"`
	Timeout    string   `json:"timeout"`
	IdleStop   string   `json:"idle_stop"`
	MaxTurns   int      `json:"max_turns"`
	Count      int      `json:"count"`
	Each       []string `json:"each"`
	Group      string   `json:"group"`
	Spread     string   `json:"spread"`
	Seconds    *float64 `json:"seconds"`
}) (string, any, error) {
	secs := 20.0
	if a.Seconds != nil {
		secs = min(max(*a.Seconds, 0), maxWait)
	}
	req := map[string]any{"op": "spawn", "prompt": a.Prompt, "alias": a.Name, "model": a.Model, "mode": a.Mode, "with": a.With,
		"cwd": a.Cwd, "repo": a.Repo, "worktree": a.Worktree, "allow_spawn": a.AllowSpawn, "wait": secs}
	if a.Timeout != "" {
		req["timeout"] = a.Timeout
	}
	if a.IdleStop != "" {
		req["idle_stop"] = a.IdleStop
	}
	if a.MaxTurns != 0 {
		req["max_turns"] = strconv.Itoa(a.MaxTurns)
	}
	fan := hook.Fan{Count: a.Count, Each: a.Each, Group: a.Group, Spread: a.Spread}
	if fan.Many() || fan.Group != "" || fan.Spread != "" {
		req["fan"] = fan
	}
	if a.Machine != "" {
		req["remote"], req["machine"] = true, a.Machine
	}
	if e.Caller() != "" { // without it, the session is like one a person starts with `rsap spawn`
		me, err := e.me(ctx)
		if err != nil {
			return "", nil, err
		}
		req["caller_id"] = me
	}
	var r daemon.SpawnReply
	if err := e.Ask(ctx, req, &r, time.Duration(secs*float64(time.Second))+4*time.Minute+time.Duration(max(a.Count, len(a.Each)))*20*time.Second); err != nil {
		return "", nil, err
	}
	if len(r.Sessions) > 0 {
		text, started := fanText(r)
		if started == 0 {
			return "", nil, fmt.Errorf("[%s] %s", r.Code, text)
		}
		return text, r, nil
	}
	if !r.OK {
		return "", nil, fmt.Errorf("[%s] %s. No session was started", r.Code, r.Error)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Started [%s] %s on %s, id %s, address %s.\n", r.Label, r.Alias, r.Machine, r.ID, r.Address)
	if r.Branch != "" {
		fmt.Fprintf(&b, "It works on the branch %s in %s.\n", r.Branch, r.Cwd)
	}
	if r.Group != "" {
		fmt.Fprintf(&b, "It is in the group %s: %s.\n", r.Group, r.GroupAddress)
	}
	if r.Note != "" {
		b.WriteString(r.Note + "\n")
	}
	if r.FirstReply != "" {
		b.WriteString("Its first answer:\n" + cut(r.FirstReply))
	} else {
		fmt.Fprintf(&b, "No answer yet: it is still working. session_wait with sessions [%q] waits for it.", r.Alias)
	}
	return b.String(), r, nil
}

// fanText lists the sessions of a fan-out (PRD-30), with those that did not start.
func fanText(r daemon.SpawnReply) (text string, started int) {
	var b strings.Builder
	for _, s := range r.Sessions {
		if s.OK {
			started++
		}
	}
	if started == 0 {
		b.WriteString("no session was started:\n")
	} else {
		fmt.Fprintf(&b, "Started %d of %d sessions, in the group %s: %s. session_wait with sessions [\"@group:%s\"] waits for all.\n", started, len(r.Sessions), r.Group, r.GroupAddress, r.Group)
	}
	for _, s := range r.Sessions {
		if !s.OK {
			fmt.Fprintf(&b, "%s: not started: [%s] %s\n", s.Alias, s.Code, s.Error)
			continue
		}
		fmt.Fprintf(&b, "%s on %s, id %s, address %s\n", s.Alias, s.Machine, s.ID, s.Address)
		if s.Branch != "" {
			fmt.Fprintf(&b, "  on the branch %s in %s\n", s.Branch, s.Cwd)
		}
		if s.Note != "" {
			fmt.Fprintf(&b, "  %s\n", s.Note)
		}
		if s.FirstReply != "" {
			b.WriteString("Its first answer:\n" + cut(s.FirstReply) + "\n")
		}
	}
	return b.String(), started
}
