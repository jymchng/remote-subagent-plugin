package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
)

// startGuest runs a guest called name whose sponsor is the machine sponsor, listening on a unix socket.
func (w *world) startGuest(name, sponsor string) (g *node, sock string) {
	w.t.Helper()
	dir := filepath.Join(w.root, name)
	id, err := pki.NewGuest(dir, w.mesh.Self.MeshID, name, w.mesh.Self.CACert())
	if err != nil {
		w.t.Fatal(err)
	}
	w.ids[name] = id
	sock = filepath.Join(dir, "g.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		w.t.Fatal(err)
	}
	old := w.cfgHook
	w.cfgHook = func(n *node, c *Config) {
		c.Listener, c.NoListen, c.NoGossipDial = ln, true, true
		c.ServerTLS = id.GuestServerTLS(func() string { return sponsor })
	}
	defer func() { w.cfgHook = old }()
	return w.start(name, nil, false, nil), sock
}

func (n *node) sponsorFor(t *testing.T, g *node, sock string) {
	t.Helper()
	err := n.m.AddGuest(g.name, n.id.GuestClientTLS(g.name, g.id.Fingerprint()), func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// guestWorld: alpha listens, beta dials it, box is a guest of beta.
func guestWorld(t *testing.T) (w *world, a, b, g *node, sock string) {
	w = newWorld(t, "alpha", "beta")
	a = w.start("alpha", nil, true, nil)
	b = w.start("beta", []Peer{{Machine: "alpha", Addr: a.listenOn}}, false, nil)
	g, sock = w.startGuest("box", "beta")
	b.sponsorFor(t, g, sock)
	t.Cleanup(func() { a.stop(); b.stop(); g.stop() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.m.WaitLinked(ctx, "box"); err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "box's end of the link", func() bool { return g.m.connTo("beta") != nil })
	return
}

// A guest's sessions are known to, and message with, a member that has no link to the guest.
func TestGuestThroughItsSponsor(t *testing.T) {
	_, a, b, g, _ := guestWorld(t)
	a.reg.Put(ent("alpha", "aaaaaaaa", "boss"))
	g.reg.Put(ent("box", "99999999", "worker"))
	eventually(t, 10*time.Second, "alpha knows worker, box knows boss", func() bool {
		_, ok := a.reg.ByAlias("worker")
		_, ok2 := g.reg.ByAlias("boss")
		return ok && ok2
	})
	eventually(t, 10*time.Second, "alpha knows whose guest box is and the way to it", func() bool {
		mi := machine(a, "box")
		return mi.Sponsor == "beta" && mi.Path == "relayed via beta" && mi.OutboundOnly
	})
	if mi := machine(b, "box"); mi.Sponsor != "beta" || mi.Path != "ssh" {
		t.Errorf("beta's view of box: %+v", mi)
	}
	worker, boss := entity.ID("box/99999999"), entity.ID("alpha/aaaaaaaa")
	if res, d := a.m.Send(worker, boss, line("g-1", "down"), 0); res != ResultQueued {
		t.Fatalf("%s %s", res, d)
	}
	if res, d := g.m.Send(boss, worker, line("g-2", "up"), 0); res != ResultQueued {
		t.Fatalf("%s %s", res, d)
	}
	eventually(t, 10*time.Second, "both arrive", func() bool { return len(g.lines()) == 1 && len(a.lines()) == 1 })
}

// The guest is told apart from a member by its certificate, in both directions.
func TestGuestLinkIsPinned(t *testing.T) {
	w, a, b, g, sock := guestWorld(t)
	dial := func(context.Context) (net.Conn, error) { return net.Dial("unix", sock) }
	try := func(n *node, pin string) error {
		n.m.RemoveGuest("box")
		if err := n.m.AddGuest("box", n.id.GuestClientTLS("box", pin), dial); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		return n.m.WaitLinked(ctx, "box")
	}
	if try(b, w.mesh.Self.Fingerprint()) == nil {
		t.Error("a certificate other than the pinned one was accepted")
	}
	if try(a, g.id.Fingerprint()) == nil {
		t.Error("the guest accepted a member that is not its sponsor")
	}
	a.m.RemoveGuest("box")
	if err := try(b, g.id.Fingerprint()); err != nil {
		t.Errorf("the sponsor came back: %v", err)
	}
	if err := b.m.AddGuest("alpha", nil, dial); !errors.Is(err, ErrMember) {
		t.Errorf("a guest took a member's name: %v", err)
	}
	// nothing signed by the guest itself convinces a member
	sig, cert, err := g.id.SignFrame([]byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if a.id.VerifyFrame("box", []byte("x"), sig, cert) == nil {
		t.Error("a member trusts the guest's own signature")
	}
}

// A guest's host may be hostile: what it may not do is refused by its sponsor.
func TestGuestMayOnlySpeakForItself(t *testing.T) {
	_, _, b, g, _ := guestWorld(t)
	c := g.m.connTo("beta")
	if c == nil {
		t.Fatal("no link")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call := func(kind string, v any) error {
		body, _ := json.Marshal(v)
		_, _, err := c.Call(ctx, meshproto.ClassRPC, kind, body)
		return err
	}
	for kind, v := range map[string]any{
		meshproto.KindRelayRPC:     meshproto.RelayRPC{Origin: "box", Target: "alpha", Kind: meshproto.KindSpawn, Path: []string{"box"}},
		meshproto.KindSpawn:        struct{}{},
		meshproto.KindStop:         struct{}{},
		meshproto.KindJoinOpen:     meshproto.JoinOpen{},
		meshproto.KindDeliver:      meshproto.Deliver{MsgID: "x", From: "alpha/aaaaaaaa", To: "beta/bbbbbbbb", Origin: "alpha", Line: line("x", "x")},
		meshproto.KindRegistry:     meshproto.Registry{Machine: "box", Seq: 1 << 60, Entities: []entity.Entity{ent("alpha", "aaaaaaaa", "evil")}},
		meshproto.KindGossip:       meshproto.Gossip{Self: meshproto.Member{Name: "alpha", State: meshproto.MemberLeft}},
		meshproto.KindAliasReserve: meshproto.AliasReserve{Alias: "evil", ID: "alpha/aaaaaaaa"},
	} {
		if call(kind, v) == nil {
			t.Errorf("%s from a guest was accepted", kind)
		}
	}
	// its opinion of others is not taken either
	if err := call(meshproto.KindGossip, meshproto.Gossip{Self: meshproto.Member{Name: "box", State: meshproto.MemberAlive},
		Members: []meshproto.Member{{Name: "mallory", Addr: "10.0.0.9:7777", State: meshproto.MemberAlive}}}); err != nil {
		t.Fatal(err)
	}
	g.m.learnMember(meshproto.Member{Name: "eve", Addr: "10.0.0.8:7777", State: meshproto.MemberAlive}, true)
	for range 30 { // the exchange of tables that beta starts, with a random peer
		b.m.antiEntropyOnce(ctx)
	}
	if b.m.knownMachine("mallory") || b.m.knownMachine("eve") {
		t.Error("beta learned a member from a guest")
	}
}

// A message for a machine whose relay lost its link goes out as soon as the relay has the link back, not at the next
// slow retry (30 s by default), whether the link was away for a moment or for longer.
func TestHeldMessageLeavesWhenTheRelayHasItsLinkBack(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	w.cfgHook = func(_ *node, c *Config) { c.RetryMax = time.Hour }
	a := w.start("alpha", nil, true, nil)
	b := w.start("beta", []Peer{{Machine: "alpha", Addr: a.listenOn}}, false, nil)
	g, sock := w.startGuest("box", "beta")
	t.Cleanup(func() { a.stop(); b.stop(); g.stop() })
	var away atomic.Bool
	err := b.m.AddGuest("box", b.id.GuestClientTLS("box", g.id.Fingerprint()), func(context.Context) (net.Conn, error) {
		if away.Load() {
			return nil, errors.New("away")
		}
		return net.Dial("unix", sock)
	})
	if err != nil {
		t.Fatal(err)
	}
	a.reg.Put(ent("alpha", "aaaaaaaa", "boss"))
	g.reg.Put(ent("box", "99999999", "worker"))
	eventually(t, 10*time.Second, "alpha sees worker through beta", func() bool {
		_, ok := a.reg.ByAlias("worker")
		return ok && a.m.relayPath("box") != ""
	})
	for i, d := range []time.Duration{0, 600 * time.Millisecond} {
		away.Store(d > 0)
		b.conn("box").Close()
		if res, why := a.m.Send("box/99999999", "alpha/aaaaaaaa", line(fmt.Sprintf("h-%d", i), "hello"), 0); res != ResultQueued {
			t.Fatalf("%s %s", res, why)
		}
		time.Sleep(d)
		away.Store(false)
		eventually(t, 10*time.Second, fmt.Sprintf("message %d arrives", i), func() bool { return len(g.lines()) == i+1 })
	}
}

// A guest reaches the other members through its sponsor only; it must not take them for dead, nor they it.
func TestGuestAndMembersStayAlive(t *testing.T) {
	_, a, _, g, _ := guestWorld(t)
	eventually(t, 10*time.Second, "they know each other", func() bool { return g.m.knownMachine("alpha") && a.m.knownMachine("box") })
	for end := time.Now().Add(6 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if s := g.m.swimStateOf("alpha"); s != "" {
			t.Fatalf("box holds alpha %s", s)
		}
		if s := a.m.swimStateOf("box"); s != "" {
			t.Fatalf("alpha holds box %s", s)
		}
	}
}

// An alias a member holds is refused to a guest's session, though the guest can ask only its sponsor.
func TestGuestAliasIsMeshWide(t *testing.T) {
	_, a, b, g, _ := guestWorld(t)
	a.reg.Put(ent("alpha", "aaaaaaaa", "taken"))
	eventually(t, 10*time.Second, "beta knows it", func() bool { _, ok := b.reg.ByAlias("taken"); return ok })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := g.m.ReserveAliasQuorum(ctx, "taken", "box/99999999"); err == nil {
		t.Error("the alias was granted twice")
	}
	if _, _, err := g.m.ReserveAliasQuorum(ctx, "free", "box/99999999"); err != nil {
		t.Errorf("a free alias was refused: %v", err)
	}
}

// Any member can use a host registered at another one: its guest starts when the request arrives.
func TestHostOfAnotherMember(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	ensured := make(chan string, 4)
	w.cfgHook = func(n *node, c *Config) {
		if n.name == "beta" {
			c.Hosts = func() []string { return []string{"gpu1"} }
			c.EnsureGuest = func(_ context.Context, host string) error {
				ensured <- host
				return coded("ssh_auth_failed", "Permission denied (publickey).")
			}
		}
	}
	a := w.start("alpha", nil, true, nil)
	b := w.start("beta", []Peer{{Machine: "alpha", Addr: a.listenOn}}, false, nil)
	t.Cleanup(func() { a.stop(); b.stop() })
	eventually(t, 10*time.Second, "alpha knows beta's host", func() bool { return a.m.HostSponsor("gpu1") == "beta" })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, err := a.m.connTo("beta").Call(ctx, meshproto.ClassRPC, meshproto.KindRelayRPC, mustJSON(meshproto.RelayRPC{
		Origin: "alpha", Target: "gpu1", Kind: meshproto.KindInventory, Path: []string{"alpha"}}))
	if err == nil || len(ensured) != 1 || !strings.Contains(err.Error(), "ssh_auth_failed") {
		t.Errorf("err %v, ensured %d", err, len(ensured))
	}
}
