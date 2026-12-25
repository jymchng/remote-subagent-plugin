// Package discover finds every live Claude Code session on this machine by reading
// <ClaudeHome>/sessions/<pid>.json (PRD-10, D20) and registers each in a registry.Registry
// as an entity owned by this machine.
//
// Change detection is driven by the directory (PRD-10's "watch plus rescan"). On Linux an
// inotify watch on the sessions directory names the files that changed, and only those are
// read again; the whole directory is read every RescanEvery (30 s) as a safety net, and at
// once if the watch overflows or is lost. Elsewhere (macOS) the directory is read every
// Interval (1 s). Parsed files are cached by (mtime, size).
//
// Liveness has two speeds. Every AliveEvery (5 s) each live session's pid is checked to
// still exist (one kill(pid, 0), no file read). Every ProbeEvery (60 s), and at once when its
// file changes, a session is fully re-verified: /proc/<pid>/stat start time, "is claude", and a
// connect to its messaging socket. With 5,000 local sessions the old 5 s full check alone
// cost 12% of a CPU (docs/PERFORMANCE.md, finding 3).
//
// While the watch is active nothing is polled between these passes: every Interval a look at
// three numbers decides whether a pass is due (see due), which wakes nothing (PRD-40).
//
// The scanner never opens "<pid>.<64 hex>.key" files (secrets), never deletes anything in
// ClaudeHome, never runs `claude agents`, and reads only the fields in sessionFile.
package discover

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/wheel"
)

// Defaults.
const (
	DefaultInterval     = time.Second
	DefaultGrace        = 30 * time.Second
	DefaultProbeTimeout = 200 * time.Millisecond
	DefaultProbeEvery   = time.Minute
	DefaultAliveEvery   = 5 * time.Second
	DefaultRescanEvery  = 30 * time.Second
	DefaultWorkers      = 32
)

// Config configures a Scanner. Only Registry is required.
type Config struct {
	Registry *registry.Registry
	Machine  string // default Registry.Machine()

	ClaudeHome string // default ~/.claude; sessions live in <ClaudeHome>/sessions

	Interval     time.Duration // poll period, default 1s
	Grace        time.Duration // non-bg sessions are removed this long after vanishing, default 30s
	ProbeTimeout time.Duration // connect probe timeout, default 200ms
	ProbeEvery   time.Duration // fully re-verify a live session this often, default 60s; <0 on every scan
	AliveEvery   time.Duration // check a live session's pid still exists this often, default 5s; <0 never
	RescanEvery  time.Duration // read the whole directory this often while a watch is active, default 30s
	NoWatch      bool          // never use inotify: read the whole directory every Interval
	Workers      int           // bound on concurrent per-file checks (and so on probes), default 32

	// ExcludeCwd hides sessions whose cwd matches any filepath.Match glob (P10-R11).
	ExcludeCwd []string

	// ClaudeVersion returns the installed `claude --version`. It is called once, from Run, in
	// its own goroutine. nil skips that check. Session files carry their own "version",
	// which is checked as well.
	ClaudeVersion func() (string, error)

	Logger *slog.Logger

	// Test seams.
	Now      func() time.Time // default time.Now
	ProcRoot string           // default /proc
	// IsClaude overrides the "is this pid a claude process" check (default: look at
	// <ProcRoot>/<pid>/exe and cmdline). Tests use it because the test binary is not claude.
	IsClaude func(pid int) bool
	// watch replaces newWatcher.
	watch func(dir string) (watcher, error)
}

