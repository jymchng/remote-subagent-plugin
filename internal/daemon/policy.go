package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/router"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// Session policies (PRD-26): what ends a session without anybody asking. The machine that has the session keeps its
// policy, in RSAP_HOME/policies.json, and one loop with one timer sees to all of them. Everything is off unless a flag
// or a setting asks for it (D35).
//
// Times are wall-clock times, because they must survive a restart of the daemon. When the clock is set, they are moved
// along, so nothing ends early or late. When the machine has slept, a time limit has gone on running, as it says, but
// the sleep is not idle time: messages that waited for the machine get their chance first. See life.shift.

// Codes of messages that are refused. A message cannot wake a session that has used up what it was given.
const (
	codeTurnsUsed = "turn_budget_exhausted"
	codeTimeUp    = "time_limit_reached"
)

// lifeRec is what is kept of one session.
type lifeRec struct {
	entity.Policy
	From  int64  `json:"from,omitempty"`  // ms: Timeout counts from here
	Base  int    `json:"base,omitempty"`  // MaxTurns counts from this turn
	Turns int    `json:"turns,omitempty"` // finished ones, as last seen
	Idle  int64  `json:"idle,omitempty"`  // ms: at rest since then, 0: it is not
	Quiet bool   `json:"quiet,omitempty"` // --notify off
	Dir   string `json:"dir,omitempty"`   // the directory that RSAP made for it (gc.go)
	Keep  bool   `json:"keep,omitempty"`  // and that stays (rsap stop --keep-workdir)

	// End is why the session is being stopped, and Code the limit's code, from just before the stop until its parent has
	// been told. After a crash in between, resume tells it.
	End  string `json:"end,omitempty"`
	Code string `json:"code,omitempty"`

	touched  int64 // ms: a message was handed to it
	stopping bool
	retry    int64 // ms: not before, after a stop that failed
}

// limit is one reason to stop a session. A new policy, such as a budget of tokens, is one more entry of limits.
type limit struct {
	due func(r *lifeRec, now int64) bool
	why func(r *lifeRec) string // for the parent and the audit trail: "idle 2h"
	// code: messages are refused with it from then on, because says. "": a message wakes the session again, and the
	// session is stopped only while it is at rest.
	code string
	says func(r *lifeRec) string
}

var limits = []limit{
	{
		due:  func(r *lifeRec, now int64) bool { return r.Timeout > 0 && now >= r.From+r.Timeout.Milliseconds() },
		why:  func(r *lifeRec) string { return "time limit " + entity.Span(r.Timeout) },
		code: codeTimeUp,
		says: func(r *lifeRec) string {
			return "its time limit of " + entity.Span(r.Timeout) + " is over; `rsap policy set <session> --timeout 1h` gives it another hour"
		},
	},
	{
		due:  func(r *lifeRec, _ int64) bool { return r.MaxTurns > 0 && r.Turns-r.Base >= r.MaxTurns },
		why:  func(r *lifeRec) string { return "turn budget " + strconv.Itoa(r.MaxTurns) },
		code: codeTurnsUsed,
		says: func(r *lifeRec) string {
			return fmt.Sprintf("it has used its %d turn(s); `rsap policy set <session> --max-turns 5` gives it five more", r.MaxTurns)
		},
	},
	{
		due: func(r *lifeRec, now int64) bool {
			return r.IdleStop > 0 && r.Idle > 0 && now >= max(r.Idle, r.touched)+r.IdleStop.Milliseconds()
		},
		why: func(r *lifeRec) string { return "idle " + entity.Span(r.IdleStop) },
	},
}

// reading is one look at the clocks. boot goes on while the machine sleeps, mono does not.
type reading struct {
	wall       time.Time
	mono, boot time.Duration
	hasBoot    bool
}

func readClocks() reading {
	r := reading{wall: time.Now().Round(0), mono: time.Since(processStart)}
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		if f, _, ok := strings.Cut(string(b), " "); ok {
			if s, err := strconv.ParseFloat(f, 64); err == nil {
				r.boot, r.hasBoot = time.Duration(s*float64(time.Second)), true
			}
		}
	}
	return r
}

var processStart = time.Now()

// jump is the least difference between the clocks that counts as more than imprecision.
const jump = 5 * time.Second

