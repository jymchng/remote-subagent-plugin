// Package spawn is the shared `claude --bg` lifecycle service (PRD-11): spawn, resolve the
// session id, track turns, wake, stop and reconcile. LocalClaudeSession (PRD-12) and, later,
// RemoteClaudeSession (PRD-13) both use it, so there is one code path (D6).
//
// Everything it encodes about `claude --bg` comes from AGENTS.md, "Facts about claude --bg
// the code relies on". In short: a running session cannot take a resumed message, so Wake
// stops it, waits for the pid to be gone and resumes it by full uuid with no other flags.
//
// No string is ever passed through a shell: every command is an argument vector (P11-R13).
package spawn

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// Request is one spawn (PRD-11 Interfaces).
type Request struct {
	Label  entity.Label // LOCAL or REMOTE; the zero value means LOCAL
	Alias  string       // mesh alias; "[LOCAL]"/"[REMOTE]" prefixes are stripped; empty = generated
	Prompt string
	Model  string        // empty = the machine default
	Mode   string        // permission mode; empty = "auto" (D17)
	Agent  string        // empty = none
	With   string        // the coding agent, "" for Claude Code (PRD-37)
	Cwd    string        // empty = Config.Cwd
	Parent entity.ID     // spawning entity, may be empty
	Tree   entity.Tree   // checked by the daemon (PRD-29)
	Wait   time.Duration // how long to wait for the first reply; 0 = return at once
	// Worktree, a branch or commit, gives the session its own Git worktree and branch of Cwd's repository (PRD-36).
	Worktree string
	Policy   entity.Policy // what ends it by itself (PRD-26); Config.OnStart takes it up
	OwnDir   bool          // Cwd is the directory that RSAP keeps for this alias, not one that somebody named
}

// Result describes the session that now exists.
type Result struct {
	ID        entity.ID
	Alias     string
	Name      string // the display name given to claude, "[LOCAL] alias"
	Model     string // read back from the transcript (requestedModel); the request if not yet visible
	Agent     string // read back from the transcript (agentSetting); the request if not yet visible
	With      string // the coding agent, "" for Claude Code
	Mode      string
	Verified  bool // true when Model/Agent came from the transcript, not from the request
	SessionID string
	PID       int    // 0 if the session's pid file was not found
	Socket    string // the session's own messaging socket; "" if not found
	Cwd       string
	// FirstReply is the last assistant text of the first turn, if it finished within Wait.
	FirstReply string
	// ReplyError is true when the first turn ended with an API error instead of an answer.
	ReplyError bool
	Label      entity.Label
	Branch     string // of the worktree Cwd is in; "" without Request.Worktree
}

// SetMaxEntities changes the registry limit at runtime (`rsap config reload`); n <= 0 means
// DefaultMaxEntities. Spawns in progress keep the verdict they already had.
func (s *Spawner) SetMaxEntities(n int) {
	if n <= 0 {
		n = DefaultMaxEntities
	}
	s.aliasMu.Lock()
	s.cfg.MaxEntities = n
	s.aliasMu.Unlock()
}

// MaxEntities is the registry limit in force.
func (s *Spawner) MaxEntities() int {
	s.aliasMu.Lock()
	defer s.aliasMu.Unlock()
	return s.cfg.MaxEntities
}

// DefaultMaxEntities is how many sessions the registry may hold before spawns are refused (P07-R10).
const DefaultMaxEntities = 20000

