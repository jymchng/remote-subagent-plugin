package hook

import (
	"context"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
)

// Control answers the v1 "prompt commands" that a RemoteClaudeSession (or LocalClaudeSession) Agent
// call can carry instead of a task (parity with rsap/local.py dispatch):
//
//	/machines                      CPU, RAM and disk of each machine
//	/list                          machines and their sessions
//	@[REMOTE]machine/id /kill      stop that session
//	@alias /kill                   the same, by alias
//	@alias /result                 what the session answered last, and whether it still works (PRD-24)
//	/wait [any] [SECONDS] a b      wait until all of these sessions, or any, are done, and show their answers
//
// A prompt that is none of these is a task and goes to the Spawner as usual. The daemon
// implements Control; the hook only recognises the syntax and formats the reply.
type Control interface {
	Machines(ctx context.Context) string
	List(ctx context.Context) string
	// Stop stops the background session addressed by addr (an entity ID, "[REMOTE]machine/id" or an
	// alias) and returns the text to show. Unknown or foreground sessions are an error text, not a Go error.
	Stop(ctx context.Context, addr string) string
	// Result returns the last answer of the session at addr.
	Result(ctx context.Context, addr string) string
	// Wait waits up to wait for all of the sessions, or for one of them, and returns their answers.
	Wait(ctx context.Context, addrs []string, anyOne bool, wait time.Duration) string
}

// DefaultWaitFor is how long "/wait a b" waits when it names no time.
const DefaultWaitFor = 10 * time.Minute

// controlRe matches "@<target> /kill": target is "[REMOTE]machine/id", "[LOCAL]machine/id", "machine/id" or an alias.
var controlRe = lazyre.New(`^@\s*((?:\[(?:REMOTE|LOCAL)\]\s*)?[A-Za-z0-9_./-]+)\s+/(kill|result)\s*$`)

// waitRe matches "/wait [any] [SECONDS|DURATION] <target>...".
var waitRe = lazyre.New(`^/wait((?:[ \t]+[@A-Za-z0-9_./\[\]-]+)+)$`)

// controlReply returns (reply, true) when prompt is a control command.
func (h *Handler) controlReply(ctx context.Context, kind Kind, prompt string) (string, bool) {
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
	if m := controlRe.FindStringSubmatch(p); m != nil {
		addr := strings.TrimSpace(m[1])
		if m[2] == "result" {
			return deny(controlText(kind, h.Control.Result(ctx, addr))), true
		}
		return deny(controlText(kind, h.Control.Stop(ctx, addr))), true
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
	return notice(kind) + "\n\n" + strings.TrimRight(body, "\n")
}
