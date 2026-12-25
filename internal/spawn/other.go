package spawn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// Sessions of other coding agents (PRD-37). A driver of package agent talks to the program; this file does for all of
// them what claude.go and transcript.go do for Claude Code: it remembers the sessions, follows their turns and keeps the
// registry in step.

// Codes of failures that only other agents have.
const (
	CodeAgentMissing Code = "agent_missing" // the agent is not installed, or switched off in config.toml
	CodeNotSupported Code = "not_supported" // the agent has no such thing
)

// other is one session.
type other struct {
	id   entity.ID
	d    agent.Driver
	poke chan struct{} // looks again now

	mu      sync.Mutex // held during calls of d that need the state below
	s       agent.Session
	st      agent.Status
	turns   []agent.Turn
	read    time.Time // of the last look
	want    int       // turns there will be when it is done with the last message, until wantBy
	wantBy  time.Time
	stopped bool
	hung    bool // it did not answer the last look in time
	found   bool // its user opened it: RSAP keeps no file for it and never stops it
}

// savedOther is session.json.
type savedOther struct {
	Session agent.Session `json:"session"`
	Entity  entity.Entity `json:"entity"`
	Turns   []agent.Turn  `json:"turns"` // as last seen: what a stopped session said can still be read
	Stopped bool          `json:"stopped"`
}

const (
	keepTurns    = 50 // texts of older turns are not kept in session.json
	otherStart   = 30 * time.Second
	lookTimeout  = 8 * time.Second // the agent may hang, and others wait for o.mu
	otherVersion = 10 * time.Minute
)

type otherAgents struct {
	gate    sync.RWMutex // read: a session starts; write: the server they share ends
	mu      sync.Mutex
	drivers map[string]agent.Driver
	key     string // what an agent with one server for all sessions gives to RSAP's MCP server
	byID    map[entity.ID]*other
	version map[string]versionAt
	made    map[string]bool // see Made
}

type versionAt struct {
	v   string
	err error
	at  time.Time
}

// initOthers makes the drivers of the agents that are not switched off.
func (s *Spawner) initOthers() error {
	o := &s.others
	o.drivers, o.byID, o.version = map[string]agent.Driver{}, map[entity.ID]*other{}, map[string]versionAt{}
	if s.cfg.AgentDir == "" {
		return nil
	}
	if err := os.MkdirAll(s.cfg.AgentDir, 0o700); err != nil {
		return err
	}
	keyFile := filepath.Join(s.cfg.AgentDir, "key")
	b, err := os.ReadFile(keyFile)
	if o.key = strings.TrimSpace(string(b)); err != nil || len(o.key) < 32 {
		o.key = agent.Secret()
		if err := os.WriteFile(keyFile, []byte(o.key+"\n"), 0o600); err != nil {
			return err
		}
	}
	var env []string
	for _, e := range buildEnv(os.Environ(), s.cfg.AgentEnv) {
		// What belongs to the session the daemon was started from says nothing about a session of another agent.
		if !strings.HasPrefix(e, "RSAP_DISABLE=") && !strings.HasPrefix(e, "CLAUDE_CODE_") && !strings.HasPrefix(e, "RSAP_AGENT_KEY=") && !strings.HasPrefix(e, agent.CallerEnv+"=") {
			env = append(env, e)
		}
	}
	for _, i := range agent.Infos {
		bin := s.cfg.Agents[i.Name]
		if bin == "off" {
			continue
		}
		if bin == "" {
			bin = i.Name
		}
		o.drivers[i.Name] = agent.New(i.Name, agent.Host{Bin: bin, Dir: filepath.Join(s.cfg.AgentDir, i.Name), Env: env, MCP: s.cfg.AgentMCP}, o.key)
	}
	return nil
}

// AgentVersion is an agent that this machine can start sessions of.
type AgentVersion struct{ Name, Version string }

// Agents lists the coding agents other than Claude Code that are installed here in a version that works.
func (s *Spawner) Agents(ctx context.Context) []AgentVersion {
	var wg sync.WaitGroup
	out := make([]AgentVersion, len(agent.Infos))
	for n, i := range agent.Infos {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v, err := s.agentVersion(ctx, i.Name); err == nil {
				out[n] = AgentVersion{i.Name, v}
			}
		}()
	}
	wg.Wait()
	return slices.DeleteFunc(out, func(a AgentVersion) bool { return a.Name == "" })
}

