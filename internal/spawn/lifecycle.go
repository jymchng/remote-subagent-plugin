package spawn

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// --- turn tracking (P11-R5) ------------------------------------------------------------

// track follows a session's transcript until it has finished `expected` turns, then marks
// the entity idle. It replaces any earlier tracker for the same entity.
func (s *Spawner) track(id entity.ID, sessionID string, expected int) {
	ctx, cancel := context.WithCancel(s.ctx)
	s.trMu.Lock()
	if old := s.trackers[id]; old != nil {
		old()
	}
	s.trackers[id] = cancel
	if s.expect == nil {
		s.expect = map[entity.ID]int{}
	}
	s.expect[id] = expected
	s.trMu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		tl := s.newTailer(sessionID)
		tick := time.NewTicker(s.cfg.PollInterval)
		defer tick.Stop()
		for {
			if tl.poll().turns >= expected {
				s.markIdle(id)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
}

func (s *Spawner) cancelTrack(id entity.ID) {
	s.trMu.Lock()
	if c := s.trackers[id]; c != nil {
		c()
		delete(s.trackers, id)
		delete(s.expect, id)
	}
	s.trMu.Unlock()
}

// expected is the number of turns the session has finished once it is done with what it was last started for.
func (s *Spawner) expected(id entity.ID) int {
	s.trMu.Lock()
	defer s.trMu.Unlock()
	return s.expect[id]
}

// markIdle reports a finished turn to the registry, unless the session was stopped meanwhile.
func (s *Spawner) markIdle(id entity.ID) {
	_ = s.reg.Update(id, func(e *entity.Entity) {
		if e.Status == entity.StatusBusy || e.Status == entity.StatusStarting {
			e.Status = entity.StatusIdle
		}
	})
}

// --- Stop (P11-R8) ---------------------------------------------------------------------

func (s *Spawner) lookup(id entity.ID) (entity.Entity, string, error) {
	e, ok := s.reg.Get(id)
	if !ok {
		return entity.Entity{}, "", newErr(CodeUnknownSession, "no session %s", id)
	}
	_, short, ok := id.Split()
	if !ok {
		return entity.Entity{}, "", newErr(CodeBadRequest, "bad id %q", id)
	}
	return *e, short, nil
}

// Stop runs `claude stop <id>` and waits until the process is gone. The entity stays in
// the registry as stopped, so a later Wake can resume it.
func (s *Spawner) Stop(ctx context.Context, id entity.ID) (err error) {
	defer func() {
		if s.cfg.Audit == nil {
			return
		}
		a := s.actor(ctx, "")
		ev := audit.Event{Op: audit.OpStop, Machine: s.cfg.Machine, ActorMachine: a.Machine, ActorEntity: a.Entity, Target: string(id)}
		if e, ok := s.reg.Get(id); ok {
			ev.Alias = e.Alias
		}
		if err != nil {
			ev.Result, ev.Code, ev.Detail = audit.ResultRefused, string(CodeOf(err)), firstLine(err.Error())
		}
		_ = s.cfg.Audit.Record(ev)
	}()
	e, short, err := s.lookup(id)
	if err != nil {
		return err
	}
	if e.With() != "" {
		o := s.other(id)
		if o == nil {
			return newErr(CodeUnknownSession, "%s has no record of the session %s", s.cfg.Machine, id)
		}
		if err := s.stopOther(ctx, o); err != nil {
			return err
		}
	} else if err := s.stopAndWait(ctx, e, short); err != nil {
		return err
	}
	s.cancelTrack(id)
	_ = s.reg.Update(id, func(x *entity.Entity) { x.Status = entity.StatusStopped })
	if s.cfg.OnStop != nil {
		s.cfg.OnStop(id)
	}
	return nil
}

// stopAndWait is `claude stop <short>`, then poll kill -0 until the pid is gone (up to
// StopTimeout). `claude stop` returns before the process has exited (AGENTS.md), and a
// resume before that point would start a copy.
func (s *Spawner) stopAndWait(ctx context.Context, e entity.Entity, short string) error {
	pid := s.currentPID(e)
	_, runErr := s.run(ctx, "", "stop", short)
	s.agents.invalidate()
	if pid == 0 {
		if runErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return wrapErr(CodeResumeFailed, runErr, "claude stop %s: %v", short, runErr)
		}
		// The pid is unknown, so there is nothing to poll: give the process a moment.
		return sleepCtx(ctx, s.cfg.StopSettle)
	}
	deadline := time.Now().Add(s.cfg.StopTimeout)
	for pidAlive(pid) {
		if runErr != nil && !pidAlive(pid) {
			break
		}
		if time.Now().After(deadline) {
			if runErr != nil {
				return wrapErr(CodeResumeFailed, runErr, "claude stop %s failed and pid %d is still running: %v", short, pid, runErr)
			}
			return newErr(CodeResumeFailed, "pid %d of session %s still running %s after claude stop",
				pid, short, s.cfg.StopTimeout)
		}
		if err := sleepCtx(ctx, 20*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

// currentPID is the pid of the live process of e, 0 if none is known to be alive. The
// session file is fresher than the registry, which may hold the pid from before a resume.
func (s *Spawner) currentPID(e entity.Entity) int {
	if e.SessionID != "" {
		if sf, ok := s.findBySession(e.SessionID); ok && pidAlive(sf.PID) {
			return sf.PID
		}
	}
	if pidAlive(e.PID) {
		return e.PID
	}
	return 0
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// --- Wake (P11-R7) ---------------------------------------------------------------------

// wakeState is one destination's queue. At most one flight runs per destination; lines
// that arrive while it runs, or within WakeCoalesce of its start, share one resume.
type wakeState struct {
	mu      sync.Mutex
	pending []wakeItem
	running bool
}

type wakeItem struct {
	lines [][]byte
	done  chan error // buffered, receives exactly one result
}

// Wake delivers lines to a session that cannot take a socket write. It stops the session if
// it is running, waits for the pid to be gone, then runs
// `claude --bg --resume <full-uuid> "<msg>"` with no other flags. The lines of every Wake
// call that is waiting at that moment are merged, in arrival order, into one resume prompt.
// This satisfies router.Waker.
//
// A cancelled ctx stops the caller waiting; lines already queued are still delivered.
func (s *Spawner) Wake(ctx context.Context, id entity.ID, lines [][]byte) error {
	if len(lines) == 0 {
		return nil
	}
	if s.ctx.Err() != nil {
		return newErr(CodeClosed, "spawner is closed")
	}
	if _, _, err := s.lookup(id); err != nil {
		return err
	}
	cp := make([][]byte, len(lines))
	for i, l := range lines {
		cp[i] = append([]byte(nil), l...)
	}
	item := wakeItem{lines: cp, done: make(chan error, 1)}

	s.wkMu.Lock()
	ws := s.wakes[id]
	if ws == nil {
		ws = &wakeState{}
		s.wakes[id] = ws
	}
	s.wkMu.Unlock()

	ws.mu.Lock()
	ws.pending = append(ws.pending, item)
	start := !ws.running
	ws.running = true
	ws.mu.Unlock()
	if start {
		s.wg.Add(1)
		go s.wakeLoop(id, ws)
	}

	select {
	case err := <-item.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Spawner) wakeLoop(id entity.ID, ws *wakeState) {
	defer s.wg.Done()
	for {
		// Let callers that are racing to enqueue join this flight.
		s.coalescePause(ws)
		ws.mu.Lock()
		batch := ws.pending
		ws.pending = nil
		if len(batch) == 0 {
			ws.running = false
			ws.mu.Unlock()
			return
		}
		ws.mu.Unlock()

		var all [][]byte
		for _, it := range batch {
			all = append(all, it.lines...)
		}
		ctx, cancel := context.WithTimeout(s.ctx, s.cfg.WakeTimeout)
		err := s.deliver(ctx, id, all)
		cancel()
		for _, it := range batch {
			it.done <- err
		}
	}
}

func (s *Spawner) coalescePause(ws *wakeState) {
	if s.cfg.wakeReady == nil {
		select {
		case <-time.After(s.cfg.WakeCoalesce):
		case <-s.ctx.Done():
		}
		return
	}
	for s.ctx.Err() == nil {
		ws.mu.Lock()
		n := 0
		for _, it := range ws.pending {
			n += len(it.lines)
		}
		ws.mu.Unlock()
		if s.cfg.wakeReady(n) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// deliver is one stop, wait, resume cycle.
func (s *Spawner) deliver(ctx context.Context, id entity.ID, lines [][]byte) error {
	unlock, err := s.lockSession(ctx, id)
	if err != nil {
		return wrapErr(CodeResumeFailed, err, "session %s is being moved", id)
	}
	defer unlock()
	e, short, err := s.lookup(id)
	if err != nil {
		return err
	}
	if to := e.MovedTo(); to != "" {
		return newErr(CodeMoved, "session %s has moved: it is %s now", id, to)
	}
	if e.SessionID == "" {
		return newErr(CodeResumeFailed, "session %s has no known session id", id)
	}
	if e.With() != "" {
		if o := s.other(id); o != nil {
			return s.wakeOther(ctx, o, lines)
		}
		return newErr(CodeResumeFailed, "%s has no record of the session %s", s.cfg.Machine, id)
	}
	if err := s.checkClaude(ctx); err != nil {
		return err
	}
	before := s.snapshotTranscript(e.SessionID).turns

	// Only a running session needs stopping. Resuming a running one makes a copy.
	if s.currentPID(e) != 0 {
		if err := s.stopAndWait(ctx, e, short); err != nil {
			return err
		}
		if s.currentPID(e) != 0 {
			return newErr(CodeResumeFailed, "session %s is still running after claude stop", id)
		}
	} else {
		room, err := s.room(ctx, id)
		if err != nil {
			return err
		}
		defer room.Done()
	}
	s.cancelTrack(id)

	out, runErr := s.run(ctx, "", appendPrompt([]string{"--bg", "--resume", e.SessionID}, resumePrompt(lines))...)
	s.agents.invalidate()
	if m := copyRe.FindStringSubmatch(out); m != nil {
		// claude started a copy instead of waking the session: remove it.
		for _, verb := range []string{"stop", "rm"} {
			_, _ = s.run(context.Background(), "", verb, m[1])
		}
		return newErr(CodeResumeFailed, "claude started a copy of %s instead of resuming it (copy %s removed)", id, m[1])
	}
	if runErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return wrapErr(CodeResumeFailed, runErr, "claude --bg --resume %s: %v", short, strings.TrimSpace(out))
	}

	_ = s.reg.Update(id, func(x *entity.Entity) { x.Status = entity.StatusBusy })
	s.refreshProcess(ctx, id, e.SessionID, e.PID)
	s.track(id, e.SessionID, before+1)
	return nil
}

// refreshProcess records the pid and socket of the resumed process once its session file
// appears. A pid that never shows up is not an error.
func (s *Spawner) refreshProcess(ctx context.Context, id entity.ID, sessionID string, oldPID int) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.FileGrace)
	defer cancel()
	for {
		if sf, ok := s.findBySession(sessionID); ok && sf.PID != oldPID && pidAlive(sf.PID) {
			_ = s.reg.Update(id, func(x *entity.Entity) { x.PID, x.Socket = sf.PID, sf.Socket })
			return
		}
		if sleepCtx(ctx, s.cfg.PollInterval) != nil {
			return
		}
	}
}

// resumePrompt joins the lines into the text the woken session reads. A line that is a
// cross-session message frame ({"message":{"content":...}}) contributes its content, which
// already carries the <cross-session-message from=...> envelope; anything else is passed
// through as it is.
func resumePrompt(lines [][]byte) string {
	parts := make([]string, 0, len(lines))
	for _, l := range lines {
		parts = append(parts, lineText(l))
	}
	return strings.Join(parts, "\n\n")
}

func lineText(l []byte) string {
	var f struct {
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(l, &f) == nil && len(f.Message.Content) > 0 {
		if txt := assistantText(f.Message.Content); txt != "" {
			return txt
		}
	}
	return strings.TrimRight(string(l), "\r\n")
}

// --- Reconcile (P11-R9) ----------------------------------------------------------------

// Duplicate is a display name that more than one session carries. Reported, never killed.
type Duplicate struct {
	Name string
	IDs  []entity.ID
}

// Report is what Reconcile found.
type Report struct {
	Adopted    []entity.ID // sessions named [LOCAL]/[REMOTE] that the registry did not have
	Updated    []entity.ID // known sessions whose pid, socket or status was refreshed
	Orphaned   []entity.ID // known sessions that claude no longer lists
	Duplicates []Duplicate
}

// movedTTL is how long the old address of a session that has moved leads to the new one.
const movedTTL = 90 * 24 * time.Hour

type candidate struct {
	short, sessionID, name, cwd string
	label                       entity.Label
	alias                       string
	startedAt                   int64
	sf                          *sessionFile
	row                         *agentEntry
}

// Reconcile rebuilds the spawn table after a daemon restart: every session named
// "[LOCAL] x" or "[REMOTE] x", found in <ClaudeHome>/sessions or in `claude agents`, is
// re-adopted. Entities this machine already holds are refreshed. It never stops anything.
func (s *Spawner) Reconcile(ctx context.Context) (Report, error) {
	var rep Report
	s.loadOthers()
	cands := map[string]*candidate{} // by sessionId

	for _, sf := range s.scanSessions() {
		sf := sf
		if c := newCandidate(sf.SessionID, sf.Name, sf.Cwd, 0); c != nil {
			c.sf = &sf
			cands[sf.SessionID] = c
		}
	}
	rows, aerr := s.agents.get(ctx)
	if aerr == nil {
		for i := range rows {
			r := rows[i]
			if r.SessionID == "" {
				continue
			}
			c := cands[r.SessionID]
			if c == nil {
				if c = newCandidate(r.SessionID, r.Name, r.Cwd, r.StartedAt); c == nil {
					continue
				}
				cands[r.SessionID] = c
			}
			c.row = &r
			if c.startedAt == 0 {
				c.startedAt = r.StartedAt
			}
		}
	} else if ctx.Err() != nil {
		return rep, ctx.Err()
	}

	list := make([]*candidate, 0, len(cands))
	for _, c := range cands {
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].startedAt != list[j].startedAt {
			return list[i].startedAt < list[j].startedAt
		}
		return list[i].sessionID < list[j].sessionID
	})

	byName := map[string][]entity.ID{}
	seen := map[entity.ID]bool{}
	for _, c := range list {
		id, err := entity.MakeID(s.cfg.Machine, c.short)
		if err != nil {
			continue
		}
		seen[id] = true
		byName[c.name] = append(byName[c.name], id)

		st := statusOf(c)
		if cur, ok := s.reg.Get(id); ok {
			if cur.MovedTo() != "" {
				continue // `claude rm` has not worked: the session lives elsewhere all the same
			}
			e := *cur
			e.SessionID = c.sessionID
			if c.sf != nil {
				e.PID, e.Socket = c.sf.PID, c.sf.Socket
			}
			if st != entity.StatusIdle || e.Status == entity.StatusStopped {
				e.Status = st
			} else if e.Status != entity.StatusBusy {
				e.Status = st
			}
			if err := s.reg.Put(e); err == nil {
				rep.Updated = append(rep.Updated, id)
			}
			continue
		}
		e := entity.Entity{ID: id, Machine: s.cfg.Machine, Role: entity.RoleBG, Label: c.label,
			SessionID: c.sessionID, Cwd: c.cwd, Name: c.name, Status: st}
		if c.sf != nil {
			e.PID, e.Socket = c.sf.PID, c.sf.Socket
		}
		if entity.ValidAlias(c.alias) == nil {
			s.aliasMu.Lock()
			e.Alias = c.alias
			err := s.reg.Put(e)
			if err == registry.ErrAliasTaken {
				e.Alias = "" // a duplicate name: adopt it, but the alias stays with the first
				err = s.reg.Put(e)
			}
			s.aliasMu.Unlock()
			if err != nil {
				continue
			}
		} else if err := s.reg.Put(e); err != nil {
			continue
		}
		rep.Adopted = append(rep.Adopted, id)
	}

	// Entities of ours that claude no longer lists. Only judged when `claude agents` answered.
	if aerr == nil {
		for _, e := range s.reg.Snapshot().All() {
			if _, group := e.GroupBody(); group {
				continue // the registry tidies those (registry.SweepGroups)
			}
			if e.Machine == s.cfg.Machine && e.MovedTo() != "" && time.Since(time.UnixMilli(e.UpdatedAt)) > movedTTL {
				_ = s.reg.Remove(e.ID)
				continue
			}
			if e.Machine != s.cfg.Machine || e.Role != entity.RoleBG || e.Label == entity.LabelNone || seen[e.ID] || e.With() != "" && s.other(e.ID) != nil {
				continue
			}
			if e.Status != entity.StatusOrphaned {
				_ = s.reg.SetStatus(e.ID, entity.StatusOrphaned)
			}
			rep.Orphaned = append(rep.Orphaned, e.ID)
		}
	}

	names := make([]string, 0, len(byName))
	for n, ids := range byName {
		if len(ids) > 1 {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		rep.Duplicates = append(rep.Duplicates, Duplicate{Name: n, IDs: byName[n]})
	}
	return rep, nil
}

func newCandidate(sessionID, name, cwd string, startedAt int64) *candidate {
	var l entity.Label
	var rest string
	switch {
	case strings.HasPrefix(name, "[LOCAL]"):
		l, rest = entity.LabelLocal, strings.TrimPrefix(name, "[LOCAL]")
	case strings.HasPrefix(name, "[REMOTE]"):
		l, rest = entity.LabelRemote, strings.TrimPrefix(name, "[REMOTE]")
	default:
		return nil
	}
	if len(sessionID) < 8 {
		return nil
	}
	return &candidate{short: sessionID[:8], sessionID: sessionID, name: name, cwd: cwd, label: l,
		alias: strings.TrimSpace(rest), startedAt: startedAt}
}

// statusOf: a live process is busy or idle (its session file says which), anything else is
// stopped. `claude agents` gives no pid for background sessions, so the session file is the
// evidence of life.
func statusOf(c *candidate) entity.Status {
	if c.sf != nil && pidAlive(c.sf.PID) {
		if c.sf.Status == "busy" {
			return entity.StatusBusy
		}
		return entity.StatusIdle
	}
	if c.row != nil && c.row.PID > 0 && pidAlive(c.row.PID) {
		if c.row.Status == "busy" {
			return entity.StatusBusy
		}
		return entity.StatusIdle
	}
	return entity.StatusStopped
}
