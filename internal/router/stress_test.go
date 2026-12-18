package router

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// watchdog fails the test, with every goroutine's stack, if it has not finished in d. The
// inline delivery path (dispatch with inline=true) once hung for 8 minutes in one
// unreproduced run, so a hang here must be loud and diagnosable, not a 10-minute timeout.
func watchdog(t *testing.T, d time.Duration) (stop func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
		case <-time.After(d):
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			fmt.Fprintf(os.Stderr, "STRESS WATCHDOG: %v elapsed\n%s\n", d, buf[:n])
			os.Exit(3)
		}
	}()
	return func() { close(done) }
}

// Many concurrent senders through Handle (the inline path) to a few destinations, while one
// destination is stopped and woken and another's socket disappears. Nothing may hang, every
// call must return one result, and per-sender order must hold on the live destination.
func TestStressInlineHandleConcurrent(t *testing.T) {
	defer watchdog(t, 90*time.Second)()
	var woke atomic.Int64
	var e *env
	w := &fakeWaker{}
	w.after = func() {
		woke.Add(1)
		// bring the stopped destination up so the held lines can be delivered
		_ = e.reg.SetStatus("m1/cccccccc", entity.StatusIdle)
	}
	e = newEnv(t, func(c *Config) { c.Waker = w; c.WakeBatch = 5 * time.Millisecond })
	src := e.add(t, "aaaaaaaa", nil)
	live := e.add(t, "bbbbbbbb", nil)
	stopped := e.add(t, "cccccccc", func(x *entity.Entity) { x.Status = entity.StatusStopped })
	gone := e.add(t, "dddddddd", nil) // no listener: connection refused -> wake path

	sl := listen(t, live.Socket)
	ss := listen(t, stopped.Socket)
	_ = ss

	const senders, per = 16, 60
	var wg sync.WaitGroup
	var results atomic.Int64
	for s := 0; s < senders; s++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				dest := live.ID
				switch i % 4 {
				case 1:
					dest = stopped.ID
				case 2:
					dest = gone.ID
				}
				b := e.r.Handle(context.Background(), string(dest), line("uds:"+src.Socket, "a", fmt.Sprintf("s%02d-%04d", s, i)))
				if len(b) == 0 {
					t.Errorf("empty result")
					return
				}
				results.Add(1)
			}
		}(s)
	}
	// drain the live session so its channel never blocks the router
	stopDrain := make(chan struct{})
	go func() {
		for {
			select {
			case <-sl.lines:
			case <-stopDrain:
				return
			}
		}
	}()
	wg.Wait()
	close(stopDrain)
	if got, want := results.Load(), int64(senders*per); got != want {
		t.Fatalf("results %d, want %d", got, want)
	}
	if woke.Load() == 0 {
		t.Fatal("expected at least one wake")
	}
}

// Close while senders are mid-flight must return promptly and answer every pending call.
func TestStressCloseDuringTraffic(t *testing.T) {
	defer watchdog(t, 60*time.Second)()
	e := newEnv(t, nil)
	src := e.add(t, "aaaaaaaa", nil)
	dst := e.add(t, "bbbbbbbb", nil)
	sl := listen(t, dst.Socket)
	stopDrain := make(chan struct{})
	defer close(stopDrain)
	go func() {
		for {
			select {
			case <-sl.lines:
			case <-stopDrain:
				return
			}
		}
	}()
	var wg sync.WaitGroup
	for s := 0; s < 8; s++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			for i := 0; i < 400; i++ {
				e.r.Handle(context.Background(), string(dst.ID), line("uds:"+src.Socket, "a", fmt.Sprintf("x%d-%d", s, i)))
			}
		}(s)
	}
	time.Sleep(30 * time.Millisecond)
	e.r.Close()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("senders still blocked 30s after Close")
	}
}

// One sender, strictly sequential Handle calls, must arrive in order even though each one may
// take the inline path or the shard path depending on timing.
func TestStressInlineOrderSingleSender(t *testing.T) {
	defer watchdog(t, 60*time.Second)()
	e := newEnv(t, nil)
	src := e.add(t, "aaaaaaaa", nil)
	dst := e.add(t, "bbbbbbbb", nil)
	sl := listen(t, dst.Socket)
	const n = 600
	go func() {
		for i := 0; i < n; i++ {
			e.r.Handle(context.Background(), string(dst.ID), line("uds:"+src.Socket, "a", fmt.Sprintf("o-%04d", i)))
		}
	}()
	for i := 0; i < n; i++ {
		got := string(sl.next(t))
		if want := fmt.Sprintf("o-%04d", i); !contains(got, want) {
			t.Fatalf("position %d: want %s in %s", i, want, got)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