// agentVersion checks that an agent can be used, and remembers the answer for some minutes.
func (s *Spawner) agentVersion(ctx context.Context, name string) (string, error) {
	i, known := agent.Lookup(name)
	if !known {
		return "", newErr(CodeBadRequest, "unknown coding agent %q: RSAP can run %s and %s", name, agent.Claude, agent.Names())
	}
	o := &s.others
	d := o.drivers[name]
	if d == nil {
		return "", newErr(CodeAgentMissing, "%s is switched off on this machine (agents.%s in config.toml)", agent.Title(name), name)
	}
	o.mu.Lock()
	c := o.version[name]
	o.mu.Unlock()
	if time.Since(c.at) < otherVersion && c.err == nil {
		return c.v, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	v, err := d.Version(ctx)
	if err == nil {
		err = i.CheckVersion(v)
	}
	if ctx.Err() == nil {
		o.mu.Lock()
		o.version[name] = versionAt{v, err, time.Now()}
		o.mu.Unlock()
	}
	return v, otherErr(err, CodeAgentMissing)
}

// otherErr gives a driver's error a code.
func otherErr(err error, code Code) error {
	var e *agent.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &e):
		return wrapErr(Code(e.Code), err, "%s", e.Msg)
	case CodeOf(err) != "":
		return err
	}
	return wrapErr(code, err, "%v", err)
}

// checkOther refuses what the agent cannot do, before anything starts.
func (s *Spawner) checkOther(ctx context.Context, req Request) error {
	i, known := agent.Lookup(req.With)
	if known {
		if err := i.CheckMode(req.Mode); err != nil {
			return otherErr(err, CodeBadRequest)
		}
		if req.Agent != "" && req.With != "opencode" {
			return newErr(CodeNotSupported, "%s has no agent types (--agent)", agent.Title(req.With))
		}
		if req.Tree.Grant > 0 && req.With == "onlybash" {
			return newErr(CodeNotSupported, "a session of onlybash cannot start sessions through RSAP (--allow-spawn)")
		}
	}
	v, err := s.agentVersion(ctx, req.With)
	if err == nil {
		err = otherErr(i.CheckModeVersion(req.Mode, v), CodeAgentMissing)
	}
	return err
}

// startOther starts the session of req. discard undoes it.
func (s *Spawner) startOther(ctx context.Context, req Request) (o *other, discard func(), err error) {
	d := s.others.drivers[req.With]
	dir, err := os.MkdirTemp(s.cfg.AgentDir, req.With[:2]+"-*")
	if err != nil {
		return nil, nil, wrapErr(CodeSpawnFailed, err, "%v", err)
	}
	o = &other{d: d, poke: make(chan struct{}, 1), s: agent.Session{Agent: req.With, Key: agent.Secret(), Dir: dir, Cwd: req.Cwd,
		Name: entity.DisplayName(req.Label, req.Alias), Model: req.Model, Mode: req.Mode, Role: req.Agent}}
	discard = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if o.s.ID != "" || o.s.PID != 0 {
			_ = d.Stop(ctx, &o.s)
		}
		_ = os.RemoveAll(dir)
	}
	prompt := req.Prompt
	if s.cfg.AgentIntro != nil {
		prompt = s.cfg.AgentIntro(req) + "\n\n" + prompt
	}
	if t, ok := d.(interface{ Trust(context.Context, string) }); ok && s.made(req.Cwd) {
		t.Trust(ctx, req.Cwd)
	}
	if err := d.Start(ctx, &o.s, prompt); err != nil {
		discard()
		return nil, nil, otherErr(err, CodeSpawnFailed)
	}
	if o.id, err = entity.MakeID(s.cfg.Machine, agent.Short(req.With, o.s.ID)); err != nil {
		discard()
		return nil, nil, wrapErr(CodeSpawnFailed, err, "%v", err)
	}
	o.want, o.wantBy = 1, time.Now().Add(otherStart)
	return o, discard, nil
}

