package spawn

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// What the lifecycle policies (PRD-26, daemon/policy.go) need of the spawner: what a session is doing, a stop that is
// called off when the session gets work at the last moment, and forgetting a session for good.

// CodeMachineFull: this machine runs as many sessions as session.max_running allows.
const CodeMachineFull Code = "machine_full"

// Activity is what a session is doing.
type Activity struct {
	Running bool
	AtRest  bool // its last turn has ended and no other is due. A session that waits for a permission is not at rest.
	Turns   int  // finished ones
	Last    time.Time
}

// Follower reads the activity of one session again and again, and each time only what is new in its transcript.
type Follower struct {
	s         *Spawner
	id        entity.ID
	sessionID string
	tl        *tailer
}

// Follow returns a Follower. It is not safe for concurrent use.
func (s *Spawner) Follow(id entity.ID) *Follower { return &Follower{s: s, id: id} }

// interrupted is how long a session must have been quiet, and idle by its own account, before a turn that never ended
// counts as over: its user broke it off.
const interrupted = time.Minute

// Look reports false when it cannot tell now.
func (f *Follower) Look() (a Activity, ok bool) {
	s := f.s
	e, _, err := s.lookup(f.id)
	if err != nil {
		return a, false
	}
	if e.With() != "" {
		o := s.other(f.id)
		if o == nil || !o.mu.TryLock() { // the lock is held while the agent is asked something, which can take long
			return a, false
		}
		defer o.mu.Unlock()
		return o.activity(e), !o.hung
	}
	if f.tl == nil || f.sessionID != e.SessionID {
		f.sessionID, f.tl = e.SessionID, s.newTailer(e.SessionID)
	}
	a.Turns = f.tl.poll().turns
	if st, err := os.Stat(f.tl.path); err == nil {
		a.Last = st.ModTime()
	}
	a.Running = e.Status != entity.StatusStopped && e.Status != entity.StatusOrphaned
	if !a.Running {
		return a, true
	}
	a.AtRest = f.rest(e, a)
	return a, true
}

func (f *Follower) rest(e entity.Entity, a Activity) bool {
	switch status := f.s.sessionStatus(e); {
	case status == "busy" || status == "waiting":
		return false
	case !f.tl.open && a.Turns > 0 && a.Turns >= f.s.expected(f.id):
		return true
	default:
		return status == "idle" && !a.Last.IsZero() && time.Since(a.Last) > interrupted
	}
}

// sessionStatus is what the session says of itself, "" when that is not known.
func (s *Spawner) sessionStatus(e entity.Entity) string {
	var sf sessionFile
	b, err := os.ReadFile(filepath.Join(s.cfg.ClaudeHome, "sessions", strconv.Itoa(e.PID)+".json"))
	if err != nil || json.Unmarshal(b, &sf) != nil || sf.SessionID != e.SessionID { // the registry has an old PID
		sf, _ = s.findBySession(e.SessionID)
	}
	return sf.Status
}

// activity: o.mu is held.
func (o *other) activity(e entity.Entity) Activity {
	n := finished(o.turns)
	return Activity{Running: !o.stopped, Turns: n, Last: time.UnixMilli(e.UpdatedAt),
		AtRest: !o.stopped && !o.read.IsZero() && !o.busy() && o.st.Dialog == "" && n > 0 && len(o.turns) == n}
}

// quietTime is how long messages already wait before the last look at a session that is to be stopped: one that was
// written to its socket just before shows by then.
const quietTime = 300 * time.Millisecond

// closing is a session that is about to be stopped. Only this process knows of it: the registry, and so everybody who
// waits for the session, counts it, or hears of it from another machine, says stopped only when its process has gone.
type closing struct {
	decided chan struct{} // closed when it is certain whether it is stopped
	stops   bool          // read it after decided
}

func (s *Spawner) startClosing(socket string) (decide func(stops bool), end func()) {
	c := &closing{decided: make(chan struct{})}
	s.wkMu.Lock()
	defer s.wkMu.Unlock()
	if s.closing == nil {
		s.closing = map[string]*closing{}
	}
	s.closing[socket] = c
	var once sync.Once
	decide = func(stops bool) { once.Do(func() { c.stops = stops; close(c.decided) }) }
	return decide, func() {
		decide(false)
		s.wkMu.Lock()
		defer s.wkMu.Unlock()
		if s.closing[socket] == c {
			delete(s.closing, socket)
		}
	}
}

