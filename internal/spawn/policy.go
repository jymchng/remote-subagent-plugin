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
	seen      fileMark // the transcript when it was last read

	status     string // of the session's file when it was statusAt
	statusFile string
	statusAt   fileMark
}

// fileMark tells whether a file has changed.
type fileMark struct {
	info os.FileInfo
	at   time.Time // when it was looked at, before the file was read
}

// settled is how old a change must be before a file that looks the same is taken to be the same: some filesystems keep
// times to two seconds, and "busy" and "idle" are equally long.
const settled = 3 * time.Second

func (m fileMark) same(now fileMark) bool {
	return m.info != nil && now.info != nil && os.SameFile(m.info, now.info) && m.info.Size() == now.info.Size() &&
		m.info.ModTime().Equal(now.info.ModTime()) && m.at.Sub(m.info.ModTime()) > settled
}

func markOf(path string) fileMark {
	m := fileMark{at: time.Now()}
	m.info, _ = os.Stat(path)
	return m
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
		f.sessionID, f.tl, f.seen = e.SessionID, s.newTailer(e.SessionID), fileMark{}
		f.statusAt = fileMark{}
	}
	at := markOf(f.tl.path)
	if !f.seen.same(at) {
		f.tl.poll()
		at = fileMark{at: at.at}
		if at.info, _ = os.Stat(f.tl.path); at.info != nil && at.info.Size() != f.tl.off {
			at.at = time.Time{} // it has grown since: read it again next time
		}
		f.seen = at
	}
	a.Turns = f.tl.st.turns
	if at.info != nil {
		a.Last = at.info.ModTime()
	}
	a.Running = e.Status != entity.StatusStopped && e.Status != entity.StatusOrphaned
	if !a.Running {
		return a, true
	}
	a.AtRest = f.rest(e, a)
	return a, true
}

func (f *Follower) rest(e entity.Entity, a Activity) bool {
	switch status := f.sessionStatus(e); {
	case status == "busy" || status == "waiting":
		return false
	case !f.tl.open && a.Turns > 0 && a.Turns >= f.s.expected(f.id):
		return true
	default:
		return status == "idle" && !a.Last.IsZero() && time.Since(a.Last) > interrupted
	}
}

// sessionStatus does not read a file again that has not changed.
func (f *Follower) sessionStatus(e entity.Entity) string {
	file := f.s.sessionFile(e.PID)
	at := markOf(file)
	if f.statusFile == file && f.statusAt.same(at) {
		return f.status
	}
	f.statusFile, f.statusAt = file, at
	st, own := f.s.readStatus(e)
	if !own {
		f.statusAt = fileMark{} // it came from another file
	}
	f.status = st
	return st
}

func (s *Spawner) sessionFile(pid int) string {
	return filepath.Join(s.cfg.ClaudeHome, "sessions", strconv.Itoa(pid)+".json")
}

// sessionStatus is what the session says of itself, "" when that is not known.
func (s *Spawner) sessionStatus(e entity.Entity) string {
	st, _ := s.readStatus(e)
	return st
}

// readStatus also tells whether it is from the file of the process that the registry knows.
func (s *Spawner) readStatus(e entity.Entity) (status string, own bool) {
	var sf sessionFile
	b, err := os.ReadFile(s.sessionFile(e.PID))
	if err != nil || json.Unmarshal(b, &sf) != nil || sf.SessionID != e.SessionID { // the registry has an old PID
		sf, _ = s.findBySession(e.SessionID)
		return sf.Status, false
	}
	return sf.Status, true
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

func (s *Spawner) startClosing(id entity.ID) (decide func(stops bool), end func()) {
	c := &closing{decided: make(chan struct{})}
	s.wkMu.Lock()
	defer s.wkMu.Unlock()
	if s.closing == nil {
		s.closing = map[entity.ID]*closing{}
	}
	s.closing[id] = c
	var once sync.Once
	decide = func(stops bool) { once.Do(func() { c.stops = stops; close(c.decided) }) }
	return decide, func() {
		decide(false)
		s.wkMu.Lock()
		defer s.wkMu.Unlock()
		if s.closing[id] == c {
			delete(s.closing, id)
		}
	}
}

// Closing reports whether the session is being stopped by a policy. A message must then go
// to Wake. While that is not decided it waits, a fraction of a second.
func (s *Spawner) Closing(ctx context.Context, id entity.ID) bool {
	s.wkMu.Lock()
	c := s.closing[id]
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
	decide, end := s.startClosing(id)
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
