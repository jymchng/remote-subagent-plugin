package daemon

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// Sessions that seem stuck (PRD-27 R6): in the middle of a turn, not waiting for a person, and without a new record for
// inspect.stuck_after. A long command looks the same, so this only says so, in `rsap ls` and once per turn to the
// parent. It never stops anything (D35).
//
// The time is that of the monotonic clock, which stands still while the machine sleeps, and it counts from when this
// daemon first saw the session like that: a restart of the daemon makes the notice late, never wrong.

// stuckEvery bounds how often the sessions are looked at. Tests shorten it.
var stuckEvery = 30 * time.Second

type stucks struct {
	d    *Daemon
	mono func() time.Duration // tests replace it

	mu   sync.Mutex
	recs map[entity.ID]*stuckRec
}

type stuckRec struct {
	pulse *spawn.Pulse
	mark  string
	since time.Duration // mono, when mark was first seen; 0: not in a turn
	turn  int           // not 0: it is stuck in this turn
}

func newStucks(d *Daemon) *stucks {
	return &stucks{d: d, mono: func() time.Duration { return time.Since(processStart) }, recs: map[entity.ID]*stuckRec{}}
}

func (s *stucks) run(ctx context.Context) {
	select {
	case <-s.d.settled: // after a restart, the state of the sessions is known only now
	case <-ctx.Done():
		return
	}
	for ctx.Err() == nil {
		after := s.d.settingSpan("inspect.stuck_after")
		s.look(after)
		every := stuckEvery
		if after > 0 {
			every = min(every, max(after/10, 100*time.Millisecond))
		}
		_ = sleep(ctx, every)
	}
}

// look looks at every session once. after 0: nothing is stuck.
func (s *stucks) look(after time.Duration) {
	seen := map[entity.ID]bool{}
	if after > 0 {
		for _, e := range s.d.Registry.Snapshot().All() {
			if e.Machine == s.d.cfg.Machine && e.Role == entity.RoleBG && e.Spawned() && running(e) {
				seen[e.ID] = true
				s.one(*e, after)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.recs {
		if !seen[id] {
			delete(s.recs, id)
		}
	}
}

func (s *stucks) one(e entity.Entity, after time.Duration) {
	s.mu.Lock()
	r := s.recs[e.ID]
	if r == nil {
		r = &stuckRec{pulse: s.d.Spawner.Pulse(e.ID)}
		s.recs[e.ID] = r
	}
	s.mu.Unlock()
	mark, working, ok := r.pulse.Look() // only this goroutine uses it
	if !ok {
		return
	}
	now := s.mono()
	s.mu.Lock()
	if !working || r.since == 0 || mark != r.mark {
		r.mark, r.since, r.turn = mark, now, 0
		if !working {
			r.since = 0
		}
	}
	due := r.since > 0 && now-r.since >= after && r.turn == 0
	quiet := now - r.since
	s.mu.Unlock()
	if !due {
		return
	}
	turn := r.pulse.Turn()
	if turn == 0 {
		return // between turns, whatever it says of itself, or its process is gone
	}
	s.mu.Lock()
	r.turn = turn
	s.mu.Unlock()
	s.d.log.Info("a session has written nothing for a while in the middle of a turn", "id", e.ID, "turn", turn, "quiet", quiet.Round(time.Second))
	if s.d.life.toldStuck(e.ID, turn) {
		s.d.goRun(func() { s.tell(e, turn, quiet) })
	}
}

// quiet is for how long a stuck session has written nothing. 0: it is not stuck.
func (s *stucks) quiet(id entity.ID) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.recs[id]; r != nil && r.turn > 0 {
		return s.mono() - r.since
	}
	return 0
}

func (s *stucks) ids() (l []entity.ID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, r := range s.recs {
		if r.turn > 0 {
			l = append(l, id)
		}
	}
	return l
}

// toldStuck notes that the parent hears of this turn now. false: it has already, or it does not want to.
func (l *life) toldStuck(id entity.ID, turn int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.recs[id]
	if r == nil { // started by an rsap that kept no records
		r = &lifeRec{From: l.read().wall.UnixMilli()}
		l.recs[id] = r
	}
	if r.Quiet || r.Told == turn {
		return false
	}
	r.Told = turn
	l.save()
	return true
}

// tell gives the parent what it needs to judge for itself.
func (s *stucks) tell(e entity.Entity, turn int, quiet time.Duration) {
	if e.Parent == "" {
		return
	}
	parent := s.d.nowID(e.Parent)
	if p, ok := s.d.Registry.Get(parent); !ok || !running(p) {
		return // a session that is stopped is not woken for this
	}
	name := firstNonEmpty(e.Alias, string(e.ID))
	p, err := s.d.Spawner.Peek(e.ID)
	if err == nil && p.State != spawn.TurnWorking {
		return // it has got on, or asks something, which the notice about that says
	}
	text := fmt.Sprintf("[RSAP] %s (%s), a session you started, is still in turn %d and has written nothing for %s. ", name, e.ID, turn, entity.Span(quiet.Round(time.Second)))
	if n := len(p.Tools); n > 0 && p.Tools[n-1].Result == "running" {
		text += "Its last tool call has not returned: " + p.Tools[n-1].Name + " " + p.Tools[n-1].Input
		if p.ToolSince != nil {
			text += ", since " + p.ToolSince.UTC().Format("15:04:05 UTC")
		}
		text += ". A long command, such as a build or a test run, looks just like this and may be healthy: do not stop the session for this notice alone."
	} else {
		text += "No tool call is open, so it waits for its model or hangs. It may still go on by itself."
	}
	text += fmt.Sprintf(" Nothing was stopped, and you will not hear of this turn's silence again. `@%s /peek` and `@%s /log` show what it is doing.", name, name)
	s.d.notify.send(s.d.ctx, e.ID, parent, name, "uds:"+s.d.Peers.SocketFor(e), text)
}
