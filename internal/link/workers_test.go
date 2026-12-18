package link

import (
	"context"
	"math/rand"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

func setWorkerIdle(t *testing.T, d time.Duration) {
	old := workerIdle
	workerIdle = d
	t.Cleanup(func() { workerIdle = old })
}

// Handlers run on a bounded pool: never more than HandlerConcurrency at once, every frame is
// handled, and idle workers exit so a quiet link holds no handler goroutines.
func TestHandlerWorkersBoundedAndReaped(t *testing.T) {
	setWorkerIdle(t, 50*time.Millisecond)
	p := newPair(t)
	ob := optsFor("bravo")
	ob.HandlerConcurrency = 4
	a, b := p.connect(t, optsFor("alpha"), ob)
	release := make(chan struct{})
	var running, maxRunning, done atomic.Int32
	b.Handle("w", func(context.Context, []byte) ([]byte, error) {
		n := running.Add(1)
		for {
			m := maxRunning.Load()
			if n <= m || maxRunning.CompareAndSwap(m, n) {
				break
			}
		}
		<-release
		running.Add(-1)
		done.Add(1)
		return nil, nil
	})
	for i := 0; i < 100; i++ {
		if err := a.Send(meshproto.ClassMsg, "w", []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, 5*time.Second, func() bool { return running.Load() == 4 })
	time.Sleep(50 * time.Millisecond) // give a wrongly unbounded pool time to overshoot
	if m := maxRunning.Load(); m != 4 {
		t.Fatalf("max concurrent handlers %d, want 4", m)
	}
	close(release)
	waitFor(t, 5*time.Second, func() bool { return done.Load() == 100 })
	d := b.disp[meshproto.ClassMsg]
	waitFor(t, 5*time.Second, func() bool { return d.workers.Load() == 0 && d.idle.Load() == 0 })
}

// A worker that times out at the moment a frame is queued must not strand the frame: bursts
// separated by pauses around the idle timeout all get handled.
func TestHandlerWorkerExitRace(t *testing.T) {
	setWorkerIdle(t, time.Millisecond)
	p := newPair(t)
	ob := optsFor("bravo")
	ob.HandlerConcurrency = 2
	a, b := p.connect(t, optsFor("alpha"), ob)
	var got atomic.Int64
	b.Handle("r", func(context.Context, []byte) ([]byte, error) { got.Add(1); return nil, nil })
	rng := rand.New(rand.NewSource(1))
	// One frame at a time, each waited for: a stranded frame is not rescued by the next send.
	const n = 1500
	for i := 1; i <= n; i++ {
		time.Sleep(time.Duration(rng.Intn(1500)) * time.Microsecond)
		if err := a.Send(meshproto.ClassMsg, "r", nil); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for got.Load() < int64(i) {
			if time.Now().After(deadline) {
				t.Fatalf("frame %d never handled (stranded in the dispatch queue)", i)
			}
			time.Sleep(20 * time.Microsecond)
		}
	}
}
