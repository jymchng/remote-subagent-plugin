package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// chainRPC is alpha -- beta -- gamma with every machine serving the RPC kinds; alpha and gamma
// have no direct link. gamma's server records what it was asked.
func chainRPC(t *testing.T) (a, b, g *node, ran *[]string) {
	t.Helper()
	var calls []string
	w := newWorld(t, "alpha", "beta", "gamma")
	w.cfgHook = func(n *node, cfg *Config) {
		reg := n.reg
		cfg.Local.Server = rpc.NewServer(rpc.ServerConfig{
			Machine: n.name, Registry: reg, Spawner: nil,
			Inventory: func() (string, []byte) {
				if n.name == "gamma" {
					calls = append(calls, "inventory")
				}
				return n.name + " line", []byte(`{"m":"` + n.name + `"}`)
			},
		})
	}
	prev := noGossipForTests
	noGossipForTests = true
	bn := w.start("beta", nil, true, nil)
	an := w.start("alpha", []Peer{{Machine: "beta", Addr: bn.listenOn}}, true, nil)
	gn := w.start("gamma", []Peer{{Machine: "beta", Addr: bn.listenOn}}, true, nil)
	noGossipForTests = prev
	t.Cleanup(func() { an.stop(); bn.stop(); gn.stop() })
	eventually(t, 10*time.Second, "links", func() bool {
		return len(bn.m.Peers()) == 2 && len(an.m.Peers()) == 1 && len(gn.m.Peers()) == 1
	})
	if an.m.connTo("gamma") != nil {
		t.Fatal("alpha must not be linked to gamma")
	}
	return an, bn, gn, &calls
}

func TestInventoryRelayedThroughThirdMachine(t *testing.T) {
	a, _, _, ran := chainRPC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	k, rep, err := a.m.Call(ctx, "gamma", meshproto.KindInventory, nil)
	if err != nil {
		t.Fatal(err)
	}
	var ir meshproto.InventoryReply
	if err := json.Unmarshal(rep, &ir); err != nil || k == meshproto.KindError {
		t.Fatalf("kind %s err %v body %s", k, err, rep)
	}
	if ir.Machine != "gamma" || ir.Line != "gamma line" {
		t.Fatalf("answered by %q %q, want gamma", ir.Machine, ir.Line)
	}
	if len(*ran) != 1 {
		t.Fatalf("gamma ran inventory %d times", len(*ran))
	}
}

// A refusal by the target travels back as a reply (not a transport error), like a direct call.
func TestStopRefusalThroughRelayIsAReply(t *testing.T) {
	a, _, _, _ := chainRPC(t)
	body, _ := json.Marshal(meshproto.StopRequest{ID: "gamma/aaaaaaaa"})
	k, rep, err := a.m.Call(context.Background(), "gamma", meshproto.KindStop, body)
	if err != nil {
		t.Fatalf("a refusal must be a reply, got transport error %v", err)
	}
	var eb meshproto.ErrorBody
	_ = json.Unmarshal(rep, &eb)
	if k != meshproto.KindError || eb.Code != rpc.CodeUnknownSess {
		t.Fatalf("kind %s body %s", k, rep)
	}
}

// With no relay path at all, nothing left this machine: the spawn is reported NOT sent.
func TestNoPathIsNotSent(t *testing.T) {
	a, b, _, _ := chainRPC(t)
	b.stop()
	eventually(t, 10*time.Second, "alpha lost beta", func() bool { return len(a.m.Peers()) == 0 })
	_, _, err := a.m.Call(context.Background(), "gamma", meshproto.KindSpawn, []byte(`{}`))
	if err == nil || !rpc.IsNotSent(err) {
		t.Fatalf("want a NotSent error, got %v", err)
	}
}

// A relay that has no link to the target says so, and the origin reports NOT sent (nothing went on).
func TestRelayWithoutLinkToTargetIsNotSent(t *testing.T) {
	a, _, g, _ := chainRPC(t)
	g.stop()
	eventually(t, 10*time.Second, "beta lost gamma", func() bool { return len(a.m.Peers()) == 1 })
	_, _, err := a.m.Call(context.Background(), "gamma", meshproto.KindInventory, nil)
	if err == nil || !rpc.IsNotSent(err) {
		t.Fatalf("want NotSent, got %v", err)
	}
}