// Made tells that RSAP itself has just made these directories for a session, so an agent that asks whether its user
// trusts them need not (P25-R6).
func (s *Spawner) Made(dirs ...string) {
	s.others.mu.Lock()
	defer s.others.mu.Unlock()
	if s.others.made == nil {
		s.others.made = map[string]bool{}
	}
	for _, d := range dirs {
		s.others.made[d] = true
	}
}

// made forgets dir as well: the answer is for the session that dir was made for.
func (s *Spawner) made(dir string) bool {
	s.others.mu.Lock()
	defer s.others.mu.Unlock()
	ok := s.others.made[dir]
	delete(s.others.made, dir)
	return ok
}

// socketOf is where the session itself can be written to by programs that know its agent: only onlybash's sessions name
// theirs when they send a message, and it is how the router knows them.
func (o *other) socketOf() string {
	if o.s.Agent == "onlybash" {
		return o.s.Addr
	}
	return ""
}

func (s *Spawner) addOther(o *other) {
	s.others.mu.Lock()
	s.others.byID[o.id] = o
	s.others.mu.Unlock()
	o.mu.Lock()
	s.saveOther(o)
	stopped := o.stopped
	o.mu.Unlock()
	if !stopped {
		s.watchOther(o)
	}
}

func (s *Spawner) other(id entity.ID) *other {
	s.others.mu.Lock()
	defer s.others.mu.Unlock()
	return s.others.byID[id]
}

// saveOther writes session.json. o.mu is held.
func (s *Spawner) saveOther(o *other) {
	if o.found {
		return
	}
	v := savedOther{Session: o.s, Stopped: o.stopped, Turns: slices.Clone(o.turns)}
	for i := range v.Turns {
		if t := &v.Turns[i]; i < len(v.Turns)-keepTurns {
			*t = agent.Turn{Done: t.Done, Failed: t.Failed, Text: "[no longer kept]"}
		}
	}
	if e, ok := s.reg.Get(o.id); ok {
		v.Entity = *e
	}
	b, err := json.Marshal(v)
	path := filepath.Join(o.s.Dir, "session.json")
	if err == nil {
		err = os.WriteFile(path+".new", b, 0o600)
	}
	if err == nil {
		err = os.Rename(path+".new", path)
	}
	if err != nil {
		s.logf("cannot save the state of session %s: %v", o.id, err)
	}
}

func (s *Spawner) logf(format string, a ...any) {
	if s.cfg.Logf != nil {
		s.cfg.Logf(format, a...)
	}
}

// watchOther follows the session until it stops.
func (s *Spawner) watchOther(o *other) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			o.mu.Lock()
			lctx, cancel := context.WithTimeout(s.ctx, lookTimeout)
			err := s.look(lctx, o, false)
			cancel()
			stopped := o.stopped
			wait := 5 * time.Second
			if o.st.Busy || o.pending() {
				wait = time.Second
			}
			o.mu.Unlock()
			if stopped {
				return
			}
			poke := o.poke
			if err != nil && s.ctx.Err() == nil {
				s.logf("cannot see what session %s does: %v", o.id, err)
				poke = nil // others that wait for o.mu go first
			}
			select {
			case <-s.ctx.Done():
				return
			case <-poke:
			case <-time.After(wait):
			}
		}
	}()
}

func finished(ts []agent.Turn) (n int) {
	for _, t := range ts {
		if t.Done {
			n++
		}
	}
	return n
}

// pending: a message has been handed over and its turn does not show yet.
func (o *other) pending() bool { return finished(o.turns) < o.want && time.Now().Before(o.wantBy) }