// life holds the policies of this machine's sessions.
type life struct {
	d    *Daemon
	path string
	read func() reading // tests replace it
	kick chan struct{}  // looks again now

	mu   sync.Mutex
	recs map[entity.ID]*lifeRec
	// gated is what before reads. It is replaced, never changed.
	gated atomic.Pointer[map[entity.ID]struct{}]
	// made are the directories under the work root that RSAP itself has made (gc.go), fresh those whose session is still
	// to start.
	made, fresh map[string]bool
	lastGC      int64
	last        reading

	fmu    sync.Mutex
	follow map[entity.ID]*spawn.Follower

	roomMu chan struct{} // one at a time looks for room
	coming map[*room]entity.ID
}

type lifeFile struct {
	Sessions map[entity.ID]*lifeRec `json:"sessions"`
	Made     map[string]bool        `json:"made,omitempty"`
	LastGC   int64                  `json:"last_gc,omitempty"`
}

func newLife(d *Daemon) *life {
	l := &life{d: d, path: filepath.Join(d.cfg.Home, "policies.json"), read: readClocks, kick: make(chan struct{}, 1),
		recs: map[entity.ID]*lifeRec{}, made: map[string]bool{}, fresh: map[string]bool{}, follow: map[entity.ID]*spawn.Follower{},
		roomMu: make(chan struct{}, 1), coming: map[*room]entity.ID{}}
	l.gate()
	return l
}

func (l *life) now() int64 { return l.read().wall.UnixMilli() }

func (l *life) load() {
	b, err := os.ReadFile(l.path)
	if err != nil {
		return
	}
	var f lifeFile
	if err := json.Unmarshal(b, &f); err != nil {
		l.d.log.Warn("ignoring an unreadable policies.json: sessions have no time limits or idle stops until they are set again", "err", err)
		_ = os.Rename(l.path, l.path+".bad")
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, r := range f.Sessions {
		if r != nil {
			l.recs[id] = r
		}
	}
	l.gate()
	maps.Copy(l.made, f.Made)
	l.lastGC = f.LastGC
}

func (l *life) save() { // with mu held
	l.gate()
	b, _ := json.Marshal(lifeFile{l.recs, l.made, l.lastGC})
	tmp := l.path + ".tmp"
	err := os.WriteFile(tmp, b, 0o600)
	if err == nil {
		err = os.Rename(tmp, l.path)
	}
	if err != nil {
		l.d.log.Warn("cannot save policies.json", "err", err)
	}
}

func (l *life) wakeUp() {
	select {
	case l.kick <- struct{}{}:
	default:
	}
}

func (d *Daemon) settingSpan(name string) time.Duration {
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()
	return d.settings.Duration(name)
}

// began is the spawner's OnStart: a new session, whose first turn has just begun.
func (l *life) began(id entity.ID, req spawn.Request) {
	p := req.Policy
	if p.Timeout == 0 {
		p.Timeout = l.d.settingSpan("session.default_timeout")
	}
	if p.IdleStop == 0 {
		p.IdleStop = l.d.settingSpan("session.default_idle_stop")
	}
	l.add(id, lifeRec{Policy: p}, req.Cwd, req.OwnDir)
}

// add keeps r for a session in the directory cwd. own: RSAP chose that directory.
func (l *life) add(id entity.ID, r lifeRec, cwd string, own bool) {
	r.Timeout, r.MaxTurns = max(r.Timeout, 0), max(r.MaxTurns, 0)
	if r.From == 0 {
		r.From = l.now()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r.Dir = l.claim(cwd, own)
	l.recs[id] = &r
	l.save()
	l.wakeUp()
}

// quiet: the parent does not want to hear of this session (--notify off).
func (l *life) quiet(id entity.ID) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r := l.recs[id]; r != nil && !r.Quiet {
		r.Quiet = true
		l.save()
	}
}

// take returns a copy of what is kept of a session, for a move.
func (l *life) take(id entity.ID) *lifeRec {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.recs[id]
	if r == nil {
		return nil
	}
	c := *r
	c.Dir, c.touched, c.stopping, c.retry, c.End, c.Code = "", 0, false, 0, "", ""
	return &c
}

func (l *life) forget(id entity.ID) {
	l.mu.Lock()
	if l.recs[id] != nil {
		delete(l.recs, id)
		l.save()
	}
	l.mu.Unlock()
	l.fmu.Lock()
	delete(l.follow, id)
	l.fmu.Unlock()
}

// --- the loop -----------------------------------------------------------------------------------

// lookEvery is how often sessions are looked at whose turns matter. Tests shorten it.
var lookEvery = 500 * time.Millisecond

const lifeIdle = time.Minute // the loop's longest sleep

func (l *life) run(ctx context.Context) {
	select {
	case <-l.d.settled: // after a restart, the state of the sessions is known only now
	case <-ctx.Done():
		return
	}
	l.ended()
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.kick:
		case <-t.C:
		}
		t.Reset(l.tick())
	}
}

