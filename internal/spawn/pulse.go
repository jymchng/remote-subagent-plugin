package spawn

import (
	"fmt"
	"os"
	"strings"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// Pulse tells whether a session makes progress in its turn (PRD-27 R6). It is not safe for concurrent use.
type Pulse struct {
	s       *Spawner
	id      entity.ID
	session string
	path    string
}

// Pulse returns the Pulse of a session of this machine.
func (s *Spawner) Pulse(id entity.ID) *Pulse { return &Pulse{s: s, id: id} }

// Look is cheap: it reads what the session says of itself and looks at the size of its transcript. mark is another one
// whenever the session has written something. working: it seems to be in a turn, and does not wait for a person. ok
// false: that cannot be told now.
func (p *Pulse) Look() (mark string, working, ok bool) {
	e, _, err := p.s.lookup(p.id)
	if err != nil {
		return "", false, false
	}
	if e.With() != "" {
		o := p.s.other(p.id)
		if o == nil || !o.mu.TryLock() { // held while the agent is asked something
			return "", false, false
		}
		defer o.mu.Unlock()
		if o.hung {
			return "", false, false
		}
		var b strings.Builder
		fmt.Fprint(&b, len(o.turns))
		if n := len(o.turns); n > 0 {
			t := o.turns[n-1]
			fmt.Fprint(&b, " ", t.Done, len(t.Text), len(t.Tools))
			for _, x := range t.Tools {
				b.WriteString(" " + x.Result)
			}
		}
		return b.String(), o.busy() && o.st.Dialog == "", true
	}
	switch p.s.sessionStatus(e) {
	case "idle", "waiting":
		return "", false, true
	}
	if p.path == "" || p.session != e.SessionID {
		p.path, p.session = p.s.Transcript(e.SessionID), e.SessionID
	}
	st, err := os.Stat(p.path)
	if err != nil {
		p.path = ""
		return "none", true, true // it has not begun to write
	}
	return fmt.Sprint(st.Size(), " ", st.ModTime().UnixNano()), true, true
}

// Turn is the number of the turn the session is in, 0 when it is in none or has no process. It may read the transcript.
func (p *Pulse) Turn() int {
	e, _, err := p.s.lookup(p.id)
	if err != nil || !p.s.Alive(p.id) {
		return 0
	}
	if e.With() != "" {
		o := p.s.other(p.id)
		if o == nil {
			return 0
		}
		o.mu.Lock()
		defer o.mu.Unlock()
		return finished(o.turns) + 1
	}
	if st, open, _ := p.s.tail(e.SessionID); open || st.turns < p.s.expected(p.id) {
		return st.turns + 1
	}
	return 0
}
