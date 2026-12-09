//go:build linux

package inventory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHost is a copy of testdata/host in a temp dir that tests can rewrite, with a fake
// clock.
type fakeHost struct {
	t    *testing.T
	proc string
	cg   string
	mu   sync.Mutex
	now  time.Time
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	d := t.TempDir()
	h := &fakeHost{t: t, proc: filepath.Join(d, "proc"), cg: filepath.Join(d, "cgroup"), now: time.Unix(1_800_000_000, 0)}
	os.MkdirAll(filepath.Join(h.proc, "self"), 0o755)
	os.MkdirAll(h.cg, 0o755)
	for _, f := range []string{"meminfo", "loadavg", "uptime", "stat"} {
		if err := os.WriteFile(filepath.Join(h.proc, f), fixture(t, "host", "proc", f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(h.proc, "self", "cgroup"), []byte("0::/\n"), 0o644)
	return h
}

func (h *fakeHost) Now() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.now }
func (h *fakeHost) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}
func (h *fakeHost) write(name, s string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.proc, name), []byte(s), 0o644); err != nil {
		h.t.Fatal(err)
	}
}
func (h *fakeHost) load(l float64) { h.write("loadavg", fmt.Sprintf("%.2f 0.58 0.71 1/1 1\n", l)) }
func (h *fakeHost) availKB(kb uint64) {
	h.write("meminfo", fmt.Sprintf("MemTotal: 67108864 kB\nMemAvailable: %d kB\nSwapTotal: 0 kB\nSwapFree: 0 kB\n", kb))
}

func (h *fakeHost) sampler(sessions *int) *Sampler {
	return New(Config{Name: "m", ProcRoot: h.proc, CgroupRoot: h.cg, WorkDir: h.t.TempDir(), Now: h.Now,
		Sessions: func() SessionCounts { return SessionCounts{Idle: *sessions} }})
}

func drain(ch <-chan Record) (n int) {
	for {
		select {
		case <-ch:
			n++
		default:
			return
		}
	}
}

func TestSubscribeOnlyOnThresholdChange(t *testing.T) {
	h := newFakeHost(t)
	sess := 1
	s := h.sampler(&sess)
	ch, cancel := s.Subscribe()
	defer cancel()
	if drain(ch) != 1 {
		t.Fatal("Subscribe must deliver the current record at once")
	}
	step := func(wantPub bool, what string) {
		t.Helper()
		h.advance(2 * time.Second)
		if _, pub := s.Step(); pub != wantPub {
			t.Fatalf("%s: published=%v, want %v", what, pub, wantPub)
		}
		if got := drain(ch); (got == 1) != wantPub || got > 1 {
			t.Fatalf("%s: channel got %d records, want published=%v", what, got, wantPub)
		}
	}
	step(false, "nothing changed")
	h.load(0.42 + 0.20) // < 0.25
	step(false, "load +0.20")
	h.load(0.42 + 0.30) // > 0.25 against last PUBLISHED value 0.42
	step(true, "load +0.30")
	h.availKB(34603008 - 100*1024) // 100 MiB of 64 GiB = 0.15%
	step(false, "ram -0.15%")
	h.availKB(34603008 - 2*1024*1024) // 2 GiB of 64 GiB = 3.1%
	step(true, "ram -3.1%")
	sess = 2
	step(true, "session count changed")
	step(false, "quiet again")
}

func TestSubscribeHeartbeatEvery30s(t *testing.T) {
	h := newFakeHost(t)
	sess := 0
	s := h.sampler(&sess)
	ch, cancel := s.Subscribe()
	defer cancel()
	drain(ch)
	published := 0
	for i := 0; i < 16; i++ { // 32 s in 2 s steps, nothing changing
		h.advance(2 * time.Second)
		if _, pub := s.Step(); pub {
			published++
			if i != 14 { // the 15th step is t=30s
				t.Fatalf("heartbeat at step %d, want step 14 (t=30s)", i)
			}
		}
	}
	if published != 1 || drain(ch) != 1 {
		t.Fatalf("published %d times in 32s, want exactly one heartbeat", published)
	}
}

