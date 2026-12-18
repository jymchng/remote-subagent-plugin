package mesh

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// quietPair starts alpha and beta with a short heartbeat, no full re-send, and (when drop is set)
// beta losing every direct registry frame it receives, as a flaky link would.
func quietPair(t *testing.T) (*node, *node) {
	t.Helper()
	w := newWorld(t, "alpha", "beta")
	w.cfgHook = func(n *node, cfg *Config) {
		cfg.RegistryEach = 150 * time.Millisecond
		cfg.FullRegistryResend = false
	}
	a := w.start("alpha", nil, true, nil)
	b := w.start("beta", []Peer{{Machine: "alpha", Addr: a.listenOn}}, false, nil)
	t.Cleanup(func() { a.stop(); b.stop() })
	eventually(t, 10*time.Second, "link up", func() bool { return len(a.m.Peers()) == 1 && len(b.m.Peers()) == 1 })
	return a, b
}

// With nothing different, the heartbeat is a digest and nobody asks for anything.
func TestDigestEqualMeansNoPull(t *testing.T) {
	a, b := quietPair(t)
	a.reg.Put(ent("alpha", "aaaaaaaa", "one"))
	eventually(t, 10*time.Second, "beta learns it", func() bool { _, ok := b.reg.ByAlias("one"); return ok })
	// let it settle, then count over several heartbeats
	time.Sleep(600 * time.Millisecond)
	p0, d0 := a.m.regsync.pulls.Load()+b.m.regsync.pulls.Load(), b.m.regsync.digests.Load()
	time.Sleep(1200 * time.Millisecond)
	p1, d1 := a.m.regsync.pulls.Load()+b.m.regsync.pulls.Load(), b.m.regsync.digests.Load()
	if d1-d0 < 3 {
		t.Fatalf("beta saw %d digests in 1.2s; the heartbeat is not running", d1-d0)
	}
	if p1 != p0 {
		t.Fatalf("%d pulls while registries agreed", p1-p0)
	}
}

// One registry frame is lost. The change-triggered broadcast is the only thing that would have
// carried it (the heartbeat no longer re-sends the whole registry), so the digest path must repair it.
func TestLostRegistryFrameRepairedByDigest(t *testing.T) {
	a, b := quietPair(t)
	b.m.regsync.drop.Store(true)
	a.reg.Put(ent("alpha", "aaaaaaaa", "lost"))
	time.Sleep(400 * time.Millisecond) // the broadcast has come and been dropped
	if _, ok := b.reg.ByAlias("lost"); ok {
		t.Fatal("test setup: the frame was not lost")
	}
	b.m.regsync.drop.Store(false) // the link is healthy again; no new change will ever be broadcast
	eventually(t, 10*time.Second, "digest repair delivers the entity", func() bool { _, ok := b.reg.ByAlias("lost"); return ok })
	if b.m.regsync.pulls.Load() == 0 || a.m.regsync.pulled.Load() == 0 {
		t.Fatalf("repaired without a pull (pulls %d, answered %d)", b.m.regsync.pulls.Load(), a.m.regsync.pulled.Load())
	}
	// and after repair the digests agree again, so the pulling stops
	eventually(t, 5*time.Second, "digests agree", func() bool { return a.reg.DigestFor("alpha") == b.reg.DigestFor("alpha") })
	time.Sleep(300 * time.Millisecond)
	p := b.m.regsync.pulls.Load()
	time.Sleep(800 * time.Millisecond)
	if b.m.regsync.pulls.Load() != p {
		t.Fatal("beta keeps pulling after it converged")
	}
}

