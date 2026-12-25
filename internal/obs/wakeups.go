package obs

import (
	"sync"
	"syscall"
	"time"
)

// wakeEvery is how often Wakeups takes a mark; the rate it gives is that of the last one to two of these.
const wakeEvery = time.Minute

// Wakeups counts how often the process went to sleep and was woken again: the voluntary context switches of all its
// threads (getrusage, ru_nvcsw). One timer that fires costs several, because the Go runtime passes the work between
// threads; the count is what the system sees, not the number of timers.
type Wakeups struct {
	mu   sync.Mutex
	old  wakeMark
	last wakeMark
	read func() (int64, bool) // tests; nil = switches
}

type wakeMark struct {
	at time.Time
	n  int64
}

func switches() (int64, bool) {
	var ru syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) != nil {
		return 0, false
	}
	return int64(ru.Nvcsw), true
}

func (w *Wakeups) now() (int64, bool) {
	if w.read != nil {
		return w.read()
	}
	return switches()
}

// Mark notes the count at time t. It is quick and does no I/O. Marks closer together than a minute are dropped.
func (w *Wakeups) Mark(t time.Time) {
	n, ok := w.now()
	if !ok {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.old.at.IsZero():
		w.old, w.last = wakeMark{t, n}, wakeMark{t, n}
	case t.Sub(w.last.at) >= wakeEvery*9/10:
		w.old, w.last = w.last, wakeMark{t, n}
	}
}

// PerSecond is the mean rate since the mark before the last one; false before a second has been measured.
func (w *Wakeups) PerSecond(t time.Time) (float64, bool) {
	n, ok := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	d := t.Sub(w.old.at)
	if !ok || w.old.at.IsZero() || d < time.Second {
		return 0, false
	}
	return float64(n-w.old.n) / d.Seconds(), true
}
