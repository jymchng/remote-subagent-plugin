package mesh

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func sendN(t *testing.T, a *node, to, from entity.ID, prefix string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if res, d := a.m.Send(to, from, line(fmt.Sprintf("%s-%04d", prefix, i), fmt.Sprintf("body-%04d", i)), 0); res != ResultQueued {
			t.Fatalf("send %d: %s %s", i, res, d)
		}
	}
}

func inOrderOnce(t *testing.T, b *node, n int) {
	t.Helper()
	eventually(t, 20*time.Second, "all delivered", func() bool { return len(b.lines()) >= n })
	time.Sleep(200 * time.Millisecond)
	got := b.lines()
	if len(got) != n {
		t.Fatalf("delivered %d, want %d (duplicates or loss)", len(got), n)
	}
	for i, l := range got {
		if !strings.Contains(l, fmt.Sprintf("body-%04d", i)) {
			t.Fatalf("position %d out of order: %s", i, l)
		}
	}
}

func knownPair(t *testing.T) (*node, *node, entity.ID, entity.ID) {
	_, a, b := pair(t)
	b.reg.Put(ent("beta", "bbbbbbbb", "tester"))
	eventually(t, 5*time.Second, "alpha knows tester", func() bool { _, ok := a.reg.ByAlias("tester"); return ok })
	to, _ := entity.MakeID("beta", "bbbbbbbb")
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	return a, b, to, from
}

// Messages to a directly linked machine go in batches, and a message that does not finish in the
// middle of a batch stops the batch there: nothing after it is delivered before it, and nothing
// is delivered twice.
func TestBatchStopsAtAnUnfinishedMessageAndKeepsOrder(t *testing.T) {
	a, b, to, from := knownPair(t)
	var refusals atomic.Int32
	b.mu.Lock()
	b.deliver = func(_ entity.ID, l []byte) (string, string) {
		if strings.Contains(string(l), "body-0010") && refusals.Add(1) <= 2 {
			return ResultUnreachable, "busy for a moment"
		}
		b.mu.Lock()
		b.got = append(b.got, string(l))
		b.mu.Unlock()
		return ResultDelivered, ""
	}
	b.mu.Unlock()
	const n = 200
	sendN(t, a, to, from, "o", n)
	inOrderOnce(t, b, n)
	if refusals.Load() < 2 {
		t.Fatalf("the refusal path did not run (%d)", refusals.Load())
	}
	if got := b.m.Stats().BatchesIn.Load(); got == 0 || got > n/2 {
		t.Fatalf("%d deliver_batch frames for %d messages: not batched", got, n)
	}
	eventually(t, 5*time.Second, "spool drained", func() bool { return a.sp.Stats().TotalDepth == 0 })
}

// A peer from before deliver_batch answers unknown_kind: the sender falls back to one message at
// a time on that link and still delivers everything, in order, once.
func TestBatchFallsBackForAnOlderPeer(t *testing.T) {
	offerBatch = false
	t.Cleanup(func() { offerBatch = true })
	a, b, to, from := knownPair(t)
	const n = 60
	sendN(t, a, to, from, "f", n)
	inOrderOnce(t, b, n)
	if got := b.m.Stats().BatchesIn.Load(); got != 0 {
		t.Fatalf("%d batches served by a peer that offers none", got)
	}
}