// Config configures a Spawner. Zero values get the documented defaults.
type Config struct {
	Machine  string             // required: this machine's name, the first half of every entity.ID
	Registry *registry.Registry // required

	ClaudeBin    string   // default "claude"
	ClaudeHome   string   // default ~/.claude
	SettingsFile string   // passed as --settings when set (the gateway environment travels there)
	Env          []string // extra "K=V" for every claude process; RSAP_DISABLE=1 is always added
	Cwd          string   // default working directory; default the process's

	MaxConcurrentSpawns int           // default 4
	SpawnTimeout        time.Duration // default 60s; covers exec + id resolution, not the queue or Wait

	// Guard runs before each exec and may refuse with an error (resource_exhausted). The
	// default checks MinFreeRAM and MinFreeDisk (default 512 MiB each, P11-R12).
	Guard       func() error
	MinFreeRAM  uint64
	MinFreeDisk uint64

	// MaxEntities refuses a spawn with registry_full once the registry (every machine's sessions) holds
	// this many, counting spawns in progress here (PRD-07 P07-R10). Default 20,000.
	MaxEntities int

	MinVersion string // oldest supported Claude Code, default "2.1.332" (oldest recorded bg session)

	// Audit receives one record per spawn (started or refused) and per stop (PRD-22 P22-R3). nil
	// records nothing. The actor is audit.ActorFrom(ctx) when the caller set it (the mesh RPC sets
	// the machine the request came from), otherwise this machine and Request.Parent.
	// GrantSettings returns the --settings file for a session that may start `grant` further levels (PRD-29) and works in cwd. nil, or
	// an answer of "": SettingsFile.
	GrantSettings func(grant int, cwd string) string

	// OnStop runs when a session has been stopped on request, not for the stop that is part of waking one.
	OnStop func(id entity.ID)

	// MakeRoom runs before a process is started for a new session (id "") or a stopped one, and may refuse with
	// machine_full (PRD-26 P26-R4). OnStart runs when a new session is in the registry, before its first turn ends.
	MakeRoom func(ctx context.Context, id entity.ID) (Room, error)
	OnStart  func(id entity.ID, req Request)

	// Other coding agents (PRD-37): their sessions' files are in AgentDir ("": none are run), Agents names their programs
	// ("" or missing: the usual name, "off": not used), AgentEnv is added to their environment, AgentMCP is the command of
	// RSAP's MCP server, and AgentIntro is what comes before a session's first prompt.
	AgentDir   string
	Agents     map[string]string
	AgentEnv   []string
	AgentMCP   []string
	AgentIntro func(Request) string
	Logf       func(format string, a ...any)

	Audit     *audit.Log
	Transport string // goes into those records

	// AliasQuorum, when set, runs after the alias is reserved locally and before claude is started:
	// it asks the other members to hold the alias too (PRD-07 P07-R4, D18). A non-nil error refuses
	// the spawn with alias_taken. AliasRelease undoes it when the spawn then fails.
	AliasQuorum  func(ctx context.Context, alias string, id entity.ID) error
	AliasRelease func(alias string, id entity.ID)

	PollInterval time.Duration // transcript / file polling, default 150ms
	AgentsTTL    time.Duration // `claude agents` cache, default 2s
	StopTimeout  time.Duration // wait for a pid to be gone after `claude stop`, default 10s
	StopSettle   time.Duration // pause after stop when the pid is unknown, default 1s
	FileGrace    time.Duration // wait for the session file once the sessionId is known, default 2s
	WakeCoalesce time.Duration // window in which concurrent Wake calls merge, default 25ms
	WakeTimeout  time.Duration // one whole wake, default 90s

	// wakeReady, when set (tests only), replaces the WakeCoalesce pause: a flight starts
	// once it returns true for the number of lines queued.
	wakeReady func(pendingLines int) bool
}

func (c *Config) defaults() {
	if c.ClaudeBin == "" {
		c.ClaudeBin = "claude"
	}
	if c.ClaudeHome == "" {
		if h, err := os.UserHomeDir(); err == nil {
			c.ClaudeHome = filepath.Join(h, ".claude")
		}
	}
	if c.Cwd == "" {
		c.Cwd, _ = os.Getwd()
	}
	if c.MaxEntities <= 0 {
		c.MaxEntities = DefaultMaxEntities
	}
	if c.MaxConcurrentSpawns <= 0 {
		c.MaxConcurrentSpawns = 4
	}
	if c.SpawnTimeout <= 0 {
		c.SpawnTimeout = 60 * time.Second
	}
	if c.MinFreeRAM == 0 {
		c.MinFreeRAM = defaultMinFreeRAM
	}
	if c.MinFreeDisk == 0 {
		c.MinFreeDisk = defaultMinFreeDisk
	}
	if c.Guard == nil {
		c.Guard = DefaultGuard(c.ClaudeHome, c.MinFreeRAM, c.MinFreeDisk)
	}
	if c.MinVersion == "" {
		c.MinVersion = "2.1.332"
	}
	if c.PollInterval <= 0 {
		c.PollInterval = 150 * time.Millisecond
	}
	if c.AgentsTTL <= 0 {
		c.AgentsTTL = 2 * time.Second
	}
	if c.StopTimeout <= 0 {
		c.StopTimeout = 10 * time.Second
	}
	if c.StopSettle <= 0 {
		c.StopSettle = time.Second
	}
	if c.FileGrace <= 0 {
		c.FileGrace = 2 * time.Second
	}
	if c.WakeCoalesce <= 0 {
		c.WakeCoalesce = 25 * time.Millisecond
	}
	if c.WakeTimeout <= 0 {
		c.WakeTimeout = 90 * time.Second
	}
}

