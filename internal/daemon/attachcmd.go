package daemon

import (
	"fmt"
	"net"
	"strings"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/sshconn"
)

// attachThere is the command that opens a session of another machine in this terminal. The mesh does not carry the
// terminal itself: in Claude Code's attach one key leads to all sessions of that user, and to answering their questions
// for permission. That takes a login there, not membership in the mesh (prds/27-session-inspection.md, "As built").
func (d *Daemon) attachThere(e entity.Entity) string {
	_, short, _ := e.ID.Split()
	if d.guests != nil {
		if h, ok := d.guests.table.Get(e.Machine); ok { // it has no rsap of its own to ask
			if t, err := h.Target(); err == nil && e.With() == "" {
				return sshLine(t, "claude attach "+short)
			}
		}
	}
	t := sshconn.Target{Host: e.Machine}
	if d.Mesh != nil {
		switch addr := d.Mesh.AddrOf(e.Machine); {
		case sshconn.Is(addr):
			if x, err := sshconn.Parse(addr); err == nil {
				t = x
			}
		default:
			if h, _, err := net.SplitHostPort(addr); err == nil && h != "" && !net.ParseIP(h).IsUnspecified() {
				t.Host = h
			}
		}
	}
	return sshLine(t, "rsap attach "+firstNonEmpty(e.Alias, string(e.ID)))
}

func sshLine(t sshconn.Target, command string) string {
	var b strings.Builder
	b.WriteString("ssh -t ")
	if t.Port != 0 {
		fmt.Fprintf(&b, "-p %d ", t.Port)
	}
	if t.User != "" {
		b.WriteString(t.User + "@")
	}
	// A login shell has the PATH that the user's profile sets.
	b.WriteString(t.Host + ` '$SHELL -lc "` + command + `"'`)
	return b.String()
}

func (d *Daemon) attachElsewhere(addr string, e entity.Entity) OpError {
	if e.Role != entity.RoleBG {
		return opErr("foreground_session", "%s is open in a terminal of %s already", e.ID, e.Machine)
	}
	return opErr("wrong_machine", "%s, a session of %s, runs on %s. With a login there, this opens it in your terminal:\n  %s", addr, agent.Title(e.With()), e.Machine, d.attachThere(e))
}