func TestSubscribeSlowReaderSeesLatest(t *testing.T) {
	h := newFakeHost(t)
	sess := 0
	s := h.sampler(&sess)
	ch, cancel := s.Subscribe()
	for i := 1; i <= 5; i++ {
		sess = i
		h.advance(time.Second)
		s.Step()
	}
	r := <-ch
	if r.Sessions.Total() != 5 || drain(ch) != 0 {
		t.Fatalf("slow reader must see only the latest record, got sessions=%d", r.Sessions.Total())
	}
	cancel()
	if _, ok := <-ch; ok {
		t.Fatal("cancel must close the channel")
	}
	cancel() // idempotent
	sess = 9
	s.Step() // must not panic or block with no subscribers
}

func TestRunUsesInjectedTicker(t *testing.T) {
	h := newFakeHost(t)
	sess := 0
	tick := make(chan time.Time)
	cfg := Config{Name: "m", ProcRoot: h.proc, CgroupRoot: h.cg, WorkDir: t.TempDir(), Now: h.Now,
		Sessions:  func() SessionCounts { return SessionCounts{Idle: sess} },
		NewTicker: func(time.Duration) (<-chan time.Time, func()) { return tick, func() {} }}
	s := New(cfg)
	ch, cancel := s.Subscribe()
	defer cancel()
	drain(ch)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	sess = 4
	tick <- h.Now()
	select {
	case r := <-ch:
		if r.Sessions.Total() != 4 {
			t.Fatal(r.Sessions)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no publication after a tick with changed sessions")
	}
	stop()
	<-done
}

func TestCPUUtilisation(t *testing.T) {
	h := newFakeHost(t)
	sess := 0
	s := h.sampler(&sess)
	if s.Current().CPUUtilPct != -1 {
		t.Fatal("utilisation is -1 until two samples exist")
	}
	// Second sample against the fixture (total 9000, idle+iowait 7300):
	h.write("stat", "cpu  1600 100 700 7700 600 0 100 100 0 0\ncpu0 1 1 1 1 1 0 0 0 0 0\n")
	h.advance(2 * time.Second)
	r, _ := s.Step()
	// total = 1600+100+700+7700+600+0+100+100 = 10900 (+1900); idle = 7700+600 = 8300 (+1000)
	if want := 100 * 900.0 / 1900.0; !near(r.CPUUtilPct, want) {
		t.Fatalf("util %v, want %v", r.CPUUtilPct, want)
	}
}

func TestClaudeVersionIsCachedForTTL(t *testing.T) {
	h := newFakeHost(t)
	calls := 0
	s := New(Config{Name: "m", ProcRoot: h.proc, CgroupRoot: h.cg, WorkDir: t.TempDir(), Now: h.Now,
		Claude: func() (string, error) { calls++; return "2.1.336", nil }})
	for i := 0; i < 10; i++ {
		h.advance(2 * time.Second)
		s.Step()
	}
	if calls != 1 || !s.Current().ClaudeInstalled || s.Current().ClaudeVersion != "2.1.336" {
		t.Fatalf("calls=%d %+v", calls, s.Current())
	}
	h.advance(6 * time.Minute)
	s.Step()
	if calls != 2 {
		t.Fatalf("calls=%d after TTL", calls)
	}
}

func TestSamplerNeverRunsClaude(t *testing.T) {
	// The sampler has no exec path: guard against one being added.
	for _, f := range []string{"sampler.go", "host_linux.go", "parse.go", "record.go", "disk_linux.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"os/exec", "claude agents"} {
			if containsLine(string(b), bad) {
				t.Errorf("%s mentions %q in code", f, bad)
			}
		}
	}
}

// containsLine reports whether any non-comment line contains s.
func containsLine(src, s string) bool {
	for _, l := range strings.Split(src, "\n") {
		tl := strings.TrimSpace(l)
		if len(tl) >= 2 && tl[:2] == "//" {
			continue
		}
		if strings.Contains(l, s) {
			return true
		}
	}
	return false
}
