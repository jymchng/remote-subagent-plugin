package wheel

import (
	"math/rand/v2"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Jobs with the periods of the daemon, started at odd moments, wake the process about once a second in all, and none
// ever waits longer than its period.
func TestJobsShareWakeUpsAndAreNeverLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWheel()
		type seen struct {
			every, last, worst time.Duration
			n                  int
		}
		t0 := time.Now()
		var all []*seen
		var stops []func()
		for i, d := range []time.Duration{time.Second, time.Second, time.Second, 2 * time.Second, 2 * time.Second, 5 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second, time.Minute} {
			s := &seen{every: d, last: time.Since(t0)}
			all = append(all, s)
			stops = append(stops, w.every(d, func() {
				now := time.Since(t0)
				s.worst, s.last = max(s.worst, now-s.last), now
				s.n++
			}))
			time.Sleep(time.Duration(i) * 37 * time.Millisecond)
		}
		w.wakes.Store(0)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if n := w.wakes.Load(); n > 660 {
			t.Errorf("%d wake-ups in 10 minutes, want about one a second", n)
		}
		for _, s := range all {
			if s.worst > s.every {
				t.Errorf("a job of every %v waited %v", s.every, s.worst)
			}
			if most := int(10*time.Minute/s.every)*4/3 + 2; s.n > most {
				t.Errorf("a job of every %v ran %d times, want at most %d", s.every, s.n, most)
			}
		}
		for _, stop := range stops {
			stop()
		}
		w.wakes.Store(0)
		time.Sleep(time.Hour)
		if n := w.wakes.Load(); n != 0 {
			t.Errorf("%d wake-ups without a job", n)
		}
	})
}

func TestTicker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWheel()
		k := w.ticker(time.Second)
		t0 := time.Now()
		<-k.C
		if d := time.Since(t0); d != time.Second {
			t.Errorf("first tick after %v", d)
		}
		time.Sleep(5 * time.Second) // nobody listens: one tick is kept
		<-k.C
		select {
		case <-k.C:
			t.Error("more than one tick was kept")
		default:
		}
		k.Stop()
		select {
		case <-k.C:
			t.Error("a tick after Stop")
		case <-time.After(10 * time.Second):
		}
	})
}

// A nudge runs what is nearly due, once, and nothing else.
func TestNudge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWheel()
		var n atomic.Int32
		stop := w.every(time.Second, func() { n.Add(1) })
		defer stop()
		time.Sleep(800 * time.Millisecond)
		w.nudge()
		if n.Load() != 0 {
			t.Fatal("ran a fifth of its period too early")
		}
		time.Sleep(150 * time.Millisecond)
		w.nudge()
		w.nudge()
		if n.Load() != 1 {
			t.Fatalf("ran %d times, want once", n.Load())
		}
		time.Sleep(999 * time.Millisecond)
		if n.Load() != 1 {
			t.Fatal("the old deadline is still set")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if n.Load() != 2 {
			t.Fatal("not run a period after the nudge")
		}
	})
}

// Two machines that send each other something in a job every second end up in step: the message of one arrives when the
// other is nearly due.
func TestTwoWheelsDriftTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := newWheel(), newWheel()
		a.draw, b.draw = rand.New(rand.NewPCG(1, 1)).Int64N, rand.New(rand.NewPCG(2, 2)).Int64N
		const wire = 300 * time.Microsecond
		tell := func(w *wheel) func() {
			return func() { time.AfterFunc(wire, w.nudge) }
		}
		defer a.every(time.Second, tell(b))()
		time.Sleep(430 * time.Millisecond)
		defer b.every(time.Second, tell(a))()
		time.Sleep(10 * time.Minute)
		a.wakes.Store(0)
		b.wakes.Store(0)
		time.Sleep(100 * time.Second)
		if n := a.wakes.Load() + b.wakes.Load(); n > 115 {
			t.Errorf("%d timer wake-ups on both in 100 s, want about 100", n)
		}
	})
}

func TestAddPanicsWithoutPeriod(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("no panic")
		}
	}()
	NewTicker(0)
}

func TestPackageWheel(t *testing.T) {
	done := make(chan struct{}, 8)
	stop := Every(20*time.Millisecond, func() {
		select {
		case done <- struct{}{}:
		default:
		}
	})
	defer stop()
	k := NewTicker(20 * time.Millisecond)
	defer k.Stop()
	<-done
	<-k.C
	Nudge()
}