// tick does what is due and returns how long there is nothing to do.
func (l *life) tick() time.Duration {
	l.shift()
	l.dailyGC()
	l.mu.Lock()
	ids := slices.Collect(maps.Keys(l.recs))
	l.mu.Unlock()
	next := lifeIdle
	for _, id := range ids {
		e, ok := l.d.Registry.Get(id)
		if !ok || e.MovedTo() != "" {
			l.forget(id)
			continue
		}
		if !running(e) {
			l.rest(id, false, -1)
			continue
		}
		l.mu.Lock()
		r := l.recs[id]
		look := r != nil && (r.IdleStop > 0 || r.MaxTurns > 0)
		l.mu.Unlock()
		if look {
			next = min(next, lookEvery)
			l.look(id)
		}
		if left := l.enforce(id); left > 0 {
			next = min(next, left)
		}
	}
	return next
}

func running(e *entity.Entity) bool {
	switch e.Status {
	case entity.StatusStarting, entity.StatusIdle, entity.StatusBusy:
		return true
	}
	return false
}

// look brings Turns and Idle up to date.
func (l *life) look(id entity.ID) {
	l.fmu.Lock()
	f := l.follow[id]
	if f == nil {
		f = l.d.Spawner.Follow(id)
		l.follow[id] = f
	}
	a, ok := f.Look()
	l.fmu.Unlock()
	if ok {
		l.rest(id, a.AtRest, a.Turns)
	}
}

// rest records what was seen. turns -1: not known.
func (l *life) rest(id entity.ID, atRest bool, turns int) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.recs[id]
	if r == nil {
		return
	}
	idle := r.Idle
	switch {
	case !atRest:
		idle = 0
	case idle == 0 || turns != r.Turns:
		idle = now
	}
	if turns < 0 {
		turns = r.Turns
	}
	if idle != r.Idle || turns != r.Turns {
		r.Idle, r.Turns = idle, turns
		l.save()
	}
}

// enforce starts the stop of a session that has reached a limit. left is the time to its next deadline, 0: there is none.
func (l *life) enforce(id entity.ID) (left time.Duration) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.recs[id]
	if r == nil || r.stopping {
		return 0
	}
	for _, m := range limits {
		if !m.due(r, now) {
			continue
		}
		if now < r.retry {
			return time.Duration(r.retry-now) * time.Millisecond
		}
		r.stopping, r.End, r.Code = true, m.why(r), m.code
		l.save()
		c := *r
		l.d.goRun(func() { l.stop(id, m, c) })
		return 0
	}
	if r.Timeout > 0 {
		left = max(time.Duration(r.From-now)*time.Millisecond+r.Timeout, time.Millisecond)
	}
	return left
}

const stopRetry = 10 * time.Second

func (l *life) stop(id entity.ID, m limit, was lifeRec) {
	ctx, cancel := context.WithTimeout(l.d.ctx, 3*time.Minute)
	defer cancel()
	var still func(spawn.Activity) bool
	if m.code == "" {
		still = func(a spawn.Activity) bool {
			l.mu.Lock()
			defer l.mu.Unlock()
			r := l.recs[id]
			return r != nil && a.AtRest && a.Turns == was.Turns && r.touched <= max(was.touched, was.Idle) && r.Policy == was.Policy
		}
	}
	stopped, err := l.d.Spawner.StopIf(ctx, id, m.why(&was), still)
	l.mu.Lock()
	if r := l.recs[id]; r != nil {
		r.stopping, r.retry = false, 0
		if err != nil || !stopped {
			r.retry = l.now() + stopRetry.Milliseconds()
			if l.d.ctx.Err() == nil { // else the next daemon finds out what has become of it
				r.End, r.Code = "", ""
				l.save()
			}
		}
	}
	l.mu.Unlock()
	if err != nil {
		if l.d.ctx.Err() == nil {
			l.d.log.Warn("cannot stop a session that has reached a limit; trying again", "id", id, "policy", m.why(&was), "err", err)
		}
		return
	}
	if stopped {
		l.d.log.Info("session stopped by its policy", "id", id, "policy", m.why(&was))
		l.stopped(id, m.why(&was), m.code)
	}
}