// A message spooled while the machine's worker is leaving (it found nothing to send and has not
// yet left the worker table) is sent at once, not after the sender loop's 1 s poll.
func TestNoLostWakeupWhenAWorkerExits(t *testing.T) {
	var a *node
	var to, from entity.ID
	var armed atomic.Bool
	var sentAt atomic.Int64
	workerExitHook = func(machine string) {
		if machine == "beta" && armed.CompareAndSwap(true, false) {
			sentAt.Store(time.Now().UnixNano())
			if res, d := a.m.Send(to, from, line("late", "late"), 0); res != ResultQueued {
				t.Errorf("send: %s %s", res, d)
			}
			time.Sleep(20 * time.Millisecond) // the sender loop sees this worker still listed
		}
	}
	t.Cleanup(func() { workerExitHook = nil }) // runs after pair's stop (cleanups are LIFO)
	var b *node
	a, b, to, from = knownPair(t)
	if res, _ := a.m.Send(to, from, line("first", "first"), 0); res != ResultQueued {
		t.Fatal(res)
	}
	eventually(t, 5*time.Second, "first delivered", func() bool { return len(b.lines()) == 1 })
	time.Sleep(1200 * time.Millisecond) // the worker that sent "first" has left
	armed.Store(true)
	if res, _ := a.m.Send(to, from, line("second", "second"), 0); res != ResultQueued {
		t.Fatal(res)
	}
	eventually(t, 5*time.Second, "late delivered", func() bool { return len(b.lines()) == 3 })
	if took := time.Since(time.Unix(0, sentAt.Load())); took > 600*time.Millisecond {
		t.Fatalf("a message spooled as the worker left waited %v: the wake-up was lost", took)
	}
}

// BenchmarkMeshDeliver1000 measures 1,000 messages from one machine to another over a real link
// and real spool and dedup stores: "batch" is deliver_batch, "one" a peer from before it.
func BenchmarkMeshDeliver1000(b *testing.B) {
	for _, mode := range []string{"batch", "one"} {
		b.Run(mode, func(b *testing.B) {
			offerBatch = mode == "batch"
			defer func() { offerBatch = true }()
			w := newWorld(b, "alpha", "beta")
			a := w.start("alpha", nil, true, nil)
			bb := w.start("beta", []Peer{{Machine: "alpha", Addr: a.listenOn}}, false, nil)
			defer func() { a.stop(); bb.stop() }()
			bb.reg.Put(ent("beta", "bbbbbbbb", "tester"))
			for deadline := time.Now().Add(10 * time.Second); ; {
				if _, ok := a.reg.ByAlias("tester"); ok && len(a.m.Peers()) == 1 {
					break
				}
				if time.Now().After(deadline) {
					b.Fatal("no link")
				}
				time.Sleep(10 * time.Millisecond)
			}
			to, _ := entity.MakeID("beta", "bbbbbbbb")
			const n, senders = 1000, 20
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				base := len(bb.lines())
				var wg sync.WaitGroup
				for s := 0; s < senders; s++ { // sessions send at once: their appends group-commit
					wg.Add(1)
					go func(s int) {
						defer wg.Done()
						from, _ := entity.MakeID("alpha", fmt.Sprintf("a%07d", s))
						for j := 0; j < n/senders; j++ {
							a.m.Send(to, from, line(fmt.Sprintf("b%d-%d-%d", i, s, j), "x"), 0)
						}
					}(s)
				}
				wg.Wait()
				for len(bb.lines()) < base+n {
					time.Sleep(time.Millisecond)
				}
			}
			b.ReportMetric(float64(n*b.N)/b.Elapsed().Seconds(), "msgs/s")
		})
	}
}

// A worker that has left must release its context. Workers start and exit with the traffic, and
// an uncancelled child stays registered with the mesh's context: the 5.5 h soak (run
// 50261614266) grew each daemon's heap by about 1 GB this way.
func TestWorkerReleasesItsContext(t *testing.T) {
	done := make(chan error, 16)
	workerDoneHook = func(machine string, ctx context.Context) {
		if machine == "beta" {
			done <- ctx.Err()
		}
	}
	t.Cleanup(func() { workerDoneHook = nil })
	a, b, to, from := knownPair(t)
	if res, _ := a.m.Send(to, from, line("one", "one"), 0); res != ResultQueued {
		t.Fatal(res)
	}
	eventually(t, 5*time.Second, "delivered", func() bool { return len(b.lines()) == 1 })
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the worker for beta left with its context still live: it leaks")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the worker for beta never left")
	}
}
