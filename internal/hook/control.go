package hook

import (
	"context"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"strings"
)

// Control answers the v1 "prompt commands" that a RemoteClaudeSession (or LocalClaudeSession) Agent
// call can carry instead of a task (parity with rsap/local.py dispatch):
//
//	/machines                      CPU, RAM and disk of each machine
//	/list                          machines and their sessions
//	@[REMOTE]machine/id /kill      stop that session
//	@alias /kill                   the same, by alias
//
// A prompt that is none of these is a task and goes to the Spawner as usual. The daemon
// implements Control; the hook only recognises the syntax and formats the reply.
type Control interface {
	Machines(ctx context.Context) string
	List(ctx context.Context) string
	// Stop stops the background session addressed by addr (an entity ID, "[REMOTE]machine/id" or an
	// alias) and returns the text to show. Unknown or foreground sessions are an error text, not a Go error.
	Stop(ctx context.Context, addr string) string
}

// controlRe matches "@<target> /kill": target is "[REMOTE]machine/id", "[LOCAL]machine/id", "machine/id" or an alias.
var controlRe = lazyre.New(`^@\s*((?:\[(?:REMOTE|LOCAL)\]\s*)?[A-Za-z0-9_./-]+)\s+/kill\s*$`)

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
		return deny(controlText(kind, h.Control.Stop(ctx, strings.TrimSpace(m[1])))), true
	}
	return "", false
}

// controlText is a control reply: the same [DO NOT BE ALARMED] notice as a spawn reply, since it
// too arrives as a denied tool call.
func controlText(kind Kind, body string) string {
	return notice(kind) + "\n\n" + strings.TrimRight(body, "\n")
}
