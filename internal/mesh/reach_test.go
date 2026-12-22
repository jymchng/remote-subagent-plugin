package mesh

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

func machine(n *node, name string) MachineInfo {
	for _, mi := range n.m.Machines() {
		if mi.Name == name {
			return mi
		}
	}
	return MachineInfo{}
}

// Two machines nobody can dial, and one that listens: each links to the one that listens, says that it is
// outbound-only, nobody dials it, and they reach each other through the third.
func TestOutboundOnlyMembers(t *testing.T) {
	w := newWorld(t, "alpha", "beta", "gamma")
	w.cfgHook = func(n *node, c *Config) { c.NoListen = n.name != "alpha" }
	a := w.start("alpha", nil, true, nil)
	seed := []Peer{{Addr: a.listenOn}}
	b := w.start("beta", seed, false, nil)
	g := w.start("gamma", seed, false, nil)
	t.Cleanup(func() { a.stop(); b.stop(); g.stop() })
	eventually(t, 10*time.Second, "beta knows the path to gamma, which has no sessions", func() bool {
		return machine(b, "gamma").Path == "relayed via alpha" && machine(b, "gamma").OutboundOnly
	})
	g.reg.Put(ent("gamma", "99999999", "worker"))
	b.reg.Put(ent("beta", "bbbbbbbb", "boss"))
	eventually(t, 10*time.Second, "beta knows worker", func() bool { _, ok := b.reg.ByAlias("worker"); return ok })
	if mi := machine(a, "beta"); !mi.OutboundOnly || mi.Path != "direct" {
		t.Errorf("alpha's view of beta: %+v", mi)
	}
	to, _ := entity.MakeID("gamma", "99999999")
	from, _ := entity.MakeID("beta", "bbbbbbbb")
	if res, d := b.m.Send(to, from, line("j-1", "hello"), 0); res != ResultQueued {
		t.Fatalf("%s %s", res, d)
	}
	eventually(t, 10*time.Second, "gamma got it through alpha", func() bool { return len(g.lines()) == 1 })
	for _, n := range []*node{a, b, g} {
		n.m.kmu.Lock()
		for name, k := range n.m.known {
			if k.dialing && name != "alpha" {
				t.Errorf("%s dials %s, which listens nowhere", n.name, name)
			}
		}
		n.m.kmu.Unlock()
	}
}

// The others learn at once that a newcomer nobody can dial is reached through us, not at the next digest round.
func TestPathToANewOutboundOnlyMachineIsToldAtOnce(t *testing.T) {
	w := newWorld(t, "alpha", "beta", "gamma")
	w.cfgHook = func(n *node, c *Config) { c.RegistryEach, c.NoListen = time.Hour, n.name != "alpha" }
	a := w.start("alpha", nil, true, nil)
	b := w.start("beta", []Peer{{Machine: "alpha", Addr: a.listenOn}}, false, nil)
	defer func() { a.stop(); b.stop() }()
	eventually(t, 10*time.Second, "alpha and beta are linked", func() bool { return b.m.connTo("alpha") != nil && a.m.connTo("beta") != nil })
	g := w.start("gamma", []Peer{{Machine: "alpha", Addr: a.listenOn}}, false, nil)
	defer g.stop()
	eventually(t, 5*time.Second, "beta knows the way to gamma", func() bool { return b.m.relayPath("gamma") == "relayed via alpha" })
}

// An outbound-only machine links to every member that listens, whatever their names: the usual rule (the smaller
// name dials) would leave zeta waiting for beta.
func TestOutboundOnlyMachineDialsEveryone(t *testing.T) {
	w := newWorld(t, "alpha", "beta", "zeta")
	w.cfgHook = func(n *node, c *Config) { c.NoListen = n.name == "zeta" }
	a := w.start("alpha", nil, true, nil)
	seed := []Peer{{Addr: a.listenOn}}
	b := w.start("beta", seed, true, nil)
	z := w.start("zeta", seed, false, nil)
	t.Cleanup(func() { a.stop(); b.stop(); z.stop() })
	eventually(t, 10*time.Second, "zeta linked to both", func() bool { return len(z.m.Peers()) == 2 })
	z.m.connTo("beta").Close()
	eventually(t, 10*time.Second, "zeta linked to beta again", func() bool { return z.m.connTo("beta") != nil && len(b.m.Peers()) == 2 })
}