// A removal that was lost is repaired the same way (the replica holds an entity the owner no longer has).
func TestLostRemovalRepairedByDigest(t *testing.T) {
	a, b := quietPair(t)
	a.reg.Put(ent("alpha", "aaaaaaaa", "ephemeral"))
	eventually(t, 10*time.Second, "beta learns it", func() bool { _, ok := b.reg.ByAlias("ephemeral"); return ok })
	b.m.regsync.drop.Store(true)
	to, _ := entity.MakeID("alpha", "aaaaaaaa")
	a.reg.Remove(to)
	time.Sleep(400 * time.Millisecond)
	if _, ok := b.reg.Get(to); !ok {
		t.Fatal("test setup: the removal was not lost")
	}
	b.m.regsync.drop.Store(false)
	eventually(t, 10*time.Second, "digest repair removes it", func() bool { _, ok := b.reg.Get(to); return !ok })
}

// Through a relay: alpha and gamma share no link. A digest from beta that differs from alpha's view
// of gamma makes alpha pull beta's newest frame for gamma.
func TestDigestRepairsRelayedMachine(t *testing.T) {
	w := newWorld(t, "alpha", "beta", "gamma")
	w.cfgHook = func(n *node, cfg *Config) {
		cfg.RegistryEach = 150 * time.Millisecond
		cfg.FullRegistryResend = false
	}
	b := w.start("beta", nil, true, nil)
	a := startNoGossip(w, "alpha", []Peer{{Machine: "beta", Addr: b.listenOn}})
	g := startNoGossip(w, "gamma", []Peer{{Machine: "beta", Addr: b.listenOn}})
	t.Cleanup(func() { a.stop(); b.stop(); g.stop() })
	eventually(t, 10*time.Second, "links", func() bool { return len(b.m.Peers()) == 2 })
	g.reg.Put(ent("gamma", "99999999", "far"))
	eventually(t, 10*time.Second, "alpha learns gamma's entity", func() bool { _, ok := a.reg.ByAlias("far"); return ok })
	// alpha's copy of gamma's entity goes stale (as if a relayed frame had been dropped on the way);
	// gamma's real state is "idle". Only the digest can tell alpha its copy is wrong.
	to, _ := entity.MakeID("gamma", "99999999")
	if err := a.reg.SetStatus(to, entity.StatusBusy); err != nil {
		t.Fatal(err)
	}
	a.m.rr.mu.Lock()
	delete(a.m.rr.seen, "gamma") // forget the frame's version too, or the pulled copy would look old
	a.m.rr.mu.Unlock()
	defer func() {
		if t.Failed() {
			t.Logf("alpha digest for gamma %q; beta's %q; alpha pulls %d, beta answered %d", a.reg.DigestFor("gamma"), b.reg.DigestFor("gamma"), a.m.regsync.pulls.Load(), b.m.regsync.pulled.Load())
		}
	}()
	eventually(t, 10*time.Second, "digest pull corrects gamma's entity at alpha", func() bool {
		e, ok := a.reg.Get(to)
		return ok && e.Status == entity.StatusIdle
	})
	eventually(t, 5*time.Second, "digests agree", func() bool { return a.reg.DigestFor("gamma") == b.reg.DigestFor("gamma") })
}

// Link handlers of one class run concurrently, so two registry frames sent in order can be handled
// in the other order. A direct frame older than one already applied must not overwrite it (this
// made TestDigestRepairsRelayedMachine fail about 1 run in 60: an older, empty frame landed last).
func TestOlderDirectRegistryFrameIsIgnored(t *testing.T) {
	_, a, b := pair(t)
	hnd := b.m.handleRegistry("alpha")
	mk := func(seq uint64, ents ...entity.Entity) []byte {
		body, _ := json.Marshal(meshproto.Registry{Machine: "alpha", Epoch: 1 << 62, Seq: seq, Entities: ents})
		return body
	}
	// stop alpha's own frames so only the two below matter
	a.stop()
	e := ent("alpha", "aaaaaaaa", "late")
	if _, err := hnd(context.Background(), mk(5, e)); err != nil {
		t.Fatal(err)
	}
	if _, err := hnd(context.Background(), mk(4)); err != nil { // older and empty, arriving last
		t.Fatal(err)
	}
	if _, ok := b.reg.ByAlias("late"); !ok {
		t.Fatal("an older direct registry frame wiped a newer one")
	}
}