// look asks the agent what the session does and tells the registry. all: also when only its turns can have changed.
// o.mu is held.
func (s *Spawner) look(ctx context.Context, o *other, all bool) (err error) {
	if o.stopped || all && time.Since(o.read) < s.cfg.PollInterval*3 {
		return nil
	}
	defer func() { o.hung = errors.Is(err, context.DeadlineExceeded) }()
	st, err := o.d.Status(ctx, &o.s)
	if errors.Is(err, agent.ErrGone) { // it ended by itself, or somebody ended it
		o.stopped, o.st = true, agent.Status{}
		s.dropFound(o)
		s.setOther(o)
		s.saveOther(o)
		return nil
	}
	if err != nil {
		return err
	}
	before := finished(o.turns)
	if all || st.Busy || o.st.Busy || o.pending() || o.read.IsZero() {
		ts, err := o.d.Turns(ctx, &o.s)
		if err != nil {
			return err
		}
		for i := range ts {
			ts[i].Text = clip(ts[i].Text, maxResultText)
		}
		o.turns = ts
	}
	o.st, o.read = st, time.Now()
	s.setOther(o)
	if finished(o.turns) != before {
		s.saveOther(o)
	}
	return nil
}

func (o *other) busy() bool { return !o.stopped && (o.st.Busy || o.pending()) }

func (s *Spawner) setOther(o *other) {
	st := entity.StatusIdle
	switch {
	case o.stopped:
		st = entity.StatusStopped
	case o.busy():
		st = entity.StatusBusy
	}
	if e, ok := s.reg.Get(o.id); ok && (e.Status != st || e.PID != o.s.PID || e.Socket != o.socketOf()) {
		_ = s.reg.Update(o.id, func(e *entity.Entity) { e.Status, e.PID, e.Socket = st, o.s.PID, o.socketOf() })
	}
}

// resultOther is Result for a session of another agent.
func (s *Spawner) resultOther(ctx context.Context, o *other, turn, after int, wait time.Duration) (TurnResult, error) {
	deadline := time.Now().Add(wait)
	for {
		o.mu.Lock()
		lctx, cancel := context.WithTimeout(ctx, lookTimeout)
		err := s.look(lctx, o, true)
		cancel()
		r, rest, rerr := o.result(turn, after)
		o.mu.Unlock()
		if rerr != nil || rest {
			return r, rerr
		}
		if !time.Now().Before(deadline) || turn > 0 {
			if err != nil && ctx.Err() == nil && r.Turns == 0 {
				return r, otherErr(err, CodeSpawnFailed)
			}
			return r, nil
		}
		select {
		case <-ctx.Done():
			return r, nil
		case <-s.ctx.Done():
			return r, newErr(CodeClosed, "spawner is closed")
		case <-time.After(s.cfg.PollInterval * 4):
		}
	}
}

// result answers from what was last seen. rest: waiting changes nothing.
func (o *other) result(turn, after int) (r TurnResult, rest bool, err error) {
	done := finished(o.turns)
	open := len(o.turns) > done || o.st.Busy && !o.stopped
	if open && done > 0 && len(o.turns) == done && !o.pending() {
		// An agent can list a turn as ended a moment before it says that it is idle. Whoever waits for "the turn after those
		// that have ended" must not take it for one of them.
		done--
	}
	say := func(n int) {
		if n > 0 && n <= done {
			if r.State, r.Text = TurnDone, o.turns[n-1].Text; o.turns[n-1].Failed {
				r.State = TurnFailed
			}
		}
	}
	r = TurnResult{State: TurnWorking, Turns: done, Turn: done}
	if turn > 0 {
		switch r.Turn = turn; {
		case turn <= done:
			say(turn)
			return r, true, nil
		case turn > done+1 || !open:
			return r, true, newErr(CodeBadRequest, "%s has finished %d turn(s), so there is no turn %d", o.id, done, turn)
		}
		r.Turn = 0
	}
	if done > 0 && turn == 0 {
		r.Text = o.turns[done-1].Text
	}
	switch {
	case o.stopped && (open || done == 0 || done < o.want):
		r.State = TurnEnded
		return r, true, nil
	case !o.stopped && o.st.Dialog != "":
		r.State, r.Dialog = TurnNeedsInput, o.st.Dialog
		return r, true, nil
	case !open && !o.pending() && done > after:
		say(done)
		return r, true, nil
	}
	return r, false, nil
}

