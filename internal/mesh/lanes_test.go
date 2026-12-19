package mesh

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// twoLanes returns two short ids on beta whose sessions fall in different delivery lanes.
func twoLanes(t *testing.T) (string, string) {
	t.Helper()
	first := ""
	for i := 0; i < 1000; i++ {
		short := fmt.Sprintf("%08x", 0xb0000000+i)
		id, _ := entity.MakeID("beta", short)
		if first == "" {
			first = short
			continue
		}
		f, _ := entity.MakeID("beta", first)
		if laneOf(id) != laneOf(f) {
			return first, short
		}
	}
	t.Fatal("no two ids in different lanes")
	return "", ""
}

// A session that keeps refusing holds up only its own lane: the messages for another session of
// the same machine are delivered, in order, and leave the spool (S6).
func TestStuckSessionDoesNotHoldUpAnotherLane(t *testing.T) {
	_, a, b := pair(t)
	stuckShort, freeShort := twoLanes(t)
	b.reg.Put(ent("beta", stuckShort, "stuck"))
	b.reg.Put(ent("beta", freeShort, "free"))
	eventually(t, 5*time.Second, "alpha knows both", func() bool {
		_, s := a.reg.ByAlias("stuck")
		_, f := a.reg.ByAlias("free")
		return s && f
	})
	stuck, _ := entity.MakeID("beta", stuckShort)
	free, _ := entity.MakeID("beta", freeShort)
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	var mu sync.Mutex
	var got []string
	b.mu.Lock()
	b.deliver = func(to entity.ID, l []byte) (string, string) {
		if to == stuck {
			return ResultUnreachable, "this session never answers"
		}
		mu.Lock()
		got = append(got, string(l))
		mu.Unlock()
		return ResultDelivered, ""
	}
	b.mu.Unlock()
	const n = 50
	for i := 0; i < n; i++ { // interleaved: the stuck session's message is always first
		if res, d := a.m.Send(stuck, from, line(fmt.Sprintf("s-%04d", i), "stuck"), 0); res != ResultQueued {
			t.Fatalf("send: %s %s", res, d)
		}
		if res, d := a.m.Send(free, from, line(fmt.Sprintf("f-%04d", i), fmt.Sprintf("body-%04d", i)), 0); res != ResultQueued {
			t.Fatalf("send: %s %s", res, d)
		}
	}
	eventually(t, 20*time.Second, "the free session's messages leave the spool", func() bool {
		_, queued := a.sp.Stats().Dests[free]
		return !queued
	})
	mu.Lock()
	defer mu.Unlock()
	if len(got) != n {
		t.Fatalf("free session got %d lines, want %d", len(got), n)
	}
	for i, l := range got {
		if !strings.Contains(l, fmt.Sprintf("body-%04d", i)) {
			t.Fatalf("position %d out of order: %s", i, l)
		}
	}
	if d := a.sp.Stats().Dests[stuck].Depth; d != n {
		t.Fatalf("the stuck session's messages must stay queued: %d of %d", d, n)
	}
}

// The sessions of one batch are delivered at once: a batch costs about its slowest delivery, not
// the sum of them (S6).
func TestBatchDeliversItsSessionsInParallel(t *testing.T) {
	old := deliveryLanes
	deliveryLanes = 1 // one lane: only the owner's parallel apply can overlap the deliveries
	t.Cleanup(func() { deliveryLanes = old })
	_, a, b := pair(t)
	const sessions = 20
	const each = 150 * time.Millisecond
	var tos []entity.ID
	for i := 0; i < sessions; i++ {
		short := fmt.Sprintf("%08x", 0xc0000000+i)
		b.reg.Put(ent("beta", short, fmt.Sprintf("p%02d", i)))
		id, _ := entity.MakeID("beta", short)
		tos = append(tos, id)
	}
	eventually(t, 5*time.Second, "alpha knows every session", func() bool {
		_, ok := a.reg.ByAlias(fmt.Sprintf("p%02d", sessions-1))
		return ok
	})
	var mu sync.Mutex
	n := 0
	b.mu.Lock()
	b.deliver = func(entity.ID, []byte) (string, string) {
		time.Sleep(each)
		mu.Lock()
		n++
		mu.Unlock()
		return ResultDelivered, ""
	}
	b.mu.Unlock()
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	start := time.Now()
	for i, to := range tos {
		if res, d := a.m.Send(to, from, line(fmt.Sprintf("p-%04d", i), "x"), 0); res != ResultQueued {
			t.Fatalf("send: %s %s", res, d)
		}
	}
	eventually(t, 20*time.Second, "every session delivered", func() bool { mu.Lock(); defer mu.Unlock(); return n == sessions })
	if took := time.Since(start); took > sessions*each/3 {
		t.Fatalf("%d deliveries of %v took %v: they ran one after another", sessions, each, took)
	}
}
