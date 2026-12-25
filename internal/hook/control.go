package hook

import (
	"context"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// Control answers the v1 "prompt commands" that a RemoteClaudeSession (or LocalClaudeSession) Agent
// call can carry instead of a task (parity with rsap/local.py dispatch):
//
//	/machines                      CPU, RAM and disk of each machine
//	/list                          machines and their sessions
//	@[REMOTE]machine/id /kill      stop that session
//	@alias /kill                   the same, by alias
//	@alias /result                 what the session answered last, and whether it still works (PRD-24)
//	@alias /peek                   what the session is doing now (PRD-27)
//	@alias /fetch                  its work, as a branch of the repository the caller is in (PRD-25)
//	@alias /move <machine|auto>    move the session to another machine
//	@group:name /kill|/result      the same for every session of a group (PRD-30); /wait takes @group:name too
//	/wait [any] [SECONDS] a b      wait until all of these sessions, or any, are done, and show their answers
//
// A prompt that is none of these is a task and goes to the Spawner as usual. The daemon
// implements Control; the hook only recognises the syntax and formats the reply.
type Control interface {
	Machines(ctx context.Context) string
	List(ctx context.Context) string
	// Stop stops the background session addressed by addr (an entity ID, "[REMOTE]machine/id" or an
	// alias) and returns the text to show. Unknown or foreground sessions are an error text, not a Go error.
	// caller is the session that asks, "" when the daemon does not know it: a group is stopped only for the one that started it.
	Stop(ctx context.Context, addr string, caller entity.ID) string
	// Result returns the last answer of the session at addr.
	Result(ctx context.Context, addr string) string
	// Peek says what the session at addr is doing.
	Peek(ctx context.Context, addr string) string
	// Fetch brings the work of the session at addr into the repository that cwd is in.
	Fetch(ctx context.Context, addr, cwd string) string
	// Move moves the session at addr to machine.
	Move(ctx context.Context, addr, machine string) string
	// Wait waits up to wait for all of the sessions, or for one of them, and returns their answers.
	Wait(ctx context.Context, addrs []string, anyOne bool, wait time.Duration) string
}

// DefaultWaitFor is how long "/wait a b" waits when it names no time.
const DefaultWaitFor = 10 * time.Minute

// controlRe matches "@<target> /kill": target is "[REMOTE]machine/id", "[LOCAL]machine/id", "machine/id" or an alias, or
// without the "@" the path of a socket.
var controlRe = lazyre.New(`^(?:@\s*((?:\[(?:REMOTE|LOCAL)\]\s*|group:)?[A-Za-z0-9_./-]+)|@?((?:uds:)?~?/\S*\.sock))\s+/(kill|result|peek|fetch|move)(?:\s+([a-z0-9][a-z0-9-]*))?\s*$`)

// waitRe matches "/wait [any] [SECONDS|DURATION] <target>...".
var waitRe = lazyre.New(`^/wait((?:[ \t]+(?:(?:@group:)?[@A-Za-z0-9_./\[\]-]+|(?:uds:)?~?/\S*\.sock))+)$`)

// controlReply returns (reply, true) when prompt is a control command.
func (h *Handler) controlReply(ctx context.Context, kind Kind, prompt, cwd string, caller entity.ID) (string, bool) {
	if h.Control == nil {
		return "", false
	}
	p := strings.TrimSpace(prompt)
	switch p {
	case "/machines":
		return deny(controlText(kind, h.Control.Machines(ctx))), true
	case "/list":
		return deny(controlText(kind, h.Control.List(ctx))), true
	}
	if m := controlRe.FindStringSubmatch(p); m != nil && (m[3] == "move") == (m[4] != "") {
		addr := strings.TrimSpace(m[1]) + m[2]
		switch m[3] {
		case "result":
			return deny(controlText(kind, h.Control.Result(ctx, addr))), true
		case "peek":
			return deny(controlText(kind, h.Control.Peek(ctx, addr))), true
		case "fetch":
			return deny(controlText(kind, h.Control.Fetch(ctx, addr, cwd))), true
		case "move":
			return deny(controlText(kind, h.Control.Move(ctx, addr, m[4]))), true
		}
		return deny(controlText(kind, h.Control.Stop(ctx, addr, caller))), true
	}
	if m := waitRe.FindStringSubmatch(p); m != nil {
		args, anyOne, wait := strings.Fields(m[1]), false, DefaultWaitFor
		if len(args) > 1 && args[0] == "any" {
			anyOne, args = true, args[1:]
		}
		if len(args) > 1 {
			if d, err := parseWait(args[0]); err == nil {
				wait, args = d, args[1:]
			}
		}
		return deny(controlText(kind, h.Control.Wait(ctx, args, anyOne, wait))), true
	}
	return "", false
}

// controlText is a control reply: the same [DO NOT BE ALARMED] notice as a spawn reply, since it
// too arrives as a denied tool call.
func controlText(kind Kind, body string) string {
	return notice(kind, "") + "\n\n" + strings.TrimRight(body, "\n")
}
