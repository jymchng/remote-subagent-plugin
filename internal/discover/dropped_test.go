//go:build linux

package discover

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/wheel"
)

// The tests of this file take events away on purpose and measure, on a fake clock and with the periods of the product,
// how long it takes until the passes behind the events find out (PRD-40, "What an event can miss").

// deaf is a watch that never reports anything, unless told to.
type deaf struct {
	c        chan struct{}
	overflow bool
	replaced bool
}

func (d *deaf) C() <-chan struct{} { return d.c }
func (d *deaf) Take() ([]string, bool, bool) {
	o := d.overflow
	d.overflow = false
	return nil, o, false
}
func (d *deaf) Replaced() bool { return d.replaced }
func (d *deaf) Close()         {}

type bubble struct {
	*env
	t  *testing.T
	w  *deaf
	t0 time.Time
}

// inBubble runs a scanner with the product's periods and a deaf watch on a fake clock. before runs outside of the bubble.
func inBubble(t *testing.T, mut func(*Config), f func(b *bubble)) {
	t.Helper()
	w := &deaf{c: make(chan struct{}, 1)}
	e := newEnv(t, func(c *Config) {
		c.ProbeEvery, c.Now = 0, time.Now
		c.watch = func(string) (watcher, error) { return w, nil }
		if mut != nil {
			mut(c)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		defer wheel.Swap()()
		w.c = make(chan struct{}, 1)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { e.sc.Run(ctx); close(done) }()
		defer func() { cancel(); <-done }()
		time.Sleep(3300 * time.Millisecond) // between two passes
		f(&bubble{env: e, t: t, w: w})
	})
}

// within waits until ok and fails when that takes longer than limit on the bubble's clock.
func (b *bubble) within(what string, limit time.Duration, ok func() bool) time.Duration {
	b.t.Helper()
	t0 := time.Now()
	for !ok() {
		if time.Since(t0) > limit {
			b.t.Fatalf("%s: not noticed within %v; log:\n%s", what, limit, b.log)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return time.Since(t0)
}

func (b *bubble) has(id entity.ID) func() bool {
	return func() bool { _, ok := b.reg.Get(id); return ok }
}

// quiet is a listening socket without a goroutine that accepts: that one would keep a bubble's clock from moving.
func quiet(t *testing.T, path string) net.Listener {
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func session(t *testing.T, e *env, pid int, kind string) (sess, entity.ID) {
	sock := filepath.Join(e.home, "s"+strconv.Itoa(pid)+".sock")
	quiet(t, sock)
	short := "ab" + strconv.Itoa(1000000 + pid%1000000)[1:]
	return sess{PID: pid, SessionID: short + "-0000-4000-8000-000000000001", Cwd: "/w", ProcStart: ticksOf(t, pid), Kind: kind, Socket: sock, Status: "idle"},
		entity.ID("m1/" + short)
}

// A new session file, a changed one and a removed one whose events are lost are found by the rescan, 30 s at most, as
// before.
func TestLostEvents(t *testing.T) {
	inBubble(t, nil, func(b *bubble) {
		s, id := session(b.t, b.env, os.Getpid(), "bg")
		b.write(s)
		b.within("the new file", DefaultRescanEvery, b.has(id))
		s.Status = "busy"
		b.write(s)
		b.within("the change", DefaultRescanEvery, func() bool { e, _ := b.reg.Get(id); return e.Status == entity.StatusBusy })
		_ = os.Remove(filepath.Join(b.dir, strconv.Itoa(s.PID)+".json"))
		b.within("the removal", DefaultRescanEvery, func() bool { e, _ := b.reg.Get(id); return e.Status == entity.StatusStopped })
	})
}

// A queue overflow says that events were lost: the whole directory is read at once.
func TestOverflowReadsTheDirectory(t *testing.T) {
	inBubble(t, nil, func(b *bubble) {
		s, id := session(b.t, b.env, os.Getpid(), "bg")
		b.write(s)
		b.w.overflow = true
		b.w.c <- struct{}{}
		b.within("the new file", 2*watchSettle, b.has(id))
	})
}

// A process that dies without touching its file causes no event. Its pid is gone within AliveEvery, and a foreground
// session leaves the registry after its grace, inside the 35 s of PRD-10.
func TestProcessThatDiesSilently(t *testing.T) {
	for _, kind := range []string{"bg", "interactive"} {
		pid := startProc(t)
		inBubble(t, nil, func(b *bubble) {
			s, id := session(b.t, b.env, pid, kind)
			b.write(s)
			b.within("the session", DefaultRescanEvery, b.has(id))
			time.Sleep(1700 * time.Millisecond)
			p, _ := os.FindProcess(pid)
			_ = p.Kill()
			_, _ = p.Wait()
			if kind == "bg" {
				b.within("the death", DefaultAliveEvery, func() bool { e, _ := b.reg.Get(id); return e.Status == entity.StatusStopped })
				return
			}
			took := b.within("the death", 35*time.Second, func() bool { return !b.has(id)() })
			if took < DefaultGrace-time.Second {
				b.t.Errorf("removed after %v, before its grace was over", took)
			}
		})
	}
}

// Somebody else removes the entity of a live session: no event of the directory, but the registry has changed.
func TestRemovedEntityComesBack(t *testing.T) {
	inBubble(t, nil, func(b *bubble) {
		s, id := session(b.t, b.env, os.Getpid(), "bg")
		b.write(s)
		b.within("the session", DefaultRescanEvery, b.has(id))
		time.Sleep(3 * time.Second)
		_ = b.reg.Remove(id)
		b.within("the entity", DefaultInterval, b.has(id))
	})
}

// A dead messaging socket causes no event either: the full check finds it within ProbeEvery.
func TestDeadSocketFoundByTheFullCheck(t *testing.T) {
	inBubble(t, nil, func(b *bubble) {
		pid := os.Getpid()
		sock := filepath.Join(b.home, "dying.sock")
		l := quiet(b.t, sock)
		b.write(sess{PID: pid, SessionID: "cdcdcdcd-0000-4000-8000-000000000001", Cwd: "/w", ProcStart: ticksOf(b.t, pid), Kind: "bg", Socket: sock, Status: "idle"})
		b.within("the session", DefaultRescanEvery, b.has("m1/cdcdcdcd"))
		l.Close()
		b.within("the dead socket", DefaultProbeEvery, func() bool { e, _ := b.reg.Get("m1/cdcdcdcd"); return e.Status == entity.StatusStopped })
	})
}

// Without a watch (macOS, no inotify instance left) the directory is read every Interval.
func TestPollingFindsASessionInASecond(t *testing.T) {
	inBubble(t, func(c *Config) { c.NoWatch = true }, func(b *bubble) {
		for i, pid := range []int{os.Getpid(), startProc(t)} {
			s, id := session(b.t, b.env, pid, "bg")
			b.write(s)
			b.within("session "+strconv.Itoa(i), DefaultInterval, b.has(id))
			time.Sleep(12345 * time.Millisecond)
		}
	})
}

// Other machines' sessions come and go: that is no reason for a pass.
func TestRemoteChangesCauseNoPass(t *testing.T) {
	inBubble(t, nil, func(b *bubble) {
		time.Sleep(time.Minute)
		last := b.sc.lastFullTime()
		n := 0
		for i := 0; i < 20; i++ {
			b.reg.ReplaceMachine("m2", []entity.Entity{{ID: "m2/00000001", Machine: "m2", Status: entity.StatusIdle, UpdatedAt: int64(i + 1), Name: strconv.Itoa(i)}})
			time.Sleep(time.Second)
			if b.sc.seen.Load() != b.reg.Snapshot().Version {
				n++
			}
		}
		if n > 3 {
			b.t.Errorf("the change was still unseen a second later %d times of 20", n)
		}
		if d := b.sc.lastFullTime().Sub(last); d > DefaultRescanEvery {
			b.t.Errorf("rescan after %v", d)
		}
	})
}

// The real watch: the directory does not exist at first, then a directory further up is replaced, which inotify does
// not report.
func TestDirectoryThatAppearsAndIsReplaced(t *testing.T) {
	e := newEnv(t, func(c *Config) {
		c.ProbeEvery, c.Now = time.Minute, time.Now
		c.Interval, c.AliveEvery, c.RescanEvery = 20*time.Millisecond, 50*time.Millisecond, 200*time.Millisecond
	})
	if err := os.Remove(e.dir); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.sc.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	has := func(id entity.ID) func() bool { return func() bool { _, ok := e.reg.Get(id); return ok } }
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, id := session(t, e, os.Getpid(), "bg")
	e.write(s)
	waitFor(t, "a session in the directory that was just made", 5*time.Second, has(id))

	old := e.home + ".old"
	defer os.RemoveAll(old)
	if err := os.Rename(e.home, old); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s2, id2 := session(t, e, startProc(t), "bg")
	e.write(s2)
	waitFor(t, "a session in the new directory", 5*time.Second, has(id2))
}

// A machine with a few idle sessions makes a pass every few seconds, not every second.
func TestIdlePasses(t *testing.T) {
	var passes int
	inBubble(t, nil, func(b *bubble) {
		s, id := session(b.t, b.env, os.Getpid(), "bg")
		b.write(s)
		b.within("the session", DefaultRescanEvery, b.has(id))
		last := time.Time{}
		for t0 := time.Now(); time.Since(t0) < time.Minute; time.Sleep(100 * time.Millisecond) {
			synctest.Wait()
			b.sc.mu.Lock()
			if !b.sc.lastPass.Equal(last) {
				last = b.sc.lastPass
				passes++
			}
			b.sc.mu.Unlock()
		}
	})
	if passes < 12 || passes > 17 {
		t.Errorf("%d passes in a minute, want 12 to 17", passes)
	}
}

func BenchmarkPidAlive(b *testing.B) {
	b.Run("kill", func(b *testing.B) {
		for b.Loop() {
			pidAlive("/proc", 1)
		}
	})
	b.Run("stat", func(b *testing.B) {
		for b.Loop() {
			pidAlive("/proc/", 1)
		}
	})
}

// A pass with nothing to do reconciles nothing, and everything that gives it something to do is seen.
func TestUnchanged(t *testing.T) {
	inBubble(t, nil, func(b *bubble) {
		s, id := session(t, b.env, os.Getpid(), "bg")
		b.write(s)
		b.within("the session", 31*time.Second, b.has(id))
		time.Sleep(11 * time.Second)
		steps := func() bool {
			b.sc.mu.Lock()
			defer b.sc.mu.Unlock()
			b.sc.own = b.sc.cfg.Registry.Tally()[b.sc.cfg.Machine].Digest
			return !b.sc.unchanged(b.sc.order)
		}
		if steps() {
			t.Fatal("work to do with nothing changed")
		}
		if err := b.reg.SetStatus(id, entity.StatusBusy); err != nil {
			t.Fatal(err)
		}
		if !steps() {
			t.Fatal("a change to our entity went unseen")
		}
		time.Sleep(11 * time.Second)
		if steps() {
			t.Fatal("not settled again")
		}
		b.sc.mu.Lock()
		b.sc.order[0].live = false
		b.sc.mu.Unlock()
		if !steps() {
			t.Fatal("a session that ended went unseen")
		}
	})
}

// Sessions that hang are asked at the same time, not one after the other.
func TestHungSessionsAreProbedTogether(t *testing.T) {
	e := newEnv(t)
	const n = 24
	var asked atomic.Int32
	all := make(chan struct{})
	e.sc.cfg.IsClaude = func(int) bool {
		if asked.Add(1) == n {
			close(all)
		}
		select {
		case <-all: // everybody is here
		case <-time.After(10 * time.Second):
			t.Error("the checks wait for one another")
		}
		return true
	}
	work := make([]*fileState, n)
	for i := range work {
		work[i] = &fileState{name: strconv.Itoa(i), sf: sessionFile{PID: os.Getpid(), MessagingSocketPath: "/nonexistent"}}
	}
	e.sc.checkAll(context.Background(), work, time.Now(), false)
	if asked.Load() != n {
		t.Fatalf("%d of %d checked", asked.Load(), n)
	}
}