func TestRelayRPCRefusesForgedOriginRepeatedHopsAndOtherKinds(t *testing.T) {
	a, _, _, _ := chainRPC(t)
	c := a.m.connTo("beta")
	call := func(r meshproto.RelayRPC) string {
		body, _ := json.Marshal(r)
		_, _, err := c.Call(context.Background(), meshproto.ClassRPC, meshproto.KindRelayRPC, body)
		var re interface{ Error() string }
		if errors.As(err, &re) && err != nil {
			return err.Error()
		}
		return ""
	}
	if got := call(meshproto.RelayRPC{Origin: "gamma", Target: "gamma", Kind: meshproto.KindInventory}); got == "" {
		t.Fatal("a forged origin was relayed")
	}
	if got := call(meshproto.RelayRPC{Origin: "alpha", Target: "gamma", Kind: meshproto.KindInventory, Hops: 1}); got == "" {
		t.Fatal("a request that was already relayed was relayed again")
	}
	if got := call(meshproto.RelayRPC{Origin: "alpha", Target: "gamma", Kind: meshproto.KindDeliver}); got == "" {
		t.Fatal("a non-RPC kind was relayed")
	}
	if got := call(meshproto.RelayRPC{Origin: "alpha", Target: "alpha", Kind: meshproto.KindInventory}); got == "" {
		t.Fatal("a request was relayed back to its origin")
	}
}

var _ = entity.StatusIdle
var _ = registry.New
var _ = spawn.CodeOf

// P04-R8: a revoked machine's sessions are `orphaned` (not merely unreachable) in every registry,
// and the new incarnation's own announcement replaces them.
func TestRevokedMachinesSessionsAreOrphaned(t *testing.T) {
	w, stores, a, b, g := revTrio(t)
	g.reg.Put(ent("gamma", "99999999", "worker"))
	eventually(t, 10*time.Second, "alpha and beta know worker", func() bool {
		_, x := a.reg.ByAlias("worker")
		_, y := b.reg.ByAlias("worker")
		return x && y
	})
	l, err := w.mesh.Revoke("gamma")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := stores["alpha"].store(mustJSON(l)); err != nil || !ok {
		t.Fatalf("founder store: %v %v", ok, err)
	}
	orphaned := func(n *node) bool {
		e, ok := n.reg.ByAlias("worker")
		return ok && e.Status == entity.StatusOrphaned
	}
	eventually(t, 10*time.Second, "worker orphaned on alpha and beta", func() bool { return orphaned(a) && orphaned(b) })
	time.Sleep(600 * time.Millisecond) // a link-down must not turn orphaned back into unreachable
	if !orphaned(a) || !orphaned(b) {
		t.Fatal("orphaned status was overwritten")
	}
	// the new incarnation announces its own entities: they replace the orphans
	fresh := ent("gamma", "88888888", "worker")
	b.reg.ReplaceMachine("gamma", []entity.Entity{fresh})
	if e, ok := b.reg.ByAlias("worker"); !ok || e.ID != fresh.ID || e.Status == entity.StatusOrphaned {
		t.Fatalf("the new incarnation did not replace the orphan: %+v", e)
	}
}

// ---- two relays: a -- b -- c -- d, each linked only to its neighbours.

func lineRPC(t *testing.T) (a, b, c, d *node, ran *[]string) {
	t.Helper()
	var calls []string
	w := newWorld(t, "bravo", "alpha", "charlie", "delta")
	w.cfgHook = func(n *node, cfg *Config) {
		cfg.Local.Server = rpc.NewServer(rpc.ServerConfig{
			Machine: n.name, Registry: n.reg, Spawner: nil,
			Inventory: func() (string, []byte) {
				calls = append(calls, n.name)
				return n.name + " line", []byte(`{"m":"` + n.name + `"}`)
			},
		})
	}
	prev := noGossipForTests
	noGossipForTests = true
	// bravo and charlie listen; alpha dials bravo, bravo dials charlie, charlie dials delta
	cn := w.start("charlie", nil, true, nil)
	dn := w.start("delta", []Peer{{Machine: "charlie", Addr: cn.listenOn}}, true, nil)
	bn := w.start("bravo", []Peer{{Machine: "charlie", Addr: cn.listenOn}}, true, nil)
	an := w.start("alpha", []Peer{{Machine: "bravo", Addr: bn.listenOn}}, true, nil)
	noGossipForTests = prev
	t.Cleanup(func() { an.stop(); bn.stop(); cn.stop(); dn.stop() })
	eventually(t, 10*time.Second, "line links", func() bool {
		return len(an.m.Peers()) == 1 && len(bn.m.Peers()) == 2 && len(cn.m.Peers()) == 2 && len(dn.m.Peers()) == 1
	})
	if an.m.connTo("delta") != nil || an.m.connTo("charlie") != nil || bn.m.connTo("delta") != nil {
		t.Fatal("the line must only have neighbour links")
	}
	return an, bn, cn, dn, &calls
}

func TestInventoryRelayedThroughTwoMachines(t *testing.T) {
	a, _, _, _, ran := lineRPC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	k, rep, err := a.m.Call(ctx, "delta", meshproto.KindInventory, nil)
	if err != nil || k == meshproto.KindError {
		t.Fatalf("kind %s err %v body %s", k, err, rep)
	}
	var ir meshproto.InventoryReply
	if err := json.Unmarshal(rep, &ir); err != nil || ir.Machine != "delta" || ir.Line != "delta line" {
		t.Fatalf("answered by %+v (%v)", ir, err)
	}
	if len(*ran) != 1 || (*ran)[0] != "delta" {
		t.Fatalf("who ran inventory: %v, want only delta once", *ran)
	}
}