// Spawner owns the lifecycle of `claude --bg` sessions on this machine.
type Spawner struct {
	cfg Config
	reg *registry.Registry
	env []string

	slots  *fifoSem
	agents *agentsCache
	others otherAgents // sessions of other coding agents (other.go)
	tails  tails       // transcript.go

	// aliasMu serialises "reserve alias" and "swap the reservation for the real entity".
	// The registry cannot rebind a reservation to a new ID atomically, and the real ID is
	// known only after claude has printed it.
	aliasMu sync.Mutex
	// starting counts spawns that passed the MaxEntities check and are not in the registry yet.
	// Guarded by aliasMu.
	starting int

	verMu sync.Mutex
	verOK bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	trMu     sync.Mutex
	trackers map[entity.ID]context.CancelFunc
	expect   map[entity.ID]int // see expected

	wkMu  sync.Mutex
	wakes map[entity.ID]*wakeState
	busy  map[entity.ID]chan struct{} // held while a session is woken or moved (move.go)
	// closing are the sessions that a policy is about to stop (policy.go).
	closing map[entity.ID]*closing
}

// New builds a Spawner. It does not run claude; a missing claude shows up at the first Spawn.
func New(cfg Config) (*Spawner, error) {
	if cfg.Registry == nil {
		return nil, newErr(CodeBadRequest, "spawn.New: Registry is required")
	}
	if !entity.ValidMachine(cfg.Machine) {
		return nil, newErr(CodeBadRequest, "spawn.New: invalid machine name %q", cfg.Machine)
	}
	cfg.defaults()
	ctx, cancel := context.WithCancel(context.Background())
	s := &Spawner{
		cfg:      cfg,
		reg:      cfg.Registry,
		env:      buildEnv(os.Environ(), cfg.Env),
		slots:    newFifoSem(cfg.MaxConcurrentSpawns),
		ctx:      ctx,
		cancel:   cancel,
		trackers: map[entity.ID]context.CancelFunc{},
		wakes:    map[entity.ID]*wakeState{},
	}
	s.agents = newAgentsCache(cfg.AgentsTTL, s.fetchAgents)
	if err := s.initOthers(); err != nil {
		cancel()
		return nil, wrapErr(CodeSpawnFailed, err, "spawn.New: %v", err)
	}
	return s, nil
}

// Close stops the background trackers and wake loops. Sessions keep running (P11-R8:
// background sessions outlive the daemon).
func (s *Spawner) Close() {
	s.cancel()
	s.wg.Wait()
}

