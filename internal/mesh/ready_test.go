package mesh

import (
	"fmt"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// readyPair is alpha and beta, where beta is not ready until the returned channel is closed.
func readyPair(t *testing.T) (a, b *node, ready chan struct{}) {
	t.Helper()
	ready = make(chan struct{})
	w := newWorld(t, "alpha", "beta")
	w.cfgHook = func(n *node, cfg *Config) {
		if n.name == "beta" {
			cfg.Ready = ready
		}
	}
	b = w.start("beta", nil, true, nil)
	a = w.start("alpha", []Peer{{Machine: "beta", Addr: b.m.ListenAddr()}}, false, nil)
	// what alpha remembers of beta from before beta's restart
	if c := a.reg.ReplaceMachine("beta", []entity.Entity{ent("beta", "bbbbbbbb", "s1")}); len(c) > 0 {
		t.Fatalf("setup: conflicts %v", c)
	}
	eventually(t, 5*time.Second, "the link is up", func() bool { return len(a.m.Peers()) == 1 && len(b.m.Peers()) == 1 })
	return a, b, ready
}

// A restarted machine has its links up before it has found its own sessions. Messages that arrive
// in that window must wait, not be dropped as "unknown destination" (acknowledged messages were
// lost in TestKillReceiverMidBurst).
func TestMessagesWaitUntilTheOwnerKnowsItsSessions(t *testing.T) {
	a, b, ready := readyPair(t)
	to, _ := entity.MakeID("beta", "bbbbbbbb")
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	const n = 20
	for i := 0; i < n; i++ {
		if res, d := a.m.Send(to, from, line(fmt.Sprintf("m-%04d", i), "x"), 0); res != ResultQueued {
			t.Fatalf("send %d: %s %s", i, res, d)
		}
	}
	eventually(t, 5*time.Second, "beta was asked", func() bool { return b.m.Stats().BatchesIn.Load() > 1 })
	if d := a.sp.Stats().Dests[to].Depth; d != n {
		t.Fatalf("before beta is ready %d of %d messages are queued: the rest were dropped", d, n)
	}
	b.reg.Put(ent("beta", "bbbbbbbb", "s1")) // the first scan finds the session
	close(ready)
	eventually(t, 10*time.Second, "all delivered", func() bool { return len(b.lines()) == n })
	eventually(t, 5*time.Second, "the spool is empty", func() bool { return a.sp.Stats().TotalDepth == 0 })
}

// Until then it announces nothing, by frame or by digest: peers would forget the missing sessions.
// Once ready it announces at once, and a session that is really gone is then removed and its
// messages are finished with.
func TestIncompleteSessionListIsNotAnnounced(t *testing.T) {
	a, b, ready := readyPair(t)
	b.reg.Put(ent("beta", "cccccccc", "s2")) // a change, which triggers an announcement
	time.Sleep(time.Second)                  // several digest heartbeats (300 ms) and the 50 ms flush
	if _, ok := a.reg.ByAlias("s1"); !ok {
		t.Fatal("alpha forgot a session because beta announced an incomplete list")
	}
	if n := a.m.regsync.pulls.Load(); n != 0 {
		t.Fatalf("beta's digest named its incomplete list: alpha asked for it %d times", n)
	}
	to, _ := entity.MakeID("beta", "bbbbbbbb")
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	if res, d := a.m.Send(to, from, line("m-gone", "x"), 0); res != ResultQueued {
		t.Fatalf("send: %s %s", res, d)
	}
	close(ready)
	eventually(t, 5*time.Second, "alpha has beta's complete list", func() bool {
		_, s1 := a.reg.ByAlias("s1")
		_, s2 := a.reg.ByAlias("s2")
		return !s1 && s2
	})
	eventually(t, 5*time.Second, "a message for a session that is gone leaves the spool", func() bool { return a.sp.Stats().TotalDepth == 0 })
}
