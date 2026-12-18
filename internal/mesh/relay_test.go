package mesh

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// line topology: alpha <-> beta <-> gamma, no alpha-gamma link.
func chain(t *testing.T) (*node, *node, *node) {
	w := newWorld(t, "beta", "alpha", "gamma")
	mk := func(name string, peers []Peer, listen bool) *node {
		n := w.start(name, peers, listen, nil)
		return n
	}
	_ = mk
	b := startNoGossip(w, "beta", nil)
	a := startNoGossip(w, "alpha", []Peer{{Machine: "beta", Addr: b.listenOn}})
	g := startNoGossip(w, "gamma", []Peer{{Machine: "beta", Addr: b.listenOn}})
	t.Cleanup(func() { a.stop(); b.stop(); g.stop() })
	eventually(t, 10*time.Second, "links", func() bool { return len(b.m.Peers()) == 2 && len(a.m.Peers()) == 1 && len(g.m.Peers()) == 1 })
	return a, b, g
}

func startNoGossip(w *world, name string, peers []Peer) *node {
	prev := noGossipForTests
	noGossipForTests = true
	defer func() { noGossipForTests = prev }()
	return w.start(name, peers, true, nil)
}

func TestRelayThroughThirdMachineOnceInOrder(t *testing.T) {
	a, _, g := chain(t)
	e := ent("gamma", "99999999", "worker")
	g.reg.Put(e)
	eventually(t, 10*time.Second, "alpha learns gamma's session through beta", func() bool { _, ok := a.reg.Get(e.ID); return ok })
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	to, _ := entity.MakeID("gamma", "99999999")
	if a.m.connTo("gamma") != nil {
		t.Fatal("alpha must not be linked to gamma")
	}
	const n = 50
	for i := 0; i < n; i++ {
		if res, d := a.m.Send(to, from, line(fmt.Sprintf("r-%03d", i), fmt.Sprintf("body-%03d", i)), 0); res != ResultQueued {
			t.Fatalf("%s %s", res, d)
		}
	}
	eventually(t, 20*time.Second, "all relayed", func() bool { return len(g.lines()) >= n })
	time.Sleep(200 * time.Millisecond)
	got := g.lines()
	if len(got) != n {
		t.Fatalf("delivered %d, want %d", len(got), n)
	}
	for i, l := range got {
		if !strings.Contains(l, fmt.Sprintf("body-%03d", i)) {
			t.Fatalf("out of order at %d: %s", i, l)
		}
	}
	eventually(t, 5*time.Second, "origin spool drained", func() bool { return a.sp.Stats().TotalDepth == 0 })
}

func TestRelayRefusesForgedOriginAndBackwardsAndHops(t *testing.T) {
	a, b, g := chain(t)
	g.reg.Put(ent("gamma", "99999999", "worker"))
	to, _ := entity.MakeID("gamma", "99999999")
	c := a.m.connTo("beta")
	call := func(d meshproto.Deliver) (string, string) {
		body, _ := json.Marshal(d)
		k, rep, err := c.Call(context.Background(), meshproto.ClassMsg, meshproto.KindDeliver, body)
		if err != nil || k == meshproto.KindError {
			return "error", fmt.Sprint(err)
		}
		var dr meshproto.DeliverReply
		_ = json.Unmarshal(rep, &dr)
		return dr.Result, dr.Detail
	}
	// sender entity not owned by the claimed origin
	evil, _ := entity.MakeID("beta", "bbbbbbbb")
	if r, _ := call(meshproto.Deliver{MsgID: "f1", From: evil, To: to, Origin: "alpha", Line: line("f1", "x")}); r != "error" {
		t.Fatalf("forged sender accepted: %s", r)
	}
	// origin nobody knows
	ghost, _ := entity.MakeID("zeta", "cccccccc")
	if r, _ := call(meshproto.Deliver{MsgID: "f2", From: ghost, To: to, Origin: "zeta", Line: line("f2", "x")}); r != "error" && r != ResultUnreachable {
		t.Fatalf("unknown origin relayed: %s", r)
	}
	// hop limit
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	if r, d := call(meshproto.Deliver{MsgID: "f3", From: from, To: to, Origin: "alpha", Hops: maxRelayHops, Line: line("f3", "x")}); r != ResultUnknownDestination || d != "hop limit" {
		t.Fatalf("hop limit: %s %s", r, d)
	}
	// never back to the machine it came from
	own, _ := entity.MakeID("alpha", "dddddddd")
	if r, _ := call(meshproto.Deliver{MsgID: "f4", From: from, To: own, Origin: "alpha", Line: line("f4", "x")}); r != ResultUnknownDestination {
		t.Fatalf("sent back: %s", r)
	}
	_ = b
	if len(g.lines()) != 0 {
		t.Fatalf("gamma received refused messages: %v", g.lines())
	}
}
