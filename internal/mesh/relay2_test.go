package mesh

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// A message crosses two relays, as a spawn does: alpha <-> beta <-> gamma <-> delta.
func TestMessageThroughTwoRelays(t *testing.T) {
	w := newWorld(t, "beta", "alpha", "gamma", "delta")
	b := startNoGossip(w, "beta", nil)
	a := startNoGossip(w, "alpha", []Peer{{Machine: "beta", Addr: b.listenOn}})
	g := startNoGossip(w, "gamma", []Peer{{Machine: "beta", Addr: b.listenOn}})
	d := startNoGossip(w, "delta", []Peer{{Machine: "gamma", Addr: g.listenOn}})
	t.Cleanup(func() { a.stop(); b.stop(); g.stop(); d.stop() })
	eventually(t, 10*time.Second, "links", func() bool {
		return len(a.m.Peers()) == 1 && len(b.m.Peers()) == 2 && len(g.m.Peers()) == 2 && len(d.m.Peers()) == 1
	})
	exchange(t, a, d)
}

// desk and the guest of laptop reach each other: both machines only dial cloud, so the way is
// desk - cloud - laptop - guest. (Found with four real machines and 2.10.1: the messages stayed queued for ever.)
func TestGuestAndMemberBehindTheSameRelay(t *testing.T) {
	w := newWorld(t, "cloud", "laptop", "desk")
	c := w.start("cloud", nil, true, nil)
	w.cfgHook = func(_ *node, c *Config) { c.NoListen = true }
	l := w.start("laptop", []Peer{{Machine: "cloud", Addr: c.listenOn}}, false, nil)
	k := w.start("desk", []Peer{{Machine: "cloud", Addr: c.listenOn}}, false, nil)
	g, sock := w.startGuest("box", "laptop")
	l.sponsorFor(t, g, sock)
	g2, sock2 := w.startGuest("box2", "desk")
	k.sponsorFor(t, g2, sock2)
	t.Cleanup(func() { c.stop(); l.stop(); k.stop(); g.stop(); g2.stop() })
	eventually(t, 10*time.Second, "desk knows the way to the guest", func() bool {
		return machine(k, "box").Path == "relayed via cloud and laptop"
	})
	exchange(t, k, g)
	exchange(t, g, g2) // two guests of different sponsors: three relays
	// and nobody takes anybody for dead meanwhile
	all := []*node{c, l, k, g, g2}
	for end := time.Now().Add(6 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		for _, x := range all {
			for _, y := range all {
				if s := x.m.swimStateOf(y.name); x != y && s != "" {
					t.Fatalf("%s holds %s %s", x.name, y.name, s)
				}
			}
		}
	}
	g.stop() // but a guest that is gone is found out, by all
	eventually(t, 20*time.Second, "box is dead or gone for desk, cloud and box2", func() bool {
		return k.m.swimStateOf("box") != "" && c.m.swimStateOf("box") != "" && g2.m.swimStateOf("box") != ""
	})
}

// A guest carries nothing for other machines, not even when there is no other way.
func TestGuestIsNoRelay(t *testing.T) {
	_, _, b, _, _ := guestWorld(t)
	for _, c := range b.m.relayCandidates("elsewhere") {
		if c.Peer().Machine == "box" {
			t.Fatal("a guest is offered as a relay")
		}
	}
}

// exchange sends five messages each way at once and wants each of them once.
func exchange(t *testing.T, x, y *node) {
	t.Helper()
	ex, ey := ent(x.name, "aaaaaaaa", x.name+"-for-"+y.name), ent(y.name, "99999999", y.name+"-for-"+x.name)
	x.reg.Put(ex)
	y.reg.Put(ey)
	eventually(t, 10*time.Second, "the sessions know each other", func() bool {
		_, ok := x.reg.Get(ey.ID)
		_, ok2 := y.reg.Get(ex.ID)
		return ok && ok2
	})
	nx, ny := len(x.lines()), len(y.lines())
	send := func(n *node, to, from entity.ID, i int) {
		if res, d := n.m.Send(to, from, line(fmt.Sprintf("%s-%s-%d", x.name, n.name, i), "hello"), 0); res != ResultQueued {
			t.Fatalf("%s %s", res, d)
		}
	}
	for i := range 5 {
		send(x, ey.ID, ex.ID, i)
		send(y, ex.ID, ey.ID, i)
	}
	eventually(t, 15*time.Second, x.name+" and "+y.name+" hear each other", func() bool {
		return len(y.lines()) >= ny+5 && len(x.lines()) >= nx+5
	})
	time.Sleep(200 * time.Millisecond)
	if len(y.lines()) != ny+5 || len(x.lines()) != nx+5 {
		t.Fatalf("not once each: %d and %d", len(y.lines())-ny, len(x.lines())-nx)
	}
}

// A host nobody has used yet is known to, and started for, a machine that reaches its sponsor through another one, and
// forgotten there when it is taken off the list. (Found on four computers: "unknown machine".)
func TestColdHostBehindARelay(t *testing.T) {
	w := newWorld(t, "cloud", "laptop", "desk")
	c := w.start("cloud", nil, true, nil)
	var gone atomic.Bool
	ensured := make(chan string, 4)
	w.cfgHook = func(n *node, c *Config) {
		c.NoListen = true
		if n.name == "desk" {
			c.Hosts = func() []string {
				if gone.Load() {
					return nil
				}
				return []string{"box"}
			}
			c.EnsureGuest = func(_ context.Context, host string) error {
				ensured <- host
				return coded("ssh_auth_failed", "no")
			}
		}
	}
	l := w.start("laptop", []Peer{{Machine: "cloud", Addr: c.listenOn}}, false, nil)
	k := w.start("desk", []Peer{{Machine: "cloud", Addr: c.listenOn}}, false, nil)
	t.Cleanup(func() { c.stop(); l.stop(); k.stop() })
	eventually(t, 15*time.Second, "laptop knows desk's host", func() bool { return l.m.HostSponsor("box") == "desk" })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	kind, body, err := l.m.Call(ctx, "box", meshproto.KindInventory, nil)
	if err != nil || kind != meshproto.KindError || !strings.Contains(string(body), "ssh_auth_failed") || len(ensured) != 1 {
		t.Fatalf("kind %s body %s err %v, ensured %d", kind, body, err, len(ensured))
	}
	gone.Store(true)
	k.m.AnnounceHosts()
	eventually(t, 15*time.Second, "laptop forgets it", func() bool { return l.m.HostSponsor("box") == "" })
}
