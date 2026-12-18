package mesh

import (
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// fastSwim shortens every SWIM timer so the tests finish in seconds.
func fastSwim(w *world) {
	w.cfgHook = func(n *node, cfg *Config) {
		cfg.ProbeInterval = 60 * time.Millisecond
		cfg.ProbeTimeout = 120 * time.Millisecond
		cfg.SuspicionTimeout = 600 * time.Millisecond
		cfg.AntiEntropyEvery = 300 * time.Millisecond
		// a hung daemon keeps its TCP link; keep the link ping slow so only SWIM can notice it
		cfg.LinkOptions.PingInterval = time.Minute
		cfg.LinkOptions.DeadTimeout = 10 * time.Minute
	}
}

func swimTrio(t *testing.T) (*world, *node, *node, *node) {
	w := newWorld(t, "alpha", "beta", "gamma")
	fastSwim(w)
	a := w.start("alpha", nil, true, nil)
	seed := []Peer{{Machine: "", Addr: a.listenOn}}
	b := w.start("beta", seed, true, nil)
	g := w.start("gamma", seed, true, nil)
	t.Cleanup(func() { a.stop(); b.stop(); g.stop() })
	eventually(t, 10*time.Second, "full mesh", func() bool {
		return len(a.m.Peers()) == 2 && len(b.m.Peers()) == 2 && len(g.m.Peers()) == 2
	})
	eventually(t, 10*time.Second, "everyone tracks everyone", func() bool {
		for _, n := range []*node{a, b, g} {
			for _, o := range []string{"alpha", "beta", "gamma"} {
				if o == n.name {
					continue
				}
				if st, _ := n.m.memberState(o); st != meshproto.MemberAlive {
					return false
				}
			}
		}
		return true
	})
	return w, a, b, g
}

func health(n *node, name string) string {
	for _, mi := range n.m.Machines() {
		if mi.Name == name {
			return mi.Health
		}
	}
	return "?"
}

// (d) the merge rule of P05-R4.
func TestMergeRule(t *testing.T) {
	w := newWorld(t, "alpha")
	n := w.start("alpha", nil, true, nil)
	defer n.stop()
	m := n.m
	cases := []struct {
		name  string
		state string
		inc   uint64
		want  string
		wInc  uint64
	}{
		{"x", "alive", 5, "alive", 5},
		{"x", "suspect", 5, "suspect", 5}, // equal incarnation: suspect > alive
		{"x", "alive", 5, "suspect", 5},   // ... and alive does not undo it
		{"x", "alive", 6, "alive", 6},     // higher incarnation wins: the refutation
		{"x", "dead", 5, "alive", 6},      // an older accusation is ignored
		{"x", "dead", 6, "dead", 6},       // equal: dead > alive
		{"x", "suspect", 6, "dead", 6},    // ... and > suspect
		{"x", "alive", 7, "alive", 7},     // a restart (higher incarnation) resumes
		{"x", "left", 7, "left", 7},       // left outranks the rest at equal incarnation
		{"x", "dead", 7, "left", 7},
	}
	for i, c := range cases {
		m.swimMerge(c.name, c.state, c.inc)
		got, inc := m.memberState(c.name)
		if got != c.want || inc != c.wInc {
			t.Fatalf("step %d (%s inc %d): holds %s/%d, want %s/%d", i, c.state, c.inc, got, inc, c.want, c.wInc)
		}
	}
	// a dead or left machine is not learned from hearsay
	if m.swimMerge("ghost", "dead", 9) || m.swimMerge("ghost", "left", 9) {
		t.Fatal("learned a dead machine from hearsay")
	}
	if st, _ := m.memberState("ghost"); st != "" {
		t.Fatalf("ghost is %q", st)
	}
	// an accusation against ourselves is refuted with a higher incarnation
	before := m.selfIncarnation()
	m.swimMerge("alpha", "suspect", before)
	if after := m.selfIncarnation(); after != before+1 {
		t.Fatalf("incarnation %d -> %d, want +1", before, after)
	}
	m.swimMerge("alpha", "suspect", before) // stale accusation: no further bump
	if m.selfIncarnation() != before+1 {
		t.Fatal("refuted a stale accusation")
	}
}

// (a) a machine whose daemon hangs (link up, no answers) is suspected, then dead, by the others.
func TestHungMachineIsSuspectedThenDead(t *testing.T) {
	_, a, b, g := swimTrio(t)
	g.reg.Put(ent("gamma", "99999999", "worker"))
	eventually(t, 10*time.Second, "alpha knows worker", func() bool { _, ok := a.reg.ByAlias("worker"); return ok })
	g.m.swim.frozen.Store(true)
	for _, n := range []*node{a, b} {
		n := n
		eventually(t, 10*time.Second, n.name+" suspects gamma", func() bool {
			h := health(n, "gamma")
			return h == "suspect" || h == "dead"
		})
	}
	for _, n := range []*node{a, b} {
		n := n
		eventually(t, 15*time.Second, n.name+" declares gamma dead", func() bool { return health(n, "gamma") == "dead" })
	}
}

// (b) a falsely suspected machine refutes the accusation and returns to alive everywhere.
func TestFalselySuspectedMachineRefutes(t *testing.T) {
	_, a, b, g := swimTrio(t)
	_, inc := a.m.memberState("gamma")
	// alpha wrongly concludes gamma is suspect (as after a lost probe)
	a.m.swimMerge("gamma", meshproto.MemberSuspect, inc)
	a.m.broadcastGossip()
	eventually(t, 10*time.Second, "gamma raised its incarnation", func() bool { return g.m.selfIncarnation() > inc })
	eventually(t, 10*time.Second, "alpha and beta see gamma alive again", func() bool {
		for _, n := range []*node{a, b} {
			st, i := n.m.memberState("gamma")
			if st != meshproto.MemberAlive || i <= inc {
				return false
			}
		}
		return true
	})
	time.Sleep(2 * time.Second) // well past the suspicion timeout: it must stay alive
	if h := health(a, "gamma"); h != "" {
		t.Fatalf("gamma went %s after refuting", h)
	}
}

// (c) when only the direct path alpha->gamma is broken, probing through beta keeps gamma alive.
func TestIndirectProbePreventsFalseSuspicion(t *testing.T) {
	_, a, _, _ := swimTrio(t)
	a.m.swim.blocked.Store("gamma", true) // alpha's direct probes to gamma are lost
	time.Sleep(3 * time.Second)           // dozens of probe rounds
	// a suspicion that gamma refutes within milliseconds would not show in its state, so count them
	if n := a.m.swim.suspected.Load(); n != 0 {
		t.Fatalf("alpha raised %d suspicions of gamma although beta can reach it", n)
	}
}

// Without indirect probes the same broken path does cause a suspicion: this is what (c) prevents.
func TestWithoutIndirectProbesTheBrokenPathSuspects(t *testing.T) {
	w := newWorld(t, "alpha", "beta", "gamma")
	w.cfgHook = func(n *node, cfg *Config) {
		cfg.ProbeInterval, cfg.ProbeTimeout, cfg.SuspicionTimeout = 60*time.Millisecond, 120*time.Millisecond, 10*time.Minute
		cfg.ProbeIndirect = -1
		cfg.LinkOptions.PingInterval, cfg.LinkOptions.DeadTimeout = time.Minute, 10*time.Minute
	}
	a := w.start("alpha", nil, true, nil)
	seed := []Peer{{Machine: "", Addr: a.listenOn}}
	b := w.start("beta", seed, true, nil)
	g := w.start("gamma", seed, true, nil)
	defer func() { a.stop(); b.stop(); g.stop() }()
	eventually(t, 10*time.Second, "alpha tracks gamma", func() bool { st, _ := a.m.memberState("gamma"); return st == "alive" })
	a.m.swim.blocked.Store("gamma", true)
	// Count suspicions rather than poll gamma's state: gamma refutes within milliseconds, so a poll can miss
	// the short time it is "suspect" (this made the test fail now and then on a busy CI runner).
	eventually(t, 10*time.Second, "alpha suspects gamma", func() bool { return a.m.swim.suspected.Load() > 0 })
}

// P05-R6: a dead machine is kept for DeadTTL, then forgotten; one that comes back with a higher
// incarnation is alive again.
func TestDeadTTLAndResume(t *testing.T) {
	w := newWorld(t, "alpha")
	var now = time.Unix(1_800_000_000, 0)
	w.cfgHook = func(n *node, cfg *Config) {
		cfg.Now = func() time.Time { return now }
		cfg.DeadTTL = time.Hour
		cfg.SuspicionTimeout = time.Second
		cfg.ProbeInterval = time.Hour
	}
	n := w.start("alpha", nil, true, nil)
	defer n.stop()
	m := n.m
	m.swimMerge("x", "alive", 1)
	m.swimMerge("x", "suspect", 1)
	now = now.Add(5 * time.Second)
	m.swimTick()
	if st, _ := m.memberState("x"); st != "dead" {
		t.Fatalf("state %s, want dead after the suspicion timeout", st)
	}
	now = now.Add(30 * time.Minute)
	m.swimTick()
	if st, _ := m.memberState("x"); st != "dead" {
		t.Fatalf("forgotten after 30 min: %s", st)
	}
	m.swimMerge("x", "alive", 2) // the same identity returns with a new incarnation
	if st, _ := m.memberState("x"); st != "alive" {
		t.Fatalf("did not resume: %s", st)
	}
	m.swimMerge("x", "suspect", 2)
	now = now.Add(5 * time.Second)
	m.swimTick()
	now = now.Add(2 * time.Hour)
	m.swimTick()
	if st, _ := m.memberState("x"); st != "" {
		t.Fatalf("still held after DeadTTL: %s", st)
	}
}

// P05-R9: a member table that lost an update converges through the periodic sync, even when the
// normal gossip is never sent again.
func TestAntiEntropyRepairsLostGossip(t *testing.T) {
	_, a, b, g := swimTrio(t)
	_ = g
	b.m.kmu.Lock()
	delete(b.m.swim.mem, "gamma")
	delete(b.m.known, "gamma")
	b.m.kmu.Unlock()
	eventually(t, 10*time.Second, "beta relearns gamma by sync", func() bool {
		st, _ := b.m.memberState("gamma")
		return st == meshproto.MemberAlive
	})
	_ = a
}

// A hung machine's sessions are marked unreachable once it is declared dead.
func TestDeadMachineSessionsUnreachable(t *testing.T) {
	_, a, _, g := swimTrio(t)
	g.reg.Put(ent("gamma", "99999999", "worker"))
	eventually(t, 10*time.Second, "alpha knows worker", func() bool { _, ok := a.reg.ByAlias("worker"); return ok })
	g.m.swim.frozen.Store(true)
	eventually(t, 20*time.Second, "worker unreachable on alpha", func() bool {
		e, ok := a.reg.ByAlias("worker")
		return ok && e.Status == entity.StatusUnreachable
	})
}