var (
	modeRe  = lazyre.New(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)
	valueRe = lazyre.New(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,127}$`)
)

// normalize validates a request and fills defaults. Values that become argv entries must
// not start with "-": a model called "--dangerously-skip-permissions" must not become a flag.
func (s *Spawner) normalize(req Request) (Request, error) {
	if req.Label == entity.LabelNone {
		req.Label = entity.LabelLocal
	}
	if req.Label != entity.LabelLocal && req.Label != entity.LabelRemote {
		return req, newErr(CodeBadRequest, "unknown label %q", req.Label)
	}
	req.Alias = entity.StripLabel(req.Alias)
	if req.Alias == "" {
		req.Alias = s.defaultAlias(req.Label)
	}
	if err := entity.ValidAlias(req.Alias); err != nil {
		return req, wrapErr(CodeBadRequest, err, "%v", err)
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return req, newErr(CodeBadRequest, "prompt is empty")
	}
	if strings.ContainsRune(req.Prompt, 0) {
		return req, newErr(CodeBadRequest, "prompt contains a NUL byte")
	}
	if req.With == agent.Claude {
		req.With = ""
	}
	if req.Mode == "" && req.With == "" { // another agent has a setting of its own
		req.Mode = "auto"
	}
	if req.Mode != "" && !modeRe.MatchString(req.Mode) {
		return req, newErr(CodeBadRequest, "invalid permission mode %q", req.Mode)
	}
	if req.Model != "" && !valueRe.MatchString(req.Model) {
		return req, newErr(CodeModelRejected, "invalid model name %q", req.Model)
	}
	if req.Agent != "" && !valueRe.MatchString(req.Agent) {
		return req, newErr(CodeAgentUnknown, "invalid agent name %q", req.Agent)
	}
	if req.Cwd == "" {
		req.Cwd = s.cfg.Cwd
	}
	abs, err := filepath.Abs(req.Cwd)
	if err != nil {
		return req, wrapErr(CodeBadRequest, err, "cwd %q: %v", req.Cwd, err)
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return req, newErr(CodeBadRequest, "cwd %q is not a directory", req.Cwd)
	}
	req.Cwd = abs
	if req.Wait < 0 {
		req.Wait = 0
	}
	return req, nil
}

// defaultAlias is "<machine>-<label>-<4hex>", cut to fit the 32 character alias limit.
func (s *Spawner) defaultAlias(l entity.Label) string {
	suffix := "-" + strings.ToLower(string(l)) + "-" + randHex(2)
	m := s.cfg.Machine
	if len(m)+len(suffix) > 32 {
		m = m[:32-len(suffix)]
	}
	return m + suffix
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return hex.EncodeToString(b)
}

// spawnArgs is the exact argument vector of a spawn (P11-R1). The prompt is last and is
// preceded by "--" only when it starts with "-", so it cannot be read as a flag.
func (s *Spawner) spawnArgs(req Request) []string {
	args := []string{"--bg", "--name", entity.DisplayName(req.Label, req.Alias),
		"--permission-mode", req.Mode}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.Agent != "" {
		args = append(args, "--agent", req.Agent)
	}
	settings := s.cfg.SettingsFile
	if s.cfg.GrantSettings != nil {
		if f := s.cfg.GrantSettings(req.Tree.Grant, req.Cwd); f != "" {
			settings = f
		}
	}
	if settings != "" {
		args = append(args, "--settings", settings)
	}
	return appendPrompt(args, req.Prompt)
}

func appendPrompt(args []string, prompt string) []string {
	if strings.HasPrefix(prompt, "-") {
		args = append(args, "--")
	}
	return append(args, prompt)
}

// Spawn starts a background session and returns once it exists (and, if req.Wait > 0, once
// its first turn has finished or Wait has passed). On any failure the alias is released and
// no session is left behind.
func (s *Spawner) Spawn(ctx context.Context, req Request) (res Result, err error) {
	defer func() { s.auditSpawn(ctx, req, res, err) }()
	if s.ctx.Err() != nil {
		return res, newErr(CodeClosed, "spawner is closed")
	}
	req, err = s.normalize(req)
	if err != nil {
		return res, err
	}
	if req.With != "" {
		s.others.gate.RLock()
		defer s.others.gate.RUnlock()
		err = s.checkOther(ctx, req)
	} else {
		err = s.checkClaude(ctx)
	}
	if err != nil {
		return res, err
	}

	// Reserve the alias before exec so concurrent spawns of one alias cannot both run.
	pending, _ := entity.MakeID(s.cfg.Machine, randHex(4))
	s.aliasMu.Lock()
	if n := s.reg.Snapshot().Len() + s.starting; n >= s.cfg.MaxEntities {
		s.aliasMu.Unlock()
		return res, newErr(CodeRegistryFull, "the mesh already has %d sessions (the limit is %d, RSAP_MAX_ENTITIES): stop some first", n, s.cfg.MaxEntities)
	}
	rerr := s.reg.ReserveAlias(req.Alias, pending)
	if rerr == nil {
		s.starting++
	}
	s.aliasMu.Unlock()
	if rerr != nil {
		if rerr == registry.ErrAliasTaken {
			return res, newErr(CodeAliasTaken, "alias %q is already in use", req.Alias)
		}
		return res, wrapErr(CodeBadRequest, rerr, "%v", rerr)
	}
	reserved := true
	defer func() {
		if reserved {
			s.aliasMu.Lock()
			s.starting--
			s.reg.ReleaseAlias(req.Alias, pending)
			s.aliasMu.Unlock()
		}
	}()
	if s.cfg.AliasQuorum != nil && req.Alias != "" {
		if qerr := s.cfg.AliasQuorum(ctx, req.Alias, pending); qerr != nil {
			return res, newErr(CodeAliasTaken, "alias %q is already in use on another machine", req.Alias)
		}
		defer func() {
			if err != nil && s.cfg.AliasRelease != nil {
				s.cfg.AliasRelease(req.Alias, pending)
			}
		}()
	}

	if err := s.slots.acquire(ctx); err != nil {
		return res, err
	}
	var slotOnce sync.Once
	releaseSlot := func() { slotOnce.Do(s.slots.release) }
	defer releaseSlot()

	if err := s.cfg.Guard(); err != nil {
		if CodeOf(err) == "" {
			err = wrapErr(CodeResourceExhausted, err, "%v", err)
		}
		return res, err
	}
	room, err := s.room(ctx, "")
	if err != nil {
		return res, err
	}
	defer room.Done()

	branch := ""
	if req.Worktree != "" {
		dir, br, undo, werr := addWorktree(ctx, req.Cwd, req.Worktree, req.Alias)
		if werr != nil {
			return res, werr
		}
		defer func() {
			if err != nil {
				undo()
			}
		}()
		req.Cwd, branch = dir, br
	}

	spawnCtx, cancelSpawn := context.WithTimeout(ctx, s.cfg.SpawnTimeout)
	defer cancelSpawn()
	var (
		id      entity.ID
		ref     sessionRef
		o       *other
		discard func()
	)
	if req.With != "" {
		o, discard, err = s.startOther(spawnCtx, req)
	} else {
		id, ref, discard, err = s.startClaude(spawnCtx, req)
	}
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return res, ctx.Err()
		case spawnCtx.Err() == context.DeadlineExceeded:
			return res, newErr(CodeSpawnTimeout, "the session did not start within %s (%v)", s.cfg.SpawnTimeout, err)
		}
		return res, err
	}
	var snap turnState
	if o != nil {
		id = o.id
		ref = sessionRef{SessionID: entity.OtherSession(req.With, o.s.ID), PID: o.s.PID, Socket: o.socketOf()}
	} else {
		snap = s.snapshotTranscript(ref.SessionID)
	}
	e := entity.Entity{
		ID: id, Machine: s.cfg.Machine, Alias: req.Alias, Role: entity.RoleBG, Label: req.Label,
		Parent: req.Parent, SessionID: ref.SessionID, PID: ref.PID, Socket: ref.Socket,
		Cwd: req.Cwd, Name: entity.DisplayName(req.Label, req.Alias), Status: entity.StatusBusy,
	}
	if t := req.Tree; t.Depth > 1 || t.Grant > 0 {
		e.Root, e.Depth, e.Grant = t.Root, t.Depth, t.Grant
		if e.Root == "" {
			e.Root = id
		}
	}
	room.Is(id)
	s.aliasMu.Lock()
	s.reg.ReleaseAlias(req.Alias, pending)
	perr := s.reg.Put(e)
	s.starting-- // the entity itself counts from here on
	s.aliasMu.Unlock()
	reserved = false
	if perr != nil {
		discard()
		if perr == registry.ErrAliasTaken {
			return res, newErr(CodeAliasTaken, "alias %q was taken while the session started", req.Alias)
		}
		return res, wrapErr(CodeSpawnFailed, perr, "%v", perr)
	}
	room.Done()
	releaseSlot()
	if s.cfg.OnStart != nil {
		s.cfg.OnStart(id, req)
	}
	// A fresh session's first reply is turn 0, whatever the transcript already holds: the
	// first turn may have finished before this point on a loaded machine.
	const base = 0
	if o != nil {
		s.addOther(o)
	} else {
		s.track(id, ref.SessionID, base+1)
	}

	res = Result{
		ID: id, Alias: req.Alias, Name: e.Name, Model: req.Model, Agent: req.Agent, Mode: req.Mode,
		SessionID: ref.SessionID, PID: ref.PID, Socket: ref.Socket, Cwd: req.Cwd, Label: req.Label, Branch: branch, With: req.With,
	}
	if o != nil {
		res.Model = o.s.Model
		if req.Wait > 0 {
			r, _ := s.resultOther(ctx, o, 0, 0, req.Wait)
			if r.State != TurnWorking {
				res.FirstReply, res.ReplyError = r.Text, r.State == TurnFailed
			}
		}
		return res, nil
	}
	res.applyReadBack(snap)

	if req.Wait > 0 {
		wctx, cancelWait := context.WithTimeout(ctx, req.Wait)
		st, _ := s.waitTurn(wctx, ref.SessionID, base)
		cancelWait()
		res.applyReadBack(st)
		if st.turns > base {
			res.FirstReply = st.reply(base)
			res.ReplyError = st.apiError(base)
			if res.ReplyError && looksLikeModelError(res.FirstReply) {
				// The session can never answer: do not leave it behind.
				discard()
				s.cancelTrack(id)
				_ = s.reg.Remove(id)
				return Result{}, newErr(CodeModelRejected, "%s", firstLine(res.FirstReply))
			}
			s.markIdle(id)
		}
	}
	return res, nil
}

// startClaude is `claude --bg` and the search for the session it made. discard undoes it.
func (s *Spawner) startClaude(ctx context.Context, req Request) (id entity.ID, ref sessionRef, discard func(), err error) {
	out, runErr := s.run(ctx, req.Cwd, s.spawnArgs(req)...)
	execDone := time.Now()
	short := parseBackgrounded(out)
	if runErr != nil || short == "" {
		if short != "" {
			s.bestEffortStop(short)
		}
		switch {
		case ctx.Err() == context.DeadlineExceeded:
			return id, ref, nil, newErr(CodeSpawnTimeout, "claude --bg did not finish within %s", s.cfg.SpawnTimeout)
		case ctx.Err() != nil:
			return id, ref, nil, ctx.Err()
		case CodeOf(runErr) != "":
			return id, ref, nil, runErr
		}
		return id, ref, nil, classifyFailure(out, runErr)
	}

	id, err = entity.MakeID(s.cfg.Machine, short)
	if err != nil {
		s.bestEffortStop(short)
		return id, ref, nil, wrapErr(CodeSpawnFailed, err, "claude reported an unusable id %q", short)
	}
	ref, err = s.resolve(ctx, short, execDone)
	if err != nil {
		s.bestEffortStop(short)
		if ctx.Err() == context.DeadlineExceeded {
			return id, ref, nil, newErr(CodeSpawnTimeout, "session %s did not appear within %s", short, s.cfg.SpawnTimeout)
		}
		if ctx.Err() != nil {
			return id, ref, nil, ctx.Err()
		}
		return id, ref, nil, err
	}
	return id, ref, func() { s.bestEffortStop(short) }, nil
}

// applyReadBack takes model and agent from the transcript when it has them.
func (r *Result) applyReadBack(st turnState) {
	if st.model != "" {
		r.Model, r.Verified = st.model, true
	}
	if st.agent != "" {
		r.Agent, r.Verified = st.agent, true
	}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func (s *Spawner) bestEffortStop(short string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = s.run(ctx, "", "stop", short)
}

// actor is who asked for an operation: the context's actor when the caller set one, otherwise this
// machine and the given parent entity.
func (s *Spawner) actor(ctx context.Context, parent entity.ID) audit.Actor {
	a, ok := audit.ActorFrom(ctx)
	if !ok || a.Machine == "" {
		a.Machine = s.cfg.Machine
		if m, _, ok := parent.Split(); ok {
			a.Machine = m
		}
	}
	if a.Entity == "" {
		a.Entity = string(parent)
	}
	return a
}

// auditSpawn records one spawn decision. Never the prompt (P22-R3: no payload).
func (s *Spawner) auditSpawn(ctx context.Context, req Request, res Result, err error) {
	if s.cfg.Audit == nil {
		return
	}
	a := s.actor(ctx, req.Parent)
	ev := audit.Event{
		Op: audit.OpSpawn, Machine: s.cfg.Machine, ActorMachine: a.Machine, ActorEntity: a.Entity,
		Target: string(res.ID), Alias: entity.StripLabel(req.Alias), Mode: req.Mode, Model: req.Model, Agent: req.Agent, With: req.With,
	}
	ev.Transport = s.cfg.Transport
	if t := req.Tree; t.Depth > 1 || t.Grant > 0 {
		ev.Root, ev.Depth = string(t.Root), t.Depth
		if ev.Root == "" {
			ev.Root = string(res.ID)
		}
	}
	if ev.Alias == "" {
		ev.Alias = res.Alias
	}
	if err != nil {
		ev.Result, ev.Code = audit.ResultRefused, string(CodeOf(err))
		if ev.Code == "" {
			ev.Result = audit.ResultError
		}
		ev.Detail = firstLine(err.Error())
	}
	_ = s.cfg.Audit.Record(ev)
}