// ended is what stopped has to tell when the daemon ended before it could.
func (l *life) ended() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, r := range l.recs {
		if r.End == "" {
			continue
		}
		if e, ok := l.d.Registry.Get(id); ok && !running(e) {
			why, code := r.End, r.Code
			l.d.goRun(func() { l.stopped(id, why, code) })
		} else {
			r.End, r.Code = "", "" // it runs: what is due is due again
		}
	}
}

// stopped tells the parent (P26-R6). code: see limit.
func (l *life) stopped(id entity.ID, why, code string) {
	if l.tell(id, why, code) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if r := l.recs[id]; r != nil && r.End != "" && !r.stopping {
			r.End, r.Code = "", ""
			l.save()
		}
	}
}

// tell reports false when the daemon ended first.
func (l *life) tell(id entity.ID, why, code string) bool {
	e, ok := l.d.Registry.Get(id)
	if !ok {
		return true
	}
	name := firstNonEmpty(e.Alias, string(id))
	text := fmt.Sprintf("[RSAP] %s (%s) stopped: %s.", name, id, why)
	if code == "" {
		text += " Its conversation is kept, and a message wakes it. What it had only in memory, such as background shells and watchers, is gone."
	} else {
		l.d.notify.childless(id) // what its own sessions answer would only be refused
		text += fmt.Sprintf(" It takes no more messages (%s) until `rsap policy set %s` gives it more.", code, name)
		if r, err := l.d.Spawner.Result(l.d.ctx, id, 0, 0, 0); code == codeTimeUp && err == nil && r.State == spawn.TurnEnded {
			l.d.notify.forget(id) // this message says it
			text += " It was in the middle of a turn."
		}
	}
	l.mu.Lock()
	quiet := l.recs[id] != nil && l.recs[id].Quiet
	l.mu.Unlock()
	if e.Parent == "" || quiet {
		return true
	}
	parent := l.d.nowID(e.Parent)
	if p, ok := l.d.Registry.Get(parent); !ok || code == "" && !running(p) {
		return true // a session that is stopped itself is not woken to hear that another one rests
	}
	return l.d.notify.send(l.d.ctx, id, parent, name, "uds:"+l.d.Peers.SocketFor(*e), text)
}

// shift compares the clocks. The wall clock moves against the others when it is set, and when the machine sleeps.
func (l *life) shift() {
	r := l.read()
	l.mu.Lock()
	defer l.mu.Unlock()
	was := l.last
	l.last = r
	if was.wall.IsZero() {
		return
	}
	gap := r.wall.Sub(was.wall) - (r.mono - was.mono)
	if gap.Abs() < jump {
		return
	}
	slept := max(gap, 0)
	if r.hasBoot && was.hasBoot {
		if slept = (r.boot - was.boot) - (r.mono - was.mono); slept < jump {
			slept = 0
		}
	}
	set := gap - slept // how far the clock was set
	l.d.log.Info("the clock has jumped: session deadlines are adjusted", "slept", slept.Round(time.Second), "clock_set_by", set.Round(time.Second))
	for _, x := range l.recs {
		x.From += set.Milliseconds()
		if x.Idle > 0 {
			x.Idle += gap.Milliseconds()
		}
		if x.touched > 0 {
			x.touched += gap.Milliseconds()
		}
	}
	if l.lastGC > 0 {
		l.lastGC += set.Milliseconds()
	}
	l.save()
}

// --- messages to a session that has used up what it was given --------------------------------------