// Scanner is safe for concurrent use; ScanOnce calls are serialised.
type Scanner struct {
	cfg Config
	log *slog.Logger
	dir string

	mu       sync.Mutex    // serialises scans
	lastFull time.Time     // last whole-directory read
	lastPass time.Time     // last pass that checked every pid (Config.AliveEvery)
	early    time.Duration // how much too early this pass makes the full checks that come before the next one
	recheck  bool          // a pid was gone: look again at the next Interval
	own      string        // the digest of our entities before the last pass
	dirty    bool          // a file came, went or changed since the last reconciliation
	waiting  bool          // a session that has gone is in its grace
	agreed   string        // the digest of our entities before the last reconciliation
	order    []*fileState  // s.files sorted by name; nil when the set changed
	files    map[int]*fileState
	tracked  map[entity.ID]*trackedSession
	mine     map[entity.ID]bool // entities this scanner created itself
	warnVer  map[string]bool
	warnKind map[string]bool

	seen atomic.Uint64             // registry version before the last pass
	next atomic.Pointer[time.Time] // a pass is due then; nil: at the next Interval
}

// fileState caches what is known about one <pid>.json. Each is touched by one goroutine
// at a time (the worker handling that file, or the scan goroutine between phases).
type fileState struct {
	name  string
	mtime time.Time
	size  int64

	sf       sessionFile
	parseErr error
	needRead bool // the file changed since it was last read
	warned   bool // the parse error was logged

	ticks     uint64 // /proc stat start time seen when last verified
	haveTicks bool
	claudeOK  bool
	probedAt  time.Time
	staggered bool
	probeOK   bool

	live       bool
	lastReason string
	reason     string // why not live

	id   entity.ID // entity id, set once registered
	regd bool      // registered, and nothing has changed since
}

type trackedSession struct {
	role    entity.Role
	missing time.Time // zero while live
}

