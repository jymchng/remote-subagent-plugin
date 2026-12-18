package mesh

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// trio starts alpha (founder) and beta, gamma that know ONLY alpha, as after `rsap mesh join`.
func trio(t *testing.T) (*world, *node, *node, *node) {
	w := newWorld(t, "alpha", "beta", "gamma")
	a := w.start("alpha", nil, true, nil)
	seed := []Peer{{Machine: "", Addr: a.listenOn}}
	b := w.start("beta", seed, true, nil)
	g := w.start("gamma", seed, true, nil)
	t.Cleanup(func() { a.stop(); b.stop(); g.stop() })
	return w, a, b, g
}

func TestJoinersFindEachOtherThroughTheSeed(t *testing.T) {
	_, a, b, g := trio(t)
	eventually(t, 10*time.Second, "every machine linked to every other", func() bool {
		return len(a.m.Peers()) == 2 && len(b.m.Peers()) == 2 && len(g.m.Peers()) == 2
	})
}

// A message from beta to gamma travels beta -> gamma directly, though neither was configured
// with the other's address.
func TestMessageBetweenJoiners(t *testing.T) {
	_, _, b, g := trio(t)
	g.reg.Put(ent("gamma", "99999999", "worker"))
	b.reg.Put(ent("beta", "bbbbbbbb", "boss"))
	eventually(t, 10*time.Second, "beta knows worker", func() bool { _, ok := b.reg.ByAlias("worker"); return ok })
	eventually(t, 10*time.Second, "beta linked to gamma", func() bool { return b.m.connTo("gamma") != nil })
	to, _ := entity.MakeID("gamma", "99999999")
	from, _ := entity.MakeID("beta", "bbbbbbbb")
	if res, d := b.m.Send(to, from, line("j-1", "hello"), 0); res != ResultQueued {
		t.Fatalf("%s %s", res, d)
	}
	eventually(t, 10*time.Second, "gamma got it", func() bool { return len(g.lines()) == 1 })
}

func TestMachinesListShowsLearnedMembers(t *testing.T) {
	_, _, b, _ := trio(t)
	eventually(t, 10*time.Second, "beta lists gamma as up", func() bool {
		for _, mi := range b.m.Machines() {
			if mi.Name == "gamma" && mi.Up {
				return true
			}
		}
		return false
	})
}

// Hearsay never replaces an address learned from the machine itself.
func TestHearsayDoesNotRewriteAddress(t *testing.T) {
	_, a, _, _ := trio(t)
	a.m.learn("gamma", "10.0.0.1:1", "", false)
	eventually(t, 10*time.Second, "first-hand address known", func() bool { return len(a.m.Peers()) == 2 })
	a.m.learn("gamma", "10.9.9.9:9", "", false)
	a.m.kmu.Lock()
	got := a.m.known["gamma"].addr
	a.m.kmu.Unlock()
	if got == "10.9.9.9:9" {
		t.Fatalf("hearsay rewrote the address: %s", got)
	}
	_ = fmt.Sprint
}

// `rsap down` is announced: the others show "left" (not a failure) and keep the sessions as
// unreachable; when the machine comes back it is alive again.
func TestGracefulLeaveIsAnnounced(t *testing.T) {
	_, a, b, g := trio(t)
	eventually(t, 10*time.Second, "full mesh", func() bool { return len(a.m.Peers()) == 2 && len(b.m.Peers()) == 2 })
	g.reg.Put(ent("gamma", "99999999", "worker"))
	eventually(t, 10*time.Second, "alpha knows worker", func() bool { _, ok := a.reg.ByAlias("worker"); return ok })
	g.stop()
	left := func(n *node) bool {
		for _, mi := range n.m.Machines() {
			if mi.Name == "gamma" {
				return mi.Left && !mi.Up
			}
		}
		return false
	}
	eventually(t, 10*time.Second, "alpha and beta show gamma as left", func() bool { return left(a) && left(b) })
	// the link-down handler marks the sessions a moment after the link closes
	eventually(t, 10*time.Second, "gamma's session stays, unreachable", func() bool {
		e, ok := a.reg.ByAlias("worker")
		return ok && e.Status == entity.StatusUnreachable
	})
	if st := a.m.swimStateOf("gamma"); st == meshproto.MemberDead || st == meshproto.MemberSuspect {
		t.Fatalf("a machine that said goodbye must not be suspected or declared dead: %s", st)
	}
}

// The goodbye must carry our incarnation, or peers that hold a higher one for us ignore it and
// later declare us dead (this flaked about 1 run in 60 before).
func TestLeaveFrameCarriesIncarnation(t *testing.T) {
	_, a, _, _ := trio(t)
	var g meshproto.Gossip
	if err := json.Unmarshal(a.m.leaveBody(), &g); err != nil {
		t.Fatal(err)
	}
	if g.Self.State != meshproto.MemberLeft || g.Self.Inc == 0 || g.Self.Inc != a.m.selfIncarnation() {
		t.Fatalf("leave frame %+v, want state left with our incarnation %d", g.Self, a.m.selfIncarnation())
	}
}