// A refusal by the target travels back across both relays as a reply, like a direct call.
func TestStopRefusalThroughTwoRelaysIsAReply(t *testing.T) {
	a, _, _, _, _ := lineRPC(t)
	body, _ := json.Marshal(meshproto.StopRequest{ID: "delta/aaaaaaaa"})
	k, rep, err := a.m.Call(context.Background(), "delta", meshproto.KindStop, body)
	if err != nil {
		t.Fatalf("a refusal must be a reply, got transport error %v", err)
	}
	var eb meshproto.ErrorBody
	_ = json.Unmarshal(rep, &eb)
	if k != meshproto.KindError || eb.Code == "" || eb.Code == meshproto.CodeRelayUnreachable {
		t.Fatalf("kind %s body %s", k, rep)
	}
}

// If the far end is gone, nothing was sent: the origin reports NotSent, not "may have run".
func TestTwoRelaysNoPathIsNotSent(t *testing.T) {
	a, _, _, d, _ := lineRPC(t)
	d.stop()
	eventually(t, 10*time.Second, "charlie lost delta", func() bool { return len(a.m.Peers()) == 1 })
	time.Sleep(1700 * time.Millisecond)
	_, _, err := a.m.Call(context.Background(), "delta", meshproto.KindInventory, nil)
	if err == nil || !rpc.IsNotSent(err) {
		t.Fatalf("want NotSent, got %v", err)
	}
}

// Frames are aimed at charlie, which bravo is linked to directly: if bravo wrongly accepts one, it
// forwards it and charlie RUNS the request, which the tests see in `ran`. A refusal leaves ran empty.
func relayFrame(t *testing.T, a *node, r meshproto.RelayRPC) (refused bool) {
	t.Helper()
	body, _ := json.Marshal(r)
	_, _, err := a.m.connTo("bravo").Call(context.Background(), meshproto.ClassRPC, meshproto.KindRelayRPC, body)
	return err != nil
}

func TestPathOfThreeRelaysIsRefused(t *testing.T) {
	a, _, _, _, ran := lineRPC(t)
	// a legitimate-looking frame that has already crossed two relays (zulu, yankee) and now arrives
	// from alpha: bravo would be the third relay
	if !relayFrame(t, a, meshproto.RelayRPC{Origin: "zulu", Target: "charlie", Kind: meshproto.KindInventory, Hops: 2, Path: []string{"zulu", "yankee", "alpha"}}) {
		t.Fatal("a third relay was allowed")
	}
	if len(*ran) != 0 {
		t.Fatalf("a refused request still ran on %v", *ran)
	}
	// the same frame with two relays' worth of path (one relay crossed) is fine
	if relayFrame(t, a, meshproto.RelayRPC{Origin: "yankee", Target: "charlie", Kind: meshproto.KindInventory, Hops: 1, Path: []string{"yankee", "alpha"}}) {
		t.Fatal("a legitimate second relay was refused")
	}
	if len(*ran) != 1 || (*ran)[0] != "charlie" {
		t.Fatalf("ran %v, want charlie once", *ran)
	}
}

// The path must start at the origin, end at the machine the frame came from, and never repeat a
// machine or contain the relay itself; a request is never relayed back to a machine on its path.
func TestRelayRPCPathForgeryAndLoopsRefused(t *testing.T) {
	cases := map[string]meshproto.RelayRPC{
		"path does not end at the sender":   {Origin: "alpha", Target: "charlie", Kind: meshproto.KindInventory, Hops: 1, Path: []string{"alpha", "zulu"}},
		"path does not start at the origin": {Origin: "yankee", Target: "charlie", Kind: meshproto.KindInventory, Hops: 1, Path: []string{"zulu", "alpha"}},
		"hops understated against the path": {Origin: "zulu", Target: "charlie", Kind: meshproto.KindInventory, Hops: 0, Path: []string{"zulu", "yankee", "alpha"}},
		"relay already on the path":         {Origin: "bravo", Target: "charlie", Kind: meshproto.KindInventory, Hops: 1, Path: []string{"bravo", "alpha"}},
		"machine repeated on the path":      {Origin: "alpha", Target: "charlie", Kind: meshproto.KindInventory, Hops: 1, Path: []string{"alpha", "alpha"}},
		"relayed back to the origin":        {Origin: "alpha", Target: "alpha", Kind: meshproto.KindInventory, Path: []string{"alpha"}},
		"relayed back to a path member":     {Origin: "yankee", Target: "yankee", Kind: meshproto.KindInventory, Hops: 1, Path: []string{"yankee", "alpha"}},
	}
	for name, fr := range cases {
		t.Run(name, func(t *testing.T) {
			a, _, _, _, ran := lineRPC(t)
			if !relayFrame(t, a, fr) {
				t.Fatalf("%+v was accepted", fr)
			}
			if len(*ran) != 0 {
				t.Fatalf("a refused request still ran on %v", *ran)
			}
		})
	}
}
