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
//
// People, and models, paste that line into a shell, and most of it was sent by another machine: what is not a plain name
// or address does not get into it. "": there is no safe command.
func (d *Daemon) attachThere(e entity.Entity) string {
	_, short, ok := e.ID.Split()
	if !ok || !entity.ValidMachine(e.Machine) {
		return ""
	}
	if d.guests != nil {
		if h, ok := d.guests.table.Get(e.Machine); ok { // it has no rsap of its own to ask
			if t, err := h.Target(); err == nil && e.With() == "" {
				return sshLine(t, "claude attach "+short)
			}
		}
	}
	addr := ""
	if d.Mesh != nil {
		addr = d.Mesh.AddrOf(e.Machine)
	}
	name := e.Alias
	if entity.ValidAlias(name) != nil {
		name = string(e.ID)
	}
	return sshLine(sshTargetOf(e.Machine, addr), "rsap attach "+name)
}

// sshTargetOf is where to log in for a machine of the mesh: the host of the address it advertises, and its name when that
// is none.
func sshTargetOf(machine, addr string) sshconn.Target {
	if sshconn.Is(addr) {
		if t, err := sshconn.Parse(addr); err == nil {
			return t
		}
	} else if h, _, err := net.SplitHostPort(addr); err == nil && sshconn.ValidHost(h) && !net.ParseIP(h).IsUnspecified() {
		return sshconn.Target{Host: h}
	}
	return sshconn.Target{Host: machine}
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
	line := d.attachThere(e)
	if line == "" {
		return opErr("wrong_machine", "%s runs on another machine: attach to it there", addr)
	}
	return opErr("wrong_machine", "%s, a session of %s, runs on %s. With a login there, this opens it in your terminal:\n  %s", addr, agent.Title(e.With()), e.Machine, line)
}
