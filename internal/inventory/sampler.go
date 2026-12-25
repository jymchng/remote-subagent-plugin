package inventory

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/wheel"
)

// Defaults from PRD-15 P15-R3.
const (
	DefaultInterval  = 2 * time.Second
	DefaultHeartbeat = 30 * time.Second
	DefaultClaudeTTL = 5 * time.Minute

	// Thresholds beyond which a change is worth publishing.
	RAMThreshold  = 0.02 // fraction of total RAM (available bytes)
	DiskThreshold = 0.02 // fraction of total disk (free bytes)
	LoadThreshold = 0.25 // absolute change of the 1-minute load
)

// Config configures a Sampler. The zero value is usable.
type Config struct {
	Name    string   // machine name, for Line()
	WorkDir string   // filesystem measured for disk; default ~/rsap-work (P15-R10)
	Tags    []string // operator tags
	NoAuto  bool     // see Record.NoAuto

	// Sessions returns live-session counts by status. nil means zero.
	Sessions func() SessionCounts
	// Claude returns the installed claude version, or an error if claude is not installed.
	// It is called at most once per ClaudeTTL, from the sampling goroutine, so it must
	// return promptly (cache `claude --version` yourself if it is slow). The sampler never
	// runs claude itself and never calls `claude agents`.
	Claude func() (version string, err error)

	Agents func() (list []Agent, any bool) // see Record.Agents and AnyAgent; it must not take time

	Interval  time.Duration // sample period, default 2s
	Heartbeat time.Duration // publish at least this often, default 30s
	ClaudeTTL time.Duration // default 5m

	// Test seams. Defaults: /proc, /sys/fs/cgroup, time.Now, time.NewTicker.
	ProcRoot   string
	CgroupRoot string
	Now        func() time.Time
	// NewTicker makes the channel Run waits on; stop releases it. Tests inject a channel
	// they drive by hand.
	NewTicker func(d time.Duration) (tick <-chan time.Time, stop func())
}

func (c *Config) fill() {
	if c.Interval <= 0 {
		c.Interval = DefaultInterval
	}
	if c.Heartbeat <= 0 {
		c.Heartbeat = DefaultHeartbeat
	}
	if c.ClaudeTTL <= 0 {
		c.ClaudeTTL = DefaultClaudeTTL
	}
	if c.ProcRoot == "" {
		c.ProcRoot = "/proc"
	}
	if c.CgroupRoot == "" {
		c.CgroupRoot = "/sys/fs/cgroup"
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.NewTicker == nil {
		c.NewTicker = func(d time.Duration) (<-chan time.Time, func()) {
			t := wheel.NewTicker(d)
			return t.C, t.Stop
		}
	}
	if c.WorkDir == "" {
		if h, err := os.UserHomeDir(); err == nil {
			c.WorkDir = filepath.Join(h, "rsap-work")
		} else {
			c.WorkDir = os.TempDir()
		}
	}
}

// Sampler samples the machine on a ticker. Current() is a lock-free read.
type Sampler struct {
	cfg Config
	cur atomic.Pointer[Record]

	// Owned by the sampling goroutine (Step must not run concurrently with itself).
	stepMu      sync.Mutex
	prevCPU     cpuStat
	havePrevCPU bool
	cpuUtil     float64
	lastPub     Record
	lastPubAt   time.Time
	published   bool
	claudeVer   string
	claudeOK    bool
	claudeAt    time.Time

	subMu sync.Mutex
	subs  map[uint64]chan Record
	next  uint64
}

// New creates a Sampler and takes one sample, so Current() is never empty.
func New(cfg Config) *Sampler {
	cfg.fill()
	s := &Sampler{cfg: cfg, subs: map[uint64]chan Record{}, cpuUtil: -1}
	s.Step()
	return s
}

// Current returns the latest sample. It never blocks.
func (s *Sampler) Current() Record {
	if r := s.cur.Load(); r != nil {
		return *r
	}
	return Record{}
}

// Subscribe returns a channel that receives the current record at once and then a new one
// only when it changed beyond the thresholds, or after Heartbeat without a publication.
// The channel holds one record: a slow reader sees the latest, never a backlog. Call
// cancel to release it (the channel is then closed).
func (s *Sampler) Subscribe() (<-chan Record, func()) {
	ch := make(chan Record, 1)
	s.subMu.Lock()
	id := s.next
	s.next++
	s.subs[id] = ch
	// Seed under the lock: Step also sends under it, so the one-slot channel cannot be
	// found full here and this send cannot block.
	if r := s.cur.Load(); r != nil {
		ch <- *r
	}
	s.subMu.Unlock()
	return ch, func() {
		s.subMu.Lock()
		defer s.subMu.Unlock()
		if c, ok := s.subs[id]; ok {
			delete(s.subs, id)
			close(c)
		}
	}
}

// Run samples every Interval until ctx is done.
func (s *Sampler) Run(ctx context.Context) {
	tick, stop := s.cfg.NewTicker(s.cfg.Interval)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			s.Step()
		}
	}
}