// New validates cfg and returns a Scanner. It does not touch the file system.
func New(cfg Config) (*Scanner, error) {
	if cfg.Registry == nil {
		return nil, errors.New("discover: Config.Registry is required")
	}
	if cfg.Machine == "" {
		cfg.Machine = cfg.Registry.Machine()
	}
	if !entity.ValidMachine(cfg.Machine) {
		return nil, entity.ErrBadMachine
	}
	if cfg.ClaudeHome == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		cfg.ClaudeHome = filepath.Join(h, ".claude")
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.Grace <= 0 {
		cfg.Grace = DefaultGrace
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = DefaultProbeTimeout
	}
	if cfg.ProbeEvery == 0 {
		cfg.ProbeEvery = DefaultProbeEvery
	}
	if cfg.AliveEvery == 0 {
		cfg.AliveEvery = DefaultAliveEvery
	}
	if cfg.RescanEvery <= 0 {
		cfg.RescanEvery = DefaultRescanEvery
	}
	if cfg.Workers <= 0 {
		cfg.Workers = DefaultWorkers
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.watch == nil {
		cfg.watch = newWatcher
	}
	if cfg.ProcRoot == "" {
		cfg.ProcRoot = "/proc"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Scanner{
		cfg:      cfg,
		log:      cfg.Logger,
		dir:      filepath.Join(cfg.ClaudeHome, "sessions"),
		files:    map[int]*fileState{},
		tracked:  map[entity.ID]*trackedSession{},
		mine:     map[entity.ID]bool{},
		warnVer:  map[string]bool{},
		warnKind: map[string]bool{},
	}, nil
}

// Run scans until ctx is done. It scans once at once, so a session that is already running
// is registered without waiting a period. Then each Interval, and soon after the watch reports
// a change, it re-reads the changed files (or the whole directory, see the package comment),
// checks liveness and reconciles the registry.
func (s *Scanner) Run(ctx context.Context) {
	if s.cfg.ClaudeVersion != nil {
		go s.CheckVersion()
	}
	var w watcher
	defer func() {
		if w != nil {
			w.Close()
		}
	}()
	tick := make(chan struct{}, 1)
	defer wheel.Every(s.cfg.Interval, func() {
		if s.due() {
			select {
			case tick <- struct{}{}:
			default:
			}
		}
	})()
	for {
		var names []string
		full := true
		if w != nil && w.Replaced() {
			w.Close()
			w = nil
		}
		if w == nil && !s.cfg.NoWatch {
			// Watch before reading the directory, so no change falls between the two.
			w, _ = s.cfg.watch(s.dir)
		} else if w != nil {
			var overflow, lost bool
			names, overflow, lost = w.Take()
			if lost {
				w.Close()
				w, _ = s.cfg.watch(s.dir)
			}
			full = overflow || lost || w == nil || s.cfg.Now().Sub(s.lastFullTime()) >= s.cfg.RescanEvery-min(s.cfg.Interval, s.cfg.RescanEvery/4)
		}
		if full || len(names) > 0 || s.wanted() {
			if err := s.scan(ctx, full, names); err != nil && ctx.Err() == nil {
				s.log.Warn("discover: scan failed", "dir", s.dir, "err", err)
				s.next.Store(nil)
			}
		}
		if w == nil {
			s.next.Store(nil) // no watch: poll
		}
		var changed <-chan struct{}
		if w != nil {
			changed = w.C()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
		case <-changed:
			// A session file is usually written in several steps: let them land, then
			// read it once.
			select {
			case <-ctx.Done():
				return
			case <-time.After(watchSettle):
			}
		}
	}
}

// due reports whether a pass should not wait for another Interval. It runs on the wheel: no locks, no I/O.
func (s *Scanner) due() bool {
	next := s.next.Load()
	return next == nil || !s.cfg.Now().Before(*next) || s.cfg.Registry.Snapshot().Version != s.seen.Load()
}

// wanted is due without the changes to the registry that do not concern us: other machines' sessions. An entity of
// ours that somebody removed is registered again when its session lives.
func (s *Scanner) wanted() bool {
	if next := s.next.Load(); next == nil || !s.cfg.Now().Before(*next) {
		return true
	}
	v := s.cfg.Registry.Snapshot().Version
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.Registry.Tally()[s.cfg.Machine].Digest != s.own {
		return true
	}
	s.seen.Store(v)
	return false
}

// plan sets when the next pass is due. Checks may come early by as much as the wheel is coarse, so that they never come
// late; an entity's grace is never cut short.
func (s *Scanner) plan() {
	if s.recheck || s.cfg.ProbeEvery < 0 || s.cfg.AliveEvery < 0 {
		s.next.Store(nil)
		return
	}
	next := s.lastFull.Add(s.cfg.RescanEvery - min(s.cfg.Interval, s.cfg.RescanEvery/4))
	if len(s.files) > 0 {
		if t := s.lastPass.Add(s.cfg.AliveEvery - s.coarse()); t.Before(next) {
			next = t
		}
	}
	if s.waiting {
		for _, t := range s.tracked {
			if !t.missing.IsZero() && t.missing.Add(s.cfg.Grace).Before(next) {
				next = t.missing.Add(s.cfg.Grace)
			}
		}
	}
	s.next.Store(&next)
}

func (s *Scanner) coarse() time.Duration { return min(s.cfg.Interval, s.cfg.AliveEvery/4) }

// watchSettle is how long a change reported by the watch is left to settle before the scan.
const watchSettle = 10 * time.Millisecond

// watcher names the entries of the sessions directory that changed (inotify on Linux).
type watcher interface {
	C() <-chan struct{}                      // signalled after a change
	Take() (names []string, full, lost bool) // the changed names since the last Take
	Replaced() bool                          // the path names another directory now
	Close()
}

func (s *Scanner) lastFullTime() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastFull
}

// CheckVersion runs the injected ClaudeVersion and warns if it is outside the tested range
// (P10-R8). It never fails the scanner.
func (s *Scanner) CheckVersion() {
	if s.cfg.ClaudeVersion == nil {
		return
	}
	v, err := s.cfg.ClaudeVersion()
	if err != nil {
		s.log.Warn("discover: cannot determine claude version", "err", err)
		return
	}
	s.noteVersion(v, "claude --version")
}

func (s *Scanner) noteVersion(v, source string) {
	in, ok := InTestedRange(v)
	switch {
	case !ok:
		s.log.Warn("discover: unparseable claude version", "version", v, "source", source)
	case !in:
		s.log.Warn("discover: claude version outside the tested range; session discovery may misbehave",
			"version", v, "source", source, "tested", TestedMin+"-"+TestedMax)
	}
}

// ScanOnce performs one full scan: it reads the directory, checks liveness of every
// session file, then reconciles the registry.
func (s *Scanner) ScanOnce(ctx context.Context) error { return s.scan(ctx, true, nil) }

// scan reads the whole directory (full) or only the named entries, checks the liveness of
// every known session file and reconciles the registry.
func (s *Scanner) scan(ctx context.Context, full bool, names []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Now()
	s.seen.Store(s.cfg.Registry.Snapshot().Version)
	s.own = s.cfg.Registry.Tally()[s.cfg.Machine].Digest
	s.recheck, s.early = false, 0
	pids := s.cfg.AliveEvery >= 0 && now.Sub(s.lastPass) >= s.cfg.AliveEvery-s.coarse()
	if pids {
		s.lastPass = now
		s.early = min(s.cfg.AliveEvery, max(s.cfg.ProbeEvery, 0)/4)
	}

	if full {
		ents, err := os.ReadDir(s.dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			// Unknown state: do not mark anything stopped or removed on a failed read.
			return err
		}
		s.lastFull = now
		// Phase 1 (serial): pick candidate files by name and refresh the (mtime, size) cache.
		// Files not named "<pid>.json" are never touched, in particular "*.key".
		seen := make(map[int]bool, len(ents))
		for _, de := range ents {
			pid, ok := sessionFilePID(de.Name())
			if !ok || de.IsDir() {
				continue
			}
			info, err := de.Info()
			if err != nil {
				continue // vanished between ReadDir and lstat
			}
			seen[pid] = true
			s.refresh(pid, de.Name(), info)
		}
		for pid := range s.files {
			if !seen[pid] {
				delete(s.files, pid)
				s.order, s.dirty = nil, true
			}
		}
	} else {
		for _, name := range names {
			pid, ok := sessionFilePID(name)
			if !ok {
				continue
			}
			info, err := os.Lstat(filepath.Join(s.dir, name))
			if err != nil || info.IsDir() {
				if fsd := s.files[pid]; fsd != nil && fsd.name == name {
					delete(s.files, pid)
					s.order, s.dirty = nil, true
				}
				continue
			}
			s.refresh(pid, name, info)
		}
	}
	// In directory order, as ReadDir gives it, so "keep the first" of two files that claim
	// one session id picks the same file whichever way the scan was started.
	if s.order == nil {
		s.order = make([]*fileState, 0, len(s.files))
		for _, fsd := range s.files {
			s.order = append(s.order, fsd)
		}
		sort.Slice(s.order, func(i, j int) bool { return s.order[i].name < s.order[j].name })
	}
	work := s.order

	// Phase 2 (bounded pool): liveness. Each worker owns one fileState.
	s.checkAll(ctx, work, now, pids)
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if s.unchanged(work) {
		s.plan()
		return nil
	}
	s.agreed, s.dirty = s.own, false

	// Phase 3 (serial): reconcile.
	liveIDs := make(map[entity.ID]bool, len(work))
	for _, fsd := range work {
		if fsd.parseErr != nil {
			if !fsd.warned {
				fsd.warned = true
				s.log.Warn("discover: ignoring unreadable session file", "file", fsd.name, "err", fsd.parseErr)
			}
			continue
		}
		if !fsd.live {
			fsd.regd = false
			if fsd.reason != fsd.lastReason {
				s.log.Debug("discover: session not live", "file", fsd.name, "reason", fsd.reason)
			}
			fsd.lastReason = fsd.reason
			continue
		}
		fsd.lastReason = ""
		if fsd.regd { // unchanged since registered: only confirm the entity is still there
			if _, ok := s.cfg.Registry.Get(fsd.id); ok {
				liveIDs[fsd.id] = true
				if t := s.tracked[fsd.id]; t != nil {
					t.missing = time.Time{}
				}
				continue
			}
		}
		id, err := entity.MakeID(s.cfg.Machine, fsd.sf.short)
		if err != nil {
			s.log.Warn("discover: bad entity id", "file", fsd.name, "err", err)
			continue
		}
		if liveIDs[id] {
			s.log.Debug("discover: duplicate session id, keeping the first", "file", fsd.name, "id", id)
			continue
		}
		liveIDs[id] = true
		s.register(id, &fsd.sf)
		fsd.id, fsd.regd = id, true
		if _, ok := s.cfg.Registry.Get(id); !ok {
			s.recheck = true // it was refused: try again
		}
	}
	s.reap(liveIDs, now)
	s.plan()
	return nil
}

// unchanged reports that there is nothing to reconcile, which is so in nearly every pass: every file has the verdict that
// the registry was last brought in line with, and nobody has touched our entities since.
func (s *Scanner) unchanged(work []*fileState) bool {
	if s.dirty || s.waiting || s.recheck || s.own != s.agreed {
		return false
	}
	for _, fsd := range work {
		if fsd.live != fsd.regd || !fsd.live && fsd.parseErr == nil && fsd.reason != fsd.lastReason {
			return false
		}
	}
	return true
}

// refresh records what lstat says about <pid>.json and re-reads it when it changed.
func (s *Scanner) refresh(pid int, name string, info fs.FileInfo) {
	fsd := s.files[pid]
	if fsd == nil || fsd.name != name {
		fsd = &fileState{name: name}
		s.files[pid] = fsd
		s.order, s.dirty = nil, true
	}
	if !fsd.mtime.Equal(info.ModTime()) || fsd.size != info.Size() || fsd.sf.SessionID == "" && fsd.parseErr == nil {
		fsd.mtime, fsd.size = info.ModTime(), info.Size()
		fsd.needRead = true                                                   // read and parsed by a check worker, in parallel
		fsd.haveTicks, fsd.claudeOK, fsd.probedAt = false, false, time.Time{} // new content: re-verify
		fsd.staggered, fsd.regd = false, false
		s.dirty = true
	}
}

// alone is how long the liveness checks run in one goroutine before others help. The ordinary ones take microseconds,
// which many goroutines only make dearer; they are for sessions that hang and for the first scan of thousands.
const alone = 20 * time.Millisecond

// checkAll runs the liveness checks on a pool of at most cfg.Workers goroutines.
func (s *Scanner) checkAll(ctx context.Context, all []*fileState, now time.Time, pids bool) {
	// Most files need no full check: decide those here, without a goroutine hand-off.
	var work []*fileState
	for _, fsd := range all {
		if s.needFull(fsd, now) {
			work = append(work, fsd)
			continue
		}
		s.check(ctx, fsd, now)
		// Between full checks, a cheap test that the process still exists: a session that
		// died without removing its file is gone within AliveEvery, not ProbeEvery.
		if pids && fsd.live && !pidAlive(s.cfg.ProcRoot, fsd.sf.PID) {
			fsd.live, fsd.reason = false, "pid gone"
			fsd.haveTicks = false // the next scan verifies it in full
			s.recheck = true
		}
	}
	n := s.cfg.Workers
	if n > len(work) {
		n = len(work)
	}
	if n == 0 {
		return
	}
	var at atomic.Int64
	run := func() {
		for i := at.Add(1); int(i) <= len(work); i = at.Add(1) {
			s.check(ctx, work[i-1], now)
		}
	}
	if n == 1 {
		run()
		return
	}
	var wg sync.WaitGroup
	helped := make(chan struct{})
	help := time.AfterFunc(alone, func() {
		for i := 1; i < n; i++ {
			wg.Go(run)
		}
		close(helped)
	})
	run()
	if !help.Stop() {
		<-helped
		wg.Wait()
	}
}

// check decides liveness (P10-R2), cheapest test first:
//
// A full check (first sight, file changed, then every ProbeEvery) does:
//
//  1. the pid exists and /proc/<pid>/stat field 22 (process start time, clock ticks since
//     boot) equals the file's procStart. If procStart is absent the comparison is skipped;
//     if it is present and not a number or not equal, the pid was reused.
//  2. the process is claude (see looksLikeClaude), checked when the process identity
//     changes;
//  3. the messaging socket accepts a connection: connect then close at once, no bytes
//     written.
//
// Between full checks the cached verdict is reused, so a reused pid or a dead socket is noticed
// within ProbeEvery, or at once if the file itself changes. checkAll looks for vanished processes.
func (s *Scanner) check(ctx context.Context, fsd *fileState, now time.Time) {
	if fsd.needRead {
		fsd.sf, fsd.parseErr = readSessionFile(s.dir, fsd.name)
		fsd.needRead = false
	}
	fsd.live, fsd.reason = false, ""
	if fsd.parseErr != nil {
		fsd.reason = "unparseable"
		return
	}
	sf := &fsd.sf
	if sf.MessagingSocketPath == "" {
		fsd.reason = "no messaging socket"
		return
	}
	if s.excluded(sf.Cwd) {
		fsd.reason = "excluded by cwd"
		return
	}
	// Steady state: between full verifications the cached verdict stands and no /proc or
	// socket call is made here. Each file is fully re-verified every ProbeEvery (staggered by
	// pid, so a pass re-checks a twelfth of them) and at once when its file changes.
	if !s.needFull(fsd, now) {
		fsd.live = fsd.claudeOK && fsd.probeOK
		if !fsd.live {
			fsd.reason = "failed the last full check"
			return
		}
		return
	}
	ticks, err := procStartTicks(s.cfg.ProcRoot, sf.PID)
	switch {
	case errors.Is(err, errUnsupported):
		if !pidAlive(s.cfg.ProcRoot, sf.PID) {
			fsd.reason = "pid gone"
			return
		}
	case err != nil:
		fsd.reason = "pid gone"
		return
	default:
		if ps := strings.TrimSpace(string(sf.ProcStart)); ps != "" {
			want, perr := strconv.ParseUint(ps, 10, 64)
			if perr != nil || want != ticks {
				fsd.reason = "pid reused (procStart mismatch)"
				fsd.claudeOK, fsd.probeOK = false, false
				fsd.ticks, fsd.haveTicks, fsd.probedAt = ticks, true, now
				return
			}
		}
	}
	if !fsd.haveTicks || fsd.ticks != ticks {
		fsd.claudeOK = s.isClaude(sf.PID)
	}
	fsd.ticks, fsd.haveTicks = ticks, true
	if !fsd.claudeOK {
		fsd.reason = "not a claude process"
		fsd.probeOK, fsd.probedAt = false, now
		return
	}
	fsd.probeOK = s.probe(ctx, sf.MessagingSocketPath)
	fsd.probedAt = now
	if s.cfg.ProbeEvery > 0 && !fsd.staggered {
		// Spread the periodic full checks: the first re-check of each file comes after a
		// pid-dependent fraction of ProbeEvery, so 1000 sessions found at once are not all
		// re-probed in the same scan.
		fsd.staggered = true
		fsd.probedAt = now.Add(-time.Duration(int64(sf.PID)%1000) * s.cfg.ProbeEvery / 1000)
	}
	if !fsd.probeOK {
		fsd.reason = "messaging socket refused the connection"
		return
	}
	fsd.live = true
}

// needFull reports whether fsd is due a full verification: first sight, a changed file, a
// failed cheap check, or ProbeEvery since the last one.
func (s *Scanner) needFull(fsd *fileState, now time.Time) bool {
	if fsd.needRead {
		return true
	}
	if fsd.parseErr != nil || fsd.sf.MessagingSocketPath == "" {
		return false
	}
	return !fsd.haveTicks || fsd.probedAt.IsZero() || s.cfg.ProbeEvery < 0 || now.Sub(fsd.probedAt) >= s.cfg.ProbeEvery-s.early
}

func (s *Scanner) isClaude(pid int) bool {
	if s.cfg.IsClaude != nil {
		return s.cfg.IsClaude(pid)
	}
	return procIsClaude(s.cfg.ProcRoot, pid)
}

func (s *Scanner) excluded(cwd string) bool {
	for _, g := range s.cfg.ExcludeCwd {
		if ok, _ := filepath.Match(g, cwd); ok {
			return true
		}
	}
	return false
}

// probe connects to the UDS and closes it without writing (see dialProbe). The timeout is
// ProbeTimeout (200 ms), which bounds a session whose accept backlog is full.
func (s *Scanner) probe(ctx context.Context, path string) bool {
	return dialProbe(ctx, path, s.cfg.ProbeTimeout)
}

// register creates or updates the entity for one live session.
func (s *Scanner) register(id entity.ID, sf *sessionFile) {
	if in, ok := InTestedRange(sf.Version); sf.Version != "" && !(in && ok) && !s.warnVer[sf.Version] {
		s.warnVer[sf.Version] = true
		s.noteVersion(sf.Version, "session file")
	}
	role := s.roleOf(sf.Kind)
	label := labelOf(sf.Name)
	status := statusOf(sf.Status)
	reg := s.cfg.Registry

	cur, exists := reg.Get(id)
	if !exists {
		e := entity.Entity{
			ID: id, Machine: s.cfg.Machine, Role: role, Label: label,
			SessionID: sf.SessionID, PID: sf.PID, Socket: sf.MessagingSocketPath,
			Cwd: sf.Cwd, Name: sf.Name, Status: status,
		}
		s.putWithAlias(&e, sf)
		s.mine[id] = true
		s.tracked[id] = &trackedSession{role: role}
		return
	}

	// An entity already in the registry. If this scanner did not create it, or it carries
	// an RSAP label, the spawner owns it (PRD-10 P10-R6): only Status, PID and Socket are
	// merged, plus fields that are still empty. Alias, Parent, Label and the rest stay.
	if cur.MovedTo() != "" {
		return // the last trace of a session that lives on another machine
	}
	e := *cur
	e.Status, e.PID, e.Socket = status, sf.PID, sf.MessagingSocketPath
	if e.SessionID == "" {
		e.SessionID = sf.SessionID
	}
	if e.Cwd == "" {
		e.Cwd = sf.Cwd
	}
	if e.Name == "" {
		e.Name = sf.Name
	}
	if s.mine[id] && label == entity.LabelNone {
		e.Cwd, e.Name = sf.Cwd, sf.Name
	}
	if e != *cur {
		if err := reg.Put(e); err != nil {
			s.log.Warn("discover: cannot update entity", "id", id, "err", err)
		}
	}
	if t := s.tracked[id]; t != nil {
		t.missing = time.Time{}
	} else {
		s.tracked[id] = &trackedSession{role: cur.Role}
	}
}

// roleOf maps the file's kind to a role. "interactive" is foreground. Everything else is
// treated as background-like; kinds other than bg/background are logged once.
func (s *Scanner) roleOf(kind string) entity.Role {
	switch kind {
	case "interactive":
		return entity.RoleFG
	case "bg", "background":
		return entity.RoleBG
	}
	if !s.warnKind[kind] {
		s.warnKind[kind] = true
		s.log.Warn("discover: unknown session kind, treating as background", "kind", kind)
	}
	return entity.RoleBG
}

func labelOf(name string) entity.Label {
	switch {
	case strings.HasPrefix(name, "[LOCAL]"):
		return entity.LabelLocal
	case strings.HasPrefix(name, "[REMOTE]"):
		return entity.LabelRemote
	}
	return entity.LabelNone
}

// statusOf maps Claude's status. "busy" and "idle" are the observed values; anything else
// that is live (for example a session waiting on a prompt) is reported idle.
func statusOf(s string) entity.Status {
	switch s {
	case "busy":
		return entity.StatusBusy
	case "starting":
		return entity.StatusStarting
	}
	return entity.StatusIdle
}

// maxAliasTries is how many suffixes are attempted before giving up on an alias.
const maxAliasTries = 8

// putWithAlias assigns an auto alias, retrying with another suffix on ErrAliasTaken. If no
// alias can be had the entity is registered without one (aliases are optional). Once an
// alias is assigned the scanner never changes it.
func (s *Scanner) putWithAlias(e *entity.Entity, sf *sessionFile) {
	hex := strings.ReplaceAll(sf.SessionID, "-", "")
	for try := 0; try < maxAliasTries; try++ {
		e.Alias = autoAlias(s.cfg.Machine, sf.Cwd, hex, try)
		err := s.cfg.Registry.Put(*e)
		if err == nil {
			return
		}
		if !errors.Is(err, registry.ErrAliasTaken) {
			s.log.Warn("discover: cannot register entity", "id", e.ID, "err", err)
			return
		}
	}
	s.log.Warn("discover: alias taken, registering without one", "id", e.ID)
	e.Alias = ""
	if err := s.cfg.Registry.Put(*e); err != nil {
		s.log.Warn("discover: cannot register entity", "id", e.ID, "err", err)
	}
}

// autoAlias builds "<machine>-<cwd basename>-<4 hex>" (P10-R5). Attempt n takes the n-th
// 4-hex window of the session UUID. The result always satisfies entity.ValidAlias.
func autoAlias(machine, cwd, hex string, try int) string {
	suffix := "0000"
	if len(hex) >= 4*(try+1) {
		suffix = hex[4*try : 4*try+4]
	} else if len(hex) >= 4 {
		suffix = hex[:4]
	}
	base := sanitize(filepath.Base(filepath.Clean(cwd)))
	if cwd == "" || base == "" {
		base = "session"
	}
	// Total length is capped at 32 by the alias grammar: machine + "-" + base + "-" + 4.
	room := 32 - len(machine) - 2 - 4
	if room < 1 {
		machine = machine[:max(1, len(machine)+room-1)]
		room = 1
	}
	if len(base) > room {
		base = strings.TrimRight(base[:room], "-_")
		if base == "" {
			base = "s"
		}
	}
	a := machine + "-" + base + "-" + suffix
	if entity.ValidAlias(a) != nil {
		a = "sess-" + suffix
	}
	return a
}

// sanitize lowercases and replaces every run of characters outside [a-z0-9_] with "-".
func sanitize(s string) string {
	var b strings.Builder
	dash := true
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			b.WriteRune(r)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// reap handles tracked sessions that are not live this scan (P10-R7): a bg session is
// marked stopped and kept; any other is removed once it has been missing for Grace.
func (s *Scanner) reap(live map[entity.ID]bool, now time.Time) {
	s.waiting = false
	for id, t := range s.tracked {
		if live[id] {
			t.missing = time.Time{}
			continue
		}
		cur, ok := s.cfg.Registry.Get(id)
		if !ok { // removed by someone else
			delete(s.tracked, id)
			delete(s.mine, id)
			continue
		}
		if t.role == entity.RoleBG {
			if cur.Status != entity.StatusStopped {
				if err := s.cfg.Registry.SetStatus(id, entity.StatusStopped); err != nil {
					s.log.Warn("discover: cannot mark stopped", "id", id, "err", err)
				}
			}
			t.missing = time.Time{}
			delete(s.tracked, id) // re-tracked if it comes back
			continue
		}
		if t.missing.IsZero() {
			t.missing, s.waiting = now, true
			continue
		}
		s.waiting = true
		if now.Sub(t.missing) >= s.cfg.Grace {
			if err := s.cfg.Registry.Remove(id); err != nil && !errors.Is(err, registry.ErrNotFound) {
				s.log.Warn("discover: cannot remove", "id", id, "err", err)
			}
			delete(s.tracked, id)
			delete(s.mine, id)
		}
	}
}
