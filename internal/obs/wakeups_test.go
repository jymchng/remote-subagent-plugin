package obs

import (
	"testing"
	"time"
)

func TestWakeupsRate(t *testing.T) {
	var n int64
	ok := true
	w := &Wakeups{read: func() (int64, bool) { return n, ok }}
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	if _, have := w.PerSecond(t0); have {
		t.Fatal("a rate before the first mark")
	}
	n = 1000
	w.Mark(at(0))
	if _, have := w.PerSecond(at(0)); have {
		t.Fatal("a rate over no time")
	}
	n = 1100
	if r, have := w.PerSecond(at(10)); !have || r != 10 {
		t.Fatalf("after 10 s: %v %v, want 10", r, have)
	}
	w.Mark(at(10)) // too close to the first: dropped
	n = 1600
	w.Mark(at(60)) // the first minute, 10/s
	n = 1720
	w.Mark(at(120)) // the second, 2/s: the first is forgotten now
	n = 1780
	if r, have := w.PerSecond(at(150)); !have || r != 2 {
		t.Fatalf("got %v %v, want 2: the busy first minute must not count", r, have)
	}
	ok = false
	w.Mark(at(200))
	if _, have := w.PerSecond(at(200)); have {
		t.Fatal("a rate without a reading")
	}
}

// The real count goes up when the process sleeps and is woken.
func TestWakeupsCountsSleeps(t *testing.T) {
	var w Wakeups
	w.Mark(time.Now().Add(-2 * time.Second))
	before, ok := switches()
	if !ok {
		t.Skip("no getrusage")
	}
	for range 50 {
		time.Sleep(time.Millisecond)
	}
	after, _ := switches()
	if after-before < 25 {
		t.Fatalf("50 sleeps counted as %d wake-ups", after-before)
	}
	if r, have := w.PerSecond(time.Now()); !have || r <= 0 {
		t.Fatalf("rate %v %v", r, have)
	}
}