// Closing reports whether the session with this messaging socket is being stopped by a policy. A message must then go
// to Wake. While that is not decided it waits, a fraction of a second.
func (s *Spawner) Closing(ctx context.Context, socket string) bool {
	s.wkMu.Lock()
	c := s.closing[socket]
	s.wkMu.Unlock()
	if c == nil {
		return false
	}
	select {
	case <-c.decided:
		return c.stops
	case <-ctx.Done():
		return true
	}
}

// StopIf stops a session for the reason why, which goes into the audit trail. With still, only if that holds for what
// the session does at the last moment. A message that arrives meanwhile waits, and then wakes the session. Unlike Stop
// it tells nobody (Config.OnStop). It reports whether the session was stopped.
func (s *Spawner) StopIf(ctx context.Context, id entity.ID, why string, still func(Activity) bool) (stopped bool, err error) {
	unlock, err := s.lockSession(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()
	e, short, err := s.lookup(id)
	if err != nil {
		return false, err
	}
	if e.Status == entity.StatusStopped || e.Status == entity.StatusOrphaned {
		return false, nil
	}
	defer func() {
		if !stopped && err == nil {
			return
		}
		ev := audit.Event{Op: audit.OpStop, Machine: s.cfg.Machine, ActorMachine: s.cfg.Machine, Target: string(id), Alias: e.Alias, Detail: "policy: " + why}
		if err != nil {
			ev.Result, ev.Code, ev.Detail = audit.ResultRefused, string(CodeOf(err)), ev.Detail+": "+firstLine(err.Error())
		}
		_ = s.cfg.Audit.Record(ev)
	}()
	if e.With() != "" {
		o := s.other(id)
		if o == nil {
			return false, newErr(CodeUnknownSession, "%s has no record of the session %s", s.cfg.Machine, id)
		}
		return s.stopOtherIf(ctx, o, still)
	}
	decide, end := s.startClosing(e.Socket)
	defer end()
	if still != nil {
		f := s.Follow(id)
		if a, ok := f.Look(); !ok || !still(a) {
			return false, nil
		}
		_ = sleepCtx(ctx, quietTime)
		if a, ok := f.Look(); !ok || !still(a) {
			return false, nil
		}
	}
	decide(true)
	if err := s.stopAndWait(ctx, e, short); err != nil {
		return false, err
	}
	s.cancelTrack(id)
	_ = s.reg.Update(id, func(x *entity.Entity) { x.Status, x.Socket, x.PID = entity.StatusStopped, "", 0 })
	return true, nil
}

// Alive reports whether the session has a process, whatever the registry says.
func (s *Spawner) Alive(id entity.ID) bool {
	e, _, err := s.lookup(id)
	if err != nil {
		return false
	}
	if o := s.other(id); o != nil {
		o.mu.Lock()
		defer o.mu.Unlock()
		return !o.stopped
	}
	return s.currentPID(e) != 0
}

// Drop takes a stopped session out of the registry, and deletes what RSAP itself kept about one of another agent. The
// agent's own record of the conversation stays. Hold it first, and Forget it, or Claude Code's list brings it back.
func (s *Spawner) Drop(id entity.ID) error {
	s.cancelTrack(id)
	if err := s.reg.Remove(id); err != nil {
		return err
	}
	s.others.mu.Lock()
	o := s.others.byID[id]
	delete(s.others.byID, id)
	s.others.mu.Unlock()
	if o == nil || o.found {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return os.RemoveAll(o.s.Dir)
}

// Room is a place among the sessions this machine may run. The spawner calls Is as soon as the session has an ID, and
// Done when the registry has it or it has failed.
type Room interface {
	Is(entity.ID)
	Done()
}

type anyRoom struct{}

func (anyRoom) Is(entity.ID) {}
func (anyRoom) Done()        {}

// room asks for a place for a session that is about to run. id is "" for a new one.
func (s *Spawner) room(ctx context.Context, id entity.ID) (Room, error) {
	if s.cfg.MakeRoom == nil {
		return anyRoom{}, nil
	}
	return s.cfg.MakeRoom(ctx, id)
}