// Step takes one sample, stores it, and publishes it to subscribers if it differs enough.
// It is what the ticker calls; tests call it directly. It returns the new record and
// whether it was published.
func (s *Sampler) Step() (Record, bool) {
	s.stepMu.Lock()
	defer s.stepMu.Unlock()
	now := s.cfg.Now()
	r := s.sample(now)
	s.cur.Store(&r)
	if s.published && !s.worthPublishing(s.lastPub, r, now.Sub(s.lastPubAt)) {
		return r, false
	}
	s.published, s.lastPub, s.lastPubAt = true, r, now
	s.subMu.Lock()
	for _, ch := range s.subs {
		select { // replace a stale unread value with the new one
		case <-ch:
		default:
		}
		select {
		case ch <- r:
		default:
		}
	}
	s.subMu.Unlock()
	return r, true
}

func (s *Sampler) worthPublishing(old, cur Record, since time.Duration) bool {
	if since >= s.cfg.Heartbeat {
		return true
	}
	return changedBeyond(old, cur)
}

// changedBeyond implements P15-R3: RAM or disk moved by more than 2% of their total, the
// 1-minute load by more than 0.25, the live-session count changed, or something static
// (claude version, tags, limits) changed.
func changedBeyond(a, b Record) bool {
	if a.Sessions.Total() != b.Sessions.Total() {
		return true
	}
	if frac(a.RAMAvail, b.RAMAvail, b.RAMTotal) > RAMThreshold ||
		frac(a.DiskFree, b.DiskFree, b.DiskTotal) > DiskThreshold {
		return true
	}
	if d := a.Load1 - b.Load1; d > LoadThreshold || -d > LoadThreshold {
		return true
	}
	return a.RAMTotal != b.RAMTotal || a.CPUs != b.CPUs || a.CPULimit != b.CPULimit ||
		a.ClaudeInstalled != b.ClaudeInstalled || a.ClaudeVersion != b.ClaudeVersion ||
		!slices.Equal(a.Agents, b.Agents) || !sameStrings(a.Tags, b.Tags) || a.State != b.State
}

func frac(a, b, total uint64) float64 {
	if total == 0 {
		return 0
	}
	d := a - b
	if b > a {
		d = b - a
	}
	return float64(d) / float64(total)
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (s *Sampler) sample(now time.Time) Record {
	h := readHost(s.cfg.ProcRoot, s.cfg.CgroupRoot)
	r := Record{
		Name:        s.cfg.Name,
		State:       "up",
		SampledAt:   now.UnixMilli(),
		CPUs:        h.cpus,
		CPULimit:    h.cpuLimit,
		CPUUtilPct:  -1,
		Load1:       h.load1,
		Load5:       h.load5,
		Load15:      h.load15,
		RAMTotal:    h.memTotal,
		RAMAvail:    h.memAvail,
		MemLimit:    h.memLimit,
		SwapUsed:    h.swapUsed,
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		UptimeSec:   int64(h.uptime),
		Tags:        append([]string(nil), s.cfg.Tags...),
		NoAuto:      s.cfg.NoAuto,
		Unsupported: append([]string(nil), h.unsupported...),
		WorkDir:     s.cfg.WorkDir,
	}
	if r.CPUs == 0 {
		r.CPUs = runtime.NumCPU()
	}
	if h.haveCPU {
		if s.havePrevCPU {
			if dt := h.cpuTotal - s.prevCPU.Total; h.cpuTotal > s.prevCPU.Total && dt > 0 {
				di := h.cpuIdle - s.prevCPU.Idle
				if h.cpuIdle < s.prevCPU.Idle {
					di = 0
				}
				s.cpuUtil = 100 * float64(dt-minU(di, dt)) / float64(dt)
			}
		}
		s.prevCPU, s.havePrevCPU = cpuStat{Total: h.cpuTotal, Idle: h.cpuIdle}, true
		r.CPUUtilPct = s.cpuUtil
	}
	if total, free, ok := diskUsage(s.cfg.WorkDir); ok {
		r.DiskTotal, r.DiskFree = total, free
	} else {
		r.Unsupported = append(r.Unsupported, "disk")
	}
	if s.cfg.Sessions != nil {
		r.Sessions = s.cfg.Sessions()
	}
	if s.cfg.Claude != nil {
		if now.Sub(s.claudeAt) >= s.cfg.ClaudeTTL || s.claudeAt.IsZero() {
			v, err := s.cfg.Claude()
			s.claudeVer, s.claudeOK, s.claudeAt = v, err == nil, now
		}
		r.ClaudeInstalled, r.ClaudeVersion = s.claudeOK, s.claudeVer
	}
	if s.cfg.Agents != nil {
		r.Agents, r.AnyAgent = s.cfg.Agents()
	}
	return r
}

func minU(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}
