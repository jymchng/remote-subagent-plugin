// Package wheel is the one timer behind the daemon's periodic jobs (PRD-40). Each job on a ticker of its own wakes the
// process at a moment of its own; here the jobs that are due at about the same time run in one wake-up.
//
// A job may run a little before its period is over, when the process is awake for another job or because a peer has just
// sent something (Nudge). It never runs later than a time.Ticker would have let it. Times are monotonic: setting the
// clock changes nothing, and the time a machine is suspended does not count, as with time.Ticker.
package wheel

import (
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

type job struct {
	every, slack time.Duration
	at           time.Duration // runs at the latest, on the wheel's clock
	c            chan time.Time
	f            func()
}

type wheel struct {
	start time.Time
	// first is the earliest time at which a job may run, so that a Nudge with nothing to do costs one load.
	first atomic.Int64
	// Atomic so that tests can count them.
	wakes atomic.Int64

	fmu sync.Mutex // held while functions run: one at a time, whoever woke the wheel

	mu    sync.Mutex
	jobs  map[*job]struct{}
	timer *time.Timer
	armed time.Duration // what timer is set to, 0: it is not
	pace  time.Duration // see lead
	beats int
	draw  func(n int64) int64
}

var std = newWheel()

// Swap gives the package a new wheel until restore is called: a test inside a synctest bubble needs one with the
// bubble's clock.
func Swap() (restore func()) {
	old := std
	std = newWheel()
	return func() { std = old }
}

func newWheel() *wheel {
	w := &wheel{start: time.Now(), jobs: map[*job]struct{}{}, draw: rand.Int64N}
	w.first.Store(math.MaxInt64)
	return w
}

// slackOf is how much too early a job may run. A long period always has room for one of the jobs that run every second.
func slackOf(d time.Duration) time.Duration {
	if d >= 5*time.Second {
		return max(d/5, time.Second)
	}
	return d / 10
}

// lead is how much sooner the timer is set for a job that had to wake the process itself, at most a sixteenth. Two
// machines that probe each other drift together this way, each at a pace that it draws anew now and then: soon the probe
// of one arrives when the other's is nearly due, and both use the wake-up.
func (w *wheel) lead() func(time.Duration) time.Duration {
	if w.beats%32 == 0 {
		w.pace = time.Duration(w.draw(256))
	}
	w.beats++
	return func(d time.Duration) time.Duration { return d * w.pace / (16 * 256) }
}

// Ticker is a time.Ticker on the wheel.
type Ticker struct {
	C <-chan time.Time
	w *wheel
	j *job
}

// NewTicker returns a ticker that ticks at least every d. As with time.Ticker, a tick that nobody has taken yet is not
// repeated.
func NewTicker(d time.Duration) *Ticker { return std.ticker(d) }

func (w *wheel) ticker(d time.Duration) *Ticker {
	c := make(chan time.Time, 1)
	return &Ticker{C: c, w: w, j: w.add(d, &job{c: c})}
}

// Stop ends the ticks. It does not close C.
func (t *Ticker) Stop() { t.w.remove(t.j) }

// Every calls f at least every d, until stop is called. Functions run one at a time and never overlap. All jobs wait for
// f: it must return at once, take no lock that is held for long, do no I/O and not call Nudge.
func Every(d time.Duration, f func()) (stop func()) { return std.every(d, f) }

func (w *wheel) every(d time.Duration, f func()) (stop func()) {
	j := w.add(d, &job{f: f})
	return func() { w.remove(j) }
}

// Nudge says that the process is awake anyway: jobs that are nearly due run now.
func Nudge() { std.nudge() }

func (w *wheel) nudge() {
	if int64(time.Since(w.start)) >= w.first.Load() {
		w.run(false)
	}
}

func (w *wheel) add(d time.Duration, j *job) *job {
	if d <= 0 {
		panic("wheel: the period must be positive")
	}
	j.every, j.slack = d, slackOf(d)
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Since(w.start)
	j.at = now + d
	// Start in step with a job that runs in the second half of the first period.
	var near time.Duration
	for o := range w.jobs {
		if o.at <= j.at && o.at >= now+d/2 {
			near = max(near, o.at)
		}
	}
	if near > 0 {
		j.at = near
	}
	w.jobs[j] = struct{}{}
	w.arm(now)
	return j
}

func (w *wheel) remove(j *job) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.jobs, j)
	w.arm(time.Since(w.start))
}

// run runs the jobs whose time has come. timer: the process is awake because of them.
func (w *wheel) run(timer bool) {
	var fs []func()
	early := func(time.Duration) time.Duration { return 0 }
	w.mu.Lock()
	t := time.Now()
	now := t.Sub(w.start)
	if timer {
		w.armed = 0
		w.wakes.Add(1)
		early = w.lead()
	}
	for j := range w.jobs {
		if now < j.at-j.slack {
			continue
		}
		j.at = now + j.every - early(j.every)
		if j.f != nil {
			fs = append(fs, j.f)
			continue
		}
		select {
		case j.c <- t:
		default:
		}
	}
	w.arm(now)
	w.mu.Unlock()
	if len(fs) == 0 {
		return
	}
	w.fmu.Lock()
	defer w.fmu.Unlock()
	for _, f := range fs {
		f()
	}
}

// arm sets the timer for the next job. w.mu is held.
func (w *wheel) arm(now time.Duration) {
	next, first := time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)
	for j := range w.jobs {
		next, first = min(next, j.at), min(first, j.at-j.slack)
	}
	w.first.Store(int64(first))
	switch {
	case len(w.jobs) == 0:
		if w.timer != nil {
			w.timer.Stop()
		}
		w.armed = 0
	case next == w.armed:
	case w.timer == nil:
		w.timer, w.armed = time.AfterFunc(next-now, func() { w.run(true) }), next
	default:
		w.timer.Reset(next - now)
		w.armed = next
	}
}