// A machine whose address its peers cannot dial finds that out, dials everyone from then on, and goes back when it
// can be dialled again.
func TestUnreachableMachineIsDetected(t *testing.T) {
	w := newWorld(t, "alpha", "beta", "zeta")
	var blocked atomic.Bool
	var zAddr atomic.Value
	zAddr.Store("")
	blocked.Store(true)
	w.cfgHook = func(n *node, c *Config) {
		c.ReachEvery = 600 * time.Millisecond // above the 500 ms a peer allows between two probes
		c.LinkOptions.Dialer = func(ctx context.Context, addr string) (net.Conn, error) {
			if blocked.Load() && addr == zAddr.Load() {
				return nil, errors.New("no route to host")
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		}
	}
	a := w.start("alpha", nil, true, nil)
	seed := []Peer{{Addr: a.listenOn}}
	z := w.start("zeta", seed, true, nil)
	zAddr.Store(z.listenOn)
	b := w.start("beta", seed, true, nil)
	t.Cleanup(func() { a.stop(); b.stop(); z.stop() })
	eventually(t, 15*time.Second, "zeta knows it is outbound-only and dials beta", func() bool {
		return z.m.Reachable() == "no" && z.m.connTo("beta") != nil && machine(a, "zeta").OutboundOnly && machine(b, "zeta").OutboundOnly
	})
	if a.m.Reachable() != "yes" {
		t.Errorf("alpha: reachable %s", a.m.Reachable())
	}
	blocked.Store(false)
	eventually(t, 15*time.Second, "zeta is reachable again", func() bool {
		return z.m.Reachable() == "yes" && !machine(a, "zeta").OutboundOnly && a.m.AddrOf("zeta") == z.listenOn
	})
}

// The probe answers yes only for the asking machine's own certificate.
func TestReachProbeIsNoPortScanner(t *testing.T) {
	_, a, b, g := trio(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx := context.Background()
	if !a.m.dialBack(ctx, "beta", b.listenOn) {
		t.Error("beta is there")
	}
	if a.m.dialBack(ctx, "beta", g.listenOn) {
		t.Error("gamma's address passed as beta's")
	}
	t0 := time.Now()
	if a.m.dialBack(ctx, "beta", ln.Addr().String()) || time.Since(t0) < reachTimeout-time.Second {
		t.Error("an open port told apart from a machine that does not answer")
	}
}

func TestUsableAddr(t *testing.T) {
	w := newWorld(t, "alpha")
	a := w.start("alpha", nil, true, nil)
	t.Cleanup(a.stop)
	_, own, _ := net.SplitHostPort(a.listenOn)
	for _, c := range [][3]string{
		{"0.0.0.0:7777", "10.0.0.5:4242", "10.0.0.5:7777"},
		{"0.0.0.0:" + own, "127.0.0.1:4242", ""}, // through an SSH forward: that would be ourselves
		{"127.0.0.1:" + own, "10.0.0.5:4242", ""},
		{"127.0.0.1:1", "127.0.0.1:4242", "127.0.0.1:1"}, // several machines on one host
		{"127.0.0.1:1", "", "127.0.0.1:1"},
		{"127.0.0.1:1", "10.0.0.5:4242", ""}, // another host's loopback
		{"127.0.0.1:1", "ssh://gpu1", ""},
		{"10.0.0.5:1", "ssh://gpu1", "10.0.0.5:1"},
		{"ssh://user@gpu1", "10.0.0.5:4242", ""}, // never taken from another machine
		{"ssh://gpu1:22", "", ""},
		{"0.0.0.0:7777", "ssh://gpu1", ""},
	} {
		if got := a.m.usableAddr(c[0], c[1]); got != c[2] {
			t.Errorf("usableAddr(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

// Of two statements about whether a machine can be dialled the newer wins, whoever repeats it.
func TestNewerReachabilityWins(t *testing.T) {
	w := newWorld(t, "alpha")
	w.cfgHook = func(_ *node, c *Config) { c.NoGossipDial = true }
	a := w.start("alpha", nil, true, nil)
	t.Cleanup(a.stop)
	say := func(noListen bool, inc uint64, first bool) bool {
		mb := meshproto.Member{Name: "beta", Addr: "10.0.0.5:7777", ReachInc: inc, NoListen: noListen}
		return a.m.learnMember(mb, first)
	}
	want := func(step string, addr string, only bool) {
		t.Helper()
		if a.m.AddrOf("beta") != addr || a.m.outboundOnly("beta") != only {
			t.Errorf("%s: addr %q outbound-only %v", step, a.m.AddrOf("beta"), a.m.outboundOnly("beta"))
		}
	}
	say(false, 5, true)
	want("listens", "10.0.0.5:7777", false)
	if say(true, 5, false) {
		t.Error("no news, but reported as a change")
	}
	want("old hearsay", "10.0.0.5:7777", false)
	if !say(true, 6, false) {
		t.Error("news not reported as a change: it would not be passed on")
	}
	want("newer hearsay", "", true)
	say(false, 5, false)
	want("stale hearsay", "", true)
	say(false, 7, true)
	want("listens again", "10.0.0.5:7777", false)
}

func TestDialErrorsAreShown(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	b := w.start("beta", []Peer{{Machine: "alpha", Addr: "127.0.0.1:1"}}, false, nil)
	t.Cleanup(b.stop)
	eventually(t, 10*time.Second, "the reason is known", func() bool { return strings.Contains(b.m.DialErrors()["127.0.0.1:1"], "refused") })
}