func (s *Spawner) peekOther(ctx context.Context, o *other) (PeekInfo, error) {
	r, err := s.resultOther(ctx, o, 0, 0, 0)
	if err != nil {
		return PeekInfo{}, err
	}
	p := PeekInfo{State: r.State, Dialog: r.Dialog, Turns: r.Turns}
	o.mu.Lock()
	defer o.mu.Unlock()
	if n := len(o.turns); n > 0 {
		t := o.turns[n-1]
		p.Text = Printable(clip(redact(strings.TrimSpace(t.Text)), peekText))
		for _, x := range t.Tools[max(0, len(t.Tools)-peekTools):] {
			p.Tools = append(p.Tools, PeekTool{Name: heading(x.Name), Input: Printable(clip(redact(firstLine(x.Input)), peekInput)), Result: x.Result})
		}
	}
	return p, nil
}

// message reads what the router wrote for a Claude Code session.
func message(line []byte) agent.Message {
	m, err := wire.Parse(line)
	if err != nil {
		return agent.Message{Text: strings.TrimSpace(string(line))}
	}
	if !m.Tagged {
		return agent.Message{From: m.From, Name: m.From, Text: lineText(line)}
	}
	if m.FromName == "" {
		m.FromName = m.From
	}
	return agent.Message{From: m.From, Name: m.FromName, Text: strings.TrimSpace(unescape.Replace(m.Body))}
}

var unescape = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&") // of what escapes a message's text