// refuse says why the session takes no messages, nil when it does.
func (l *life) refuse(id entity.ID) error {
	l.mu.Lock()
	r := l.recs[id]
	look := r != nil && r.MaxTurns > 0
	l.mu.Unlock()
	if look {
		l.look(id)
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if r = l.recs[id]; r == nil {
		return nil
	}
	for _, m := range limits {
		if m.code != "" && m.due(r, now) {
			return &codedErr{m.code, strings.ReplaceAll(m.says(r), "<session>", l.nameOf(id))}
		}
	}
	return nil
}

func (l *life) nameOf(id entity.ID) string {
	if e, ok := l.d.Registry.Get(id); ok && e.Alias != "" {
		return e.Alias
	}
	return string(id)
}

// touch: a message is on its way to the session, so it is not idle.
func (l *life) touch(id entity.ID) {
	now := l.now()
	l.mu.Lock()
	if r := l.recs[id]; r != nil {
		r.touched = now
	}
	l.mu.Unlock()
}

// Wake and before stand between the router and the sessions.

func (l *life) Wake(ctx context.Context, id entity.ID, lines [][]byte) error {
	if err := l.refuse(id); err != nil {
		return err
	}
	l.touch(id)
	defer l.wakeUp()
	return l.d.Spawner.Wake(ctx, id, lines)
}

// gate rebuilds the set of sessions that before has to look at: those with a policy, and those being stopped. l.mu is held.
func (l *life) gate() {
	m := map[entity.ID]struct{}{}
	for id, r := range l.recs {
		if r.Timeout > 0 || r.IdleStop > 0 || r.MaxTurns > 0 || r.End != "" {
			m[id] = struct{}{}
		}
	}
	l.gated.Store(&m)
}

// before is the router's Before. Hardly any session has a policy, and one without costs a lookup in a map that nobody
// changes, and no lock.
func (l *life) before(id entity.ID) error {
	if _, ok := (*l.gated.Load())[id]; !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if l.d.Spawner.Closing(ctx, id) {
		return fmt.Errorf("the session is being stopped: %w", syscall.ECONNREFUSED) // the router then wakes it
	}
	if err := l.refuse(id); err != nil {
		return err
	}
	l.touch(id)
	return nil
}

// refused turns the router's "unreachable" into the reason, for a session of this machine.
func (d *Daemon) refused(to, result string) (code, detail string, yes bool) {
	if result != string(router.Unreachable) || !strings.HasPrefix(to, d.cfg.Machine+"/") {
		return "", "", false
	}
	err := d.life.refuse(entity.ID(to))
	if err == nil {
		return "", "", false
	}
	return errCode(err), err.Error(), true
}

// refusedThere asks the machine of a session whether it takes messages. "": it does, or that is not known.
func (d *Daemon) refusedThere(ctx context.Context, e entity.Entity) (code, detail string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	w, err := wsPeer{d, e.Machine}.call(ctx, wsRequest{Op: wsPolicy, Session: e.ID}, 5*time.Second)
	if err != nil || len(w.Policies) != 1 {
		return "", ""
	}
	return w.Policies[0].Refuses, w.Policies[0].Reason
}

// --- how many sessions may run (P26-R4) -------------------------------------------------------------

// room is a place that a session which is about to run has been given.
type room struct{ l *life }

func (r *room) Is(id entity.ID) {
	r.l.mu.Lock()
	r.l.coming[r] = id
	r.l.mu.Unlock()
}

func (r *room) Done() {
	r.l.mu.Lock()
	delete(r.l.coming, r)
	r.l.mu.Unlock()
}

// makeRoom is the spawner's MakeRoom. At session.max_running it stops the session that has been idle longest, and
// without one it refuses. This is the one place that says machine_full.
func (l *life) makeRoom(ctx context.Context, id entity.ID) (spawn.Room, error) {
	select {
	case l.roomMu <- struct{}{}:
		defer func() { <-l.roomMu }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	limit := int(l.d.wsInt("session.max_running"))
	for limit > 0 {
		now := l.occupied(id)
		if len(now) < limit {
			break
		}
		if !l.evict(ctx, now, limit) {
			return nil, &spawn.Error{Code: spawn.CodeMachineFull, Msg: fmt.Sprintf(
				"%s runs %d session(s) already, as many as it may (session.max_running), and none of them is idle", l.d.cfg.Machine, len(now))}
		}
	}
	r := &room{l}
	r.Is(id)
	return r, nil
}

// occupied are the sessions that RSAP has started here and that run or are about to, without the one asked for.
func (l *life) occupied(but entity.ID) (out []entity.Entity) {
	coming := map[entity.ID]bool{}
	l.mu.Lock()
	for _, id := range l.coming {
		if id == "" { // it has no ID yet
			out = append(out, entity.Entity{})
		} else if id != but {
			coming[id] = true
		}
	}
	l.mu.Unlock()
	for _, e := range l.d.Registry.Snapshot().All() {
		if e.ID != but && e.Machine == l.d.cfg.Machine && e.Role == entity.RoleBG && e.Spawned() && (running(e) || coming[e.ID]) {
			out = append(out, *e)
			delete(coming, e.ID)
		}
	}
	for id := range coming { // known, but not registered yet
		out = append(out, entity.Entity{ID: id, Status: entity.StatusStarting})
	}
	return out
}

// ending is written down before a session is stopped to make room. With "" the stop was called off.
func (l *life) ending(id entity.ID, why string) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.recs[id]
	if r == nil && why != "" { // started by an rsap that kept no records
		r = &lifeRec{From: now}
		l.recs[id] = r
	}
	if r != nil && !r.stopping {
		r.End, r.Code = why, ""
		l.save()
	}
}

// free is how many sessions may still start here, with the idle ones that would be stopped for them; nil: any number.
func (l *life) free() *int {
	limit := int(l.d.wsInt("session.max_running"))
	if limit <= 0 {
		return nil
	}
	now := l.occupied("")
	n := max(limit-len(now)+len(l.idlers(now)), 0)
	return &n
}

type idler struct {
	id    entity.ID
	since int64
	turns int
}

// idlers are the sessions that may be stopped to make room, the one idle longest first.
func (l *life) idlers(from []entity.Entity) (idle []idler) {
	for _, e := range from {
		if e.ID == "" || !running(&e) {
			continue
		}
		a, ok := l.d.Spawner.Follow(e.ID).Look()
		if !ok || !a.AtRest {
			continue
		}
		since := a.Last.UnixMilli()
		l.mu.Lock()
		r := l.recs[e.ID]
		if r != nil && r.Idle > 0 {
			since = r.Idle
		}
		never := r != nil && r.IdleStop < 0 // --idle-stop 0: it holds something in memory
		l.mu.Unlock()
		if !never {
			idle = append(idle, idler{e.ID, since, a.Turns})
		}
	}
	slices.SortFunc(idle, func(a, b idler) int { return cmp.Or(cmp.Compare(a.since, b.since), cmp.Compare(a.id, b.id)) })
	return idle
}

func (l *life) evict(ctx context.Context, from []entity.Entity, limit int) bool {
	idle := l.idlers(from)
	why := fmt.Sprintf("idle, and its machine may run %d session(s) (session.max_running)", limit)
	for _, x := range idle {
		l.ending(x.id, why)
		stopped, err := l.d.Spawner.StopIf(ctx, x.id, why, func(a spawn.Activity) bool { return a.AtRest && a.Turns == x.turns })
		if err != nil {
			l.d.log.Warn("cannot stop an idle session to make room", "id", x.id, "err", err)
		}
		if stopped {
			l.d.log.Info("idle session stopped to make room", "id", x.id)
			l.d.goRun(func() { l.stopped(x.id, why, "") })
			return true
		}
		l.ending(x.id, "")
	}
	return false
}

// --- show and set -----------------------------------------------------------------------------------

// policyOrder changes a policy. Of Set, 0 means unchanged and entity.None none.
type policyOrder struct {
	Set  *entity.Policy `json:"set,omitempty"`
	Keep bool           `json:"keep,omitempty"` // the session's directory stays when it is cleaned up
}

// PolicyInfo is the policy of one session and how far it has come.
type PolicyInfo struct {
	ID          string     `json:"id"`
	Alias       string     `json:"alias,omitempty"`
	Status      string     `json:"status,omitempty"`
	Timeout     string     `json:"timeout,omitempty"` // "" = none
	TimeoutAt   *time.Time `json:"timeout_at,omitempty"`
	IdleStop    string     `json:"idle_stop,omitempty"` // "0": not even when the machine is full
	IdleSince   *time.Time `json:"idle_since,omitempty"`
	IdleStopAt  *time.Time `json:"idle_stop_at,omitempty"`
	MaxTurns    int        `json:"max_turns,omitempty"`
	TurnsLeft   *int       `json:"turns_left,omitempty"`
	Refuses     string     `json:"refuses,omitempty"` // the code with which messages to it are refused
	Reason      string     `json:"reason,omitempty"`
	KeepWorkdir bool       `json:"keep_workdir,omitempty"`
}

// PolicyReply answers "policy".
type PolicyReply struct {
	OpError
	PolicyInfo
}

func (l *life) info(e entity.Entity) PolicyInfo {
	out := PolicyInfo{ID: string(e.ID), Alias: e.Alias, Status: string(e.Status)}
	if err := l.refuse(e.ID); err != nil {
		out.Refuses, out.Reason = errCode(err), err.Error()
	}
	at := func(ms int64) *time.Time { t := time.UnixMilli(ms).UTC(); return &t }
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.recs[e.ID]
	if r == nil {
		return out
	}
	out.KeepWorkdir = r.Keep
	if r.Timeout > 0 {
		out.Timeout, out.TimeoutAt = entity.Span(r.Timeout), at(r.From+r.Timeout.Milliseconds())
	}
	switch {
	case r.IdleStop < 0:
		out.IdleStop = "0"
	case r.IdleStop > 0:
		out.IdleStop = entity.Span(r.IdleStop)
		if r.Idle > 0 && running(&e) {
			since := max(r.Idle, r.touched)
			out.IdleSince, out.IdleStopAt = at(since), at(since+r.IdleStop.Milliseconds())
		}
	}
	if r.MaxTurns > 0 {
		left := max(r.MaxTurns-(r.Turns-r.Base), 0)
		out.MaxTurns, out.TurnsLeft = r.MaxTurns, &left
	}
	return out
}

// servePolicy answers wsPolicy. Without a session it lists those that have a policy. That also tells a machine that
// asks whether this one knows policies at all.
func (d *Daemon) servePolicy(ctx context.Context, q wsRequest) (r wsReply, err error) {
	if q.Session == "" {
		d.life.mu.Lock()
		var ids []entity.ID
		for id, x := range d.life.recs {
			if x.Policy != (entity.Policy{}) {
				ids = append(ids, id)
			}
		}
		d.life.mu.Unlock()
		slices.Sort(ids)
		for _, id := range ids {
			if e, ok := d.Registry.Get(id); ok {
				r.Policies = append(r.Policies, d.life.info(*e))
			}
		}
		return r, nil
	}
	e, err := d.ownSession(q.Session)
	if err != nil {
		return r, err
	}
	if !e.Spawned() {
		return r, &codedErr{"forbidden_role", fmt.Sprintf("%s was not started by RSAP, which therefore never stops it by itself", e.ID)}
	}
	if q.Policy != nil {
		d.life.change(e, *q.Policy)
		a, _ := audit.ActorFrom(ctx)
		_ = d.Audit().Record(audit.Event{Op: audit.OpPolicy, ActorMachine: firstNonEmpty(a.Machine, d.cfg.Machine), ActorEntity: a.Entity,
			Target: string(e.ID), Alias: e.Alias, Detail: d.life.text(e.ID)})
	}
	return wsReply{Policies: []PolicyInfo{d.life.info(e)}}, nil
}

// change sets what o names. A new time limit counts from now, and new turns are on top of those there have been.
func (l *life) change(e entity.Entity, o policyOrder) {
	turns := -1
	if a, ok := l.d.Spawner.Follow(e.ID).Look(); ok {
		turns = a.Turns
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.recs[e.ID]
	if r == nil {
		r = &lifeRec{From: now}
		l.recs[e.ID] = r
	}
	if turns < 0 {
		turns = r.Turns
	}
	r.Keep = r.Keep || o.Keep
	if p := o.Set; p != nil {
		if p.Timeout != 0 {
			r.Timeout, r.From = max(p.Timeout, 0), now
		}
		if p.IdleStop != 0 {
			r.IdleStop = p.IdleStop
		}
		if p.MaxTurns != 0 {
			r.MaxTurns, r.Turns, r.Base = max(p.MaxTurns, 0), turns, turns
		}
	}
	r.retry = 0
	l.save()
	l.wakeUp()
}

func (l *life) text(id entity.ID) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.recs[id]
	span := func(d time.Duration) string {
		if d <= 0 {
			return "none"
		}
		return entity.Span(d)
	}
	s := fmt.Sprintf("timeout %s, idle stop %s, max turns %d", span(r.Timeout), span(r.IdleStop), r.MaxTurns)
	if r.Keep {
		s += ", keep the work dir"
	}
	return s
}

// policyOp shows the policy of a session on any machine, or with o changes it.
func (d *Daemon) policyOp(ctx context.Context, addr string, o *policyOrder) PolicyReply {
	e, oe := d.bgSession(addr)
	if oe.Code != "" {
		return PolicyReply{OpError: oe}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	w, err := wsPeer{d, e.Machine}.call(ctx, wsRequest{Op: wsPolicy, Session: e.ID, Policy: o}, 10*time.Second)
	if err != nil {
		return PolicyReply{OpError: policyFail(e.Machine, err)}
	}
	if len(w.Policies) != 1 {
		return PolicyReply{OpError: opErr("internal", "empty answer from %s", e.Machine)}
	}
	return PolicyReply{PolicyInfo: w.Policies[0]}
}

func policyFail(machine string, err error) OpError {
	if errCode(err) == "unsupported" || tooOld(err) {
		return opErr("unsupported", "rsap on %s is too old for session policies (--timeout, --idle-stop, --max-turns): upgrade it to a version after 2.14.0", machine)
	}
	return wsFail(err)
}

// needPolicies fails when machine would ignore a policy.
func (d *Daemon) needPolicies(ctx context.Context, machine string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := (wsPeer{d, machine}).call(ctx, wsRequest{Op: wsPolicy}, 10*time.Second); err != nil {
		f := policyFail(machine, err)
		return &codedErr{f.Code, f.Error}
	}
	return nil
}

// listPolicies adds the deadlines to `rsap ls` (P26-R7). The machines of the sessions are asked at once and get a second
// to answer; what is missing then is left out.
func (d *Daemon) listPolicies(ctx context.Context, all []Listed) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	ask := map[string]bool{}
	for _, e := range all {
		if e.Label != "" && e.Role == string(entity.RoleBG) {
			m, _, _ := entity.ID(e.ID).Split()
			ask[m] = true
		}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	got := map[string]PolicyInfo{}
	for m := range ask {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, err := wsPeer{d, m}.call(ctx, wsRequest{Op: wsPolicy}, time.Second)
			if err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, p := range w.Policies {
				if strings.HasPrefix(p.ID, m+"/") {
					got[p.ID] = p
				}
			}
		}()
	}
	wg.Wait()
	for i := range all {
		if p, ok := got[all[i].ID]; ok {
			all[i].TimeoutAt, all[i].IdleStop, all[i].IdleStopAt, all[i].TurnsLeft, all[i].Refuses = p.TimeoutAt, p.IdleStop, p.IdleStopAt, p.TurnsLeft, p.Refuses
		}
	}
}

// --- the parent -------------------------------------------------------------------------------------

// send gives a session's parent a message in the name of the session, and tries again while the parent cannot be
// reached. false: the daemon is stopping.
func (n *notifier) send(ctx context.Context, id, parent entity.ID, name, from, text string) bool {
	line := messageLine(noticePrefix+wire.NewMsgID(), from, name, text)
	for pause := time.Second; ; pause = min(2*pause, time.Minute) {
		// It comes from the session itself, so the parent can answer it, and machines with an older rsap accept it.
		sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		res := n.d.Router.HandleEnv(sctx, string(parent), line, router.Envelope{As: id})
		cancel()
		var out struct {
			Result router.Code `json:"result"`
		}
		_ = json.Unmarshal(res, &out)
		switch out.Result {
		case router.Delivered, router.Queued:
			return true
		case router.UnknownDestination:
			n.d.log.Info("the session that asked for this work is gone", "id", id, "parent", parent)
			return true
		}
		if code, _, yes := n.d.refused(string(parent), string(out.Result)); yes {
			n.d.log.Info("the session that asked for this work takes no more messages", "id", id, "parent", parent, "reason", code)
			return true
		}
		n.d.log.Warn("cannot tell the parent yet", "id", id, "parent", parent, "result", string(res))
		if sleep(ctx, pause) != nil {
			return false
		}
	}
}