// Deliver hands a message line to a session of another agent. An error that is os.ErrNotExist: the session does not run,
// and Wake brings it back.
func (s *Spawner) Deliver(ctx context.Context, id entity.ID, line []byte) error {
	o := s.other(id)
	if o == nil {
		return newErr(CodeUnknownSession, "no session %s", id)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stopped {
		return fmt.Errorf("%w: stopped", os.ErrNotExist)
	}
	err := s.deliverOther(ctx, o, message(line))
	if errors.Is(err, agent.ErrGone) {
		return fmt.Errorf("%w: %v", os.ErrNotExist, err)
	}
	return err
}

// deliverOther: o.mu is held.
func (s *Spawner) deliverOther(ctx context.Context, o *other, m agent.Message) error {
	ts, err := o.d.Turns(ctx, &o.s) // what there is before this message
	if err != nil {
		return err
	}
	started, err := o.d.Deliver(ctx, &o.s, m)
	if err != nil {
		return err
	}
	o.turns, o.read = ts, time.Time{}
	if started {
		o.want, o.wantBy = len(ts)+1, time.Now().Add(otherStart)
	}
	o.st.Busy = true
	s.setOther(o)
	select {
	case o.poke <- struct{}{}:
	default:
	}
	return nil
}

// wakeOther runs a stopped session again and hands it the lines.
func (s *Spawner) wakeOther(ctx context.Context, o *other, lines [][]byte) error {
	s.others.gate.RLock()
	defer s.others.gate.RUnlock()
	o.mu.Lock()
	defer o.mu.Unlock()
	was := o.stopped
	if was && o.found {
		return newErr(CodeResumeFailed, "its user has closed the session")
	}
	if _, err := s.agentVersion(ctx, o.s.Agent); err != nil {
		return err
	}
	if was {
		room, err := s.room(ctx, o.id)
		if err != nil {
			return err
		}
		defer room.Done()
	}
	if err := o.d.Wake(ctx, &o.s); err != nil {
		return otherErr(err, CodeResumeFailed)
	}
	o.stopped, o.st = false, agent.Status{}
	var err error
	for _, l := range lines {
		if err = s.deliverOther(ctx, o, message(l)); err != nil {
			break
		}
	}
	s.setOther(o)
	s.saveOther(o)
	if was {
		s.watchOther(o)
	}
	return otherErr(err, CodeResumeFailed)
}

func (s *Spawner) stopOther(ctx context.Context, o *other) error {
	_, err := s.stopOtherIf(ctx, o, nil)
	return err
}

// stopOtherIf: see StopIf. A message cannot come in between, because Deliver needs o.mu.
func (s *Spawner) stopOtherIf(ctx context.Context, o *other, still func(Activity) bool) (bool, error) {
	if o.found {
		return false, newErr(CodeNotSupported, "%s was opened by its user: end it in its own terminal", o.id)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stopped {
		return false, nil
	}
	if !o.hung {
		lctx, cancel := context.WithTimeout(ctx, lookTimeout)
		_ = s.look(lctx, o, still == nil)
		cancel()
	}
	if e, ok := s.reg.Get(o.id); still != nil && (!ok || o.hung || !still(o.activity(*e))) {
		return false, nil
	}
	if !o.hung || !s.closeHung(ctx, o) {
		if err := o.d.Stop(ctx, &o.s); err != nil {
			return false, otherErr(err, CodeSpawnFailed)
		}
	}
	o.stopped, o.st = true, agent.Status{}
	s.setOther(o)
	s.saveOther(o)
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.closeIdle(o.s.Agent) }()
	return true, nil
}

// closeHung ends a shared server that does not answer when o is the only session on it. o.mu is held.
func (s *Spawner) closeHung(ctx context.Context, o *other) bool {
	c, ok := o.d.(closer)
	if !ok || !s.others.gate.TryLock() {
		return false
	}
	defer s.others.gate.Unlock()
	for _, x := range s.others.all() {
		if x == o || x.s.Agent != o.s.Agent {
			continue
		}
		x.mu.Lock()
		live := !x.stopped && !x.found
		x.mu.Unlock()
		if live {
			return false
		}
	}
	return c.Close(ctx) == nil
}

type closer interface{ Close(context.Context) error }

// closeIdle ends the server that an agent's sessions share when none of them runs.
func (s *Spawner) closeIdle(name string) {
	c, ok := s.others.drivers[name].(closer)
	if !ok {
		return
	}
	if !s.others.gate.TryLock() {
		return // ScanOthers tries again
	}
	defer s.others.gate.Unlock()
	for _, o := range s.others.live(name) {
		if !o.found {
			return
		}
	}
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	if err := c.Close(ctx); err != nil {
		s.logf("cannot stop the server of %s: %v", name, err)
	}
}

func (o *otherAgents) all() []*other {
	o.mu.Lock()
	defer o.mu.Unlock()
	all := make([]*other, 0, len(o.byID))
	for _, x := range o.byID {
		all = append(all, x)
	}
	return all
}

func (o *otherAgents) live(name string) (out []*other) {
	for _, x := range o.all() {
		x.mu.Lock()
		if x.s.Agent == name && !x.stopped {
			out = append(out, x)
		}
		x.mu.Unlock()
	}
	return out
}

// Attach is the command that opens a session of another agent in a terminal here, and what to add to its environment.
func (s *Spawner) Attach(id entity.ID) (args, env []string, err error) {
	o := s.other(id)
	if o == nil {
		return nil, nil, newErr(CodeUnknownSession, "no session %s", id)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stopped {
		return nil, nil, newErr(CodeBadRequest, "%s is stopped: send it a message to start it again", id)
	}
	args, env = o.d.Attach(&o.s)
	return args, env, nil
}

// CallerByKey finds the session whose agent runs an RSAP MCP server with this key. For an agent whose sessions share
// one server, tool and input tell which of them is calling.
func (s *Spawner) CallerByKey(ctx context.Context, key, tool string, input []byte) (entity.ID, error) {
	if len(key) < 32 {
		return "", newErr(CodeUnknownSession, "no session has this key")
	}
	s.others.mu.Lock()
	for id, o := range s.others.byID {
		if o.s.Key == key { // never changes
			s.others.mu.Unlock()
			return id, nil
		}
	}
	s.others.mu.Unlock()
	if key == s.others.key {
		for name, d := range s.others.drivers {
			c, ok := d.(agent.Caller)
			if !ok {
				continue
			}
			live := s.others.live(name)
			ss := make([]*agent.Session, len(live))
			for i, o := range live {
				o.mu.Lock()
				c := o.s
				o.mu.Unlock()
				ss[i] = &c
			}
			x, err := c.Caller(ctx, tool, input, ss)
			if err != nil {
				return "", otherErr(err, CodeUnknownSession)
			}
			return live[slices.Index(ss, x)].id, nil
		}
	}
	return "", newErr(CodeUnknownSession, "no session has this key")
}

// loadOthers takes up the sessions of before the daemon restarted.
func (s *Spawner) loadOthers() {
	files, _ := filepath.Glob(filepath.Join(s.cfg.AgentDir, "*", "session.json"))
	for _, f := range files {
		var v savedOther
		b, err := os.ReadFile(f)
		if err == nil {
			err = json.Unmarshal(b, &v)
		}
		d := s.others.drivers[v.Session.Agent]
		if err != nil || d == nil || v.Session.ID == "" || v.Entity.ID == "" || v.Entity.Machine != s.cfg.Machine {
			s.logf("%s is not used: %v", f, err)
			continue
		}
		if v.Stopped && time.Since(time.UnixMilli(v.Entity.UpdatedAt)) > movedTTL {
			_ = s.reg.Remove(v.Entity.ID)
			_ = os.RemoveAll(filepath.Dir(f))
			continue
		}
		o := &other{id: v.Entity.ID, d: d, poke: make(chan struct{}, 1), s: v.Session, turns: v.Turns, stopped: v.Stopped}
		if s.other(o.id) != nil {
			continue
		}
		if _, ok := s.reg.Get(o.id); !ok {
			if s.reg.Put(v.Entity) != nil { // somebody has taken its alias
				v.Entity.Alias = ""
				_ = s.reg.Put(v.Entity)
			}
		}
		s.addOther(o)
		o.mu.Lock()
		s.setOther(o)
		o.mu.Unlock()
	}
}

// --- sessions that the user opened -----------------------------------------------------

// ScanOthers registers the sessions of other agents that the user has open, so that they can be sent messages, and
// removes those that are gone.
func (s *Spawner) ScanOthers(ctx context.Context) {
	for _, i := range agent.Infos {
		if s.others.drivers[i.Name] == nil { // switched off
			s.dropLost(i.Name)
		}
	}
	for name, d := range s.others.drivers {
		s.closeIdle(name)
		l, ok := d.(agent.Lister)
		if !ok {
			continue
		}
		if _, err := s.agentVersion(ctx, name); err != nil {
			s.dropLost(name)
			continue
		}
		lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		fs, err := l.List(lctx)
		cancel()
		if err != nil {
			s.logf("cannot list all sessions of %s: %v", name, err)
		}
		open := map[entity.ID]bool{}
		for _, f := range fs {
			id, err := entity.MakeID(s.cfg.Machine, agent.Short(name, f.ID))
			if err != nil {
				continue
			}
			open[id] = true
			if s.other(id) != nil {
				continue
			}
			o := &other{id: id, d: d, poke: make(chan struct{}, 1), s: f.Session, found: true, st: agent.Status{Busy: f.Busy}}
			e := entity.Entity{ID: id, Machine: s.cfg.Machine, Role: entity.RoleFG, SessionID: entity.OtherSession(name, f.ID), PID: f.PID,
				Socket: o.socketOf(), Cwd: f.Cwd, Name: firstLine(f.Name), Status: entity.StatusIdle}
			if s.reg.Put(e) == nil {
				s.addOther(o)
			}
		}
		for _, o := range s.others.live(name) {
			if o.found && !open[o.id] && err == nil {
				o.mu.Lock()
				o.stopped = true
				s.dropFound(o)
				o.mu.Unlock()
			}
		}
		if err == nil {
			s.dropLost(name)
		}
	}
}

// dropLost removes the user's sessions that the registry still has from before the daemon restarted and that are not open now.
func (s *Spawner) dropLost(name string) {
	for _, e := range s.reg.Snapshot().All() {
		if e.Machine == s.cfg.Machine && e.Role == entity.RoleFG && e.With() == name && s.other(e.ID) == nil {
			_ = s.reg.Remove(e.ID)
		}
	}
}

// dropFound forgets a session of the user that has ended. o.mu is held.
func (s *Spawner) dropFound(o *other) {
	if !o.found {
		return
	}
	_ = s.reg.Remove(o.id)
	s.others.mu.Lock()
	delete(s.others.byID, o.id)
	s.others.mu.Unlock()
	select {
	case o.poke <- struct{}{}:
	default:
	}
}
