package mesh

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/spool"
)

// noGossipForTests makes world.start build meshes that do not dial machines learned by gossip.
var noGossipForTests bool

// node is one machine: its own registry, spool, dedup and mesh, with a fake "router" that
// records what would have been written into the session sockets.
type node struct {
	name string
	dir  string
	id   *pki.Identity
	reg  *registry.Registry
	sp   *spool.Spool
	dd   *spool.Dedup
	m    *Mesh

	mu       sync.Mutex
	got      []string // delivered lines, in arrival order (the `line` text)
	deliver  func(to entity.ID, line []byte) (string, string)
	listenOn string
}

func (n *node) lines() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.got...)
}

type world struct {
	cfgHook func(n *node, cfg *Config) // tests adjust a node's Config before New
	t       *testing.T
	root    string
	mesh    *pki.Mesh // the founder's signer
	ids     map[string]*pki.Identity
}

// newWorld creates a mesh with machines a and b already joined (the real join path).
func newWorld(t *testing.T, machines ...string) *world {
	t.Helper()
	root := t.TempDir()
	w := &world{t: t, root: root, ids: map[string]*pki.Identity{}}
	founder := machines[0]
	m, err := pki.Init(filepath.Join(root, founder, "pki"), founder, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	w.mesh = m
	w.ids[founder] = m.Self
	for _, name := range machines[1:] {
		tokStr, err := m.NewToken(time.Hour, 1, []string{"127.0.0.1:0"})
		if err != nil {
			t.Fatal(err)
		}
		tok, err := pki.ParseToken(tokStr)
		if err != nil {
			t.Fatal(err)
		}
		// the join runs over real loopback TCP with the pinned join TLS, as the daemon does
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s := tls.Server(c, m.JoinServerTLS())
			defer s.Close()
			m.ServeJoin(s)
		}()
		raw, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		cc := tls.Client(raw, pki.JoinClientTLS(tok))
		id, err := pki.Join(tok, name, pki.JoinOverConn(cc))
		cc.Close()
		ln.Close()
		if err != nil {
			t.Fatalf("join %s: %v", name, err)
		}
		w.ids[name] = id
	}
	return w
}

func ent(machine, short, alias string) entity.Entity {
	id, _ := entity.MakeID(machine, short)
	return entity.Entity{ID: id, Machine: machine, Alias: alias, Role: entity.RoleBG, Label: entity.LabelRemote,
		Status: entity.StatusIdle, Socket: "/nonexistent/" + short + ".sock"}
}

// start builds and starts one node. peers maps machine name to address.
func (w *world) start(name string, peers []Peer, listen bool, existing *node) *node {
	w.t.Helper()
	n := existing
	if n == nil {
		n = &node{name: name, dir: filepath.Join(w.root, name)}
		n.id = w.ids[name]
		n.reg = registry.New(name)
	}
	var err error
	n.sp, err = spool.Open(filepath.Join(n.dir, "spool"), spool.Options{FreeDisk: func(string) (uint64, error) { return 1 << 40, nil }})
	if err != nil {
		w.t.Fatal(err)
	}
	n.dd, err = spool.OpenDedup(filepath.Join(n.dir, "dedup"), spool.DedupOptions{})
	if err != nil {
		w.t.Fatal(err)
	}
	cfg := Config{
		NoGossipDial: noGossipForTests,
		Machine:      name, MeshID: n.id.MeshID, Build: "test", Registry: n.reg, Spool: n.sp, Dedup: n.dd,
		Peers:     peers,
		SignFrame: n.id.SignFrame, VerifyFrame: n.id.VerifyFrame,
		ClientTLS: n.id.ClientTLS, ServerTLS: n.id.ServerTLS(), PeerName: pki.PeerName,
		LinkOptions: link.Options{PingInterval: 200 * time.Millisecond, DeadTimeout: 1500 * time.Millisecond,
			BackoffMin: 50 * time.Millisecond, BackoffMax: 300 * time.Millisecond},
		RetryMin: 30 * time.Millisecond, RetryMax: 300 * time.Millisecond, RegistryEach: 300 * time.Millisecond,
		Local: Local{Deliver: func(ctx context.Context, to entity.ID, line []byte, env DeliverEnv) (string, string) {
			n.mu.Lock()
			fn := n.deliver
			n.mu.Unlock()
			if fn != nil {
				return fn(to, line)
			}
			n.mu.Lock()
			n.got = append(n.got, string(line))
			n.mu.Unlock()
			return ResultDelivered, ""
		}},
	}
	if listen {
		cfg.ListenAddr = n.listenOn
		if cfg.ListenAddr == "" {
			cfg.ListenAddr = "127.0.0.1:0"
		}
	}
	if w.cfgHook != nil {
		w.cfgHook(n, &cfg)
	}
	n.m, err = New(cfg)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := n.m.Start(context.Background()); err != nil {
		w.t.Fatal(err)
	}
	if listen {
		n.listenOn = n.m.ListenAddr()
	}
	return n
}

// stop shuts the node's mesh and stores down cleanly (a graceful stop).
func (n *node) stop() {
	n.m.Close()
	n.sp.Close()
	n.dd.Close()
}

func eventually(t *testing.T, d time.Duration, what string, f func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// pair starts a (listening) and b (dialling a).
func pair(t *testing.T) (*world, *node, *node) {
	w := newWorld(t, "alpha", "beta")
	a := w.start("alpha", nil, true, nil)
	b := w.start("beta", []Peer{{Machine: "alpha", Addr: a.listenOn}}, false, nil)
	t.Cleanup(func() { a.stop(); b.stop() })
	eventually(t, 10*time.Second, "link up on both sides", func() bool {
		return len(a.m.Peers()) == 1 && len(b.m.Peers()) == 1
	})
	return w, a, b
}

func line(msgID, body string) []byte {
	return []byte(fmt.Sprintf(`{"msgV":1,"msg_id":%q,"from":"uds:/x","message":{"role":"user","content":%q}}`, msgID, body))
}

func TestLinkUpAndRegistryExchange(t *testing.T) {
	_, a, b := pair(t)
	a.reg.Put(ent("alpha", "aaaaaaaa", "builder"))
	b.reg.Put(ent("beta", "bbbbbbbb", "tester"))
	eventually(t, 5*time.Second, "alpha sees beta's entity", func() bool { _, ok := a.reg.ByAlias("tester"); return ok })
	eventually(t, 5*time.Second, "beta sees alpha's entity", func() bool { _, ok := b.reg.ByAlias("builder"); return ok })
	e, _ := a.reg.ByAlias("tester")
	if e.Machine != "beta" {
		t.Fatalf("machine %q", e.Machine)
	}
	// removing an entity propagates
	b.reg.Remove("beta/bbbbbbbb")
	eventually(t, 5*time.Second, "removal propagates", func() bool { _, ok := a.reg.ByAlias("tester"); return !ok })
}

func TestSendDeliversOnceInOrder(t *testing.T) {
	_, a, b := pair(t)
	b.reg.Put(ent("beta", "bbbbbbbb", "tester"))
	a.reg.Put(ent("alpha", "aaaaaaaa", "builder"))
	eventually(t, 5*time.Second, "alpha knows tester", func() bool { _, ok := a.reg.ByAlias("tester"); return ok })
	to, _ := entity.MakeID("beta", "bbbbbbbb")
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	const n = 300
	for i := 0; i < n; i++ {
		res, d := a.m.Send(to, from, line(fmt.Sprintf("m-%04d", i), fmt.Sprintf("body-%04d", i)), 0)
		if res != ResultQueued {
			t.Fatalf("send %d: %s %s", i, res, d)
		}
	}
	eventually(t, 20*time.Second, "all delivered", func() bool { return len(b.lines()) >= n })
	time.Sleep(200 * time.Millisecond)
	got := b.lines()
	if len(got) != n {
		t.Fatalf("delivered %d, want %d (duplicates or loss)", len(got), n)
	}
	for i, l := range got {
		if !strings.Contains(l, fmt.Sprintf("body-%04d", i)) {
			t.Fatalf("position %d out of order: %s", i, l)
		}
	}
	eventually(t, 5*time.Second, "spool drained", func() bool { return a.sp.Stats().TotalDepth == 0 })
}

func TestSendUnknownAndLocalDestinations(t *testing.T) {
	_, a, _ := pair(t)
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	ghost, _ := entity.MakeID("beta", "dddddddd")
	if res, _ := a.m.Send(ghost, from, line("x", "y"), 0); res != ResultUnknownDestination {
		t.Fatalf("unknown remote: %s", res)
	}
	a.reg.Put(ent("alpha", "cccccccc", "local"))
	own, _ := entity.MakeID("alpha", "cccccccc")
	if res, _ := a.m.Send(own, from, line("x", "y"), 0); res != ResultUnknownDestination {
		t.Fatalf("local entity must not go through the mesh: %s", res)
	}
}

// D14: a machine that is away keeps its entities (marked unreachable), messages queue, and they
// are delivered in order, once, when it comes back.
func TestPartitionQueuesAndResumes(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a := w.start("alpha", nil, true, nil)
	b := w.start("beta", []Peer{{Machine: "alpha", Addr: a.listenOn}}, false, nil)
	defer a.stop()
	eventually(t, 10*time.Second, "link up", func() bool { return len(a.m.Peers()) == 1 && len(b.m.Peers()) == 1 })
	b.reg.Put(ent("beta", "bbbbbbbb", "tester"))
	eventually(t, 5*time.Second, "alpha sees tester", func() bool { _, ok := a.reg.ByAlias("tester"); return ok })
	to, _ := entity.MakeID("beta", "bbbbbbbb")
	from, _ := entity.MakeID("alpha", "aaaaaaaa")

	b.stop() // beta goes away
	eventually(t, 10*time.Second, "alpha notices", func() bool { return len(a.m.Peers()) == 0 })
	// the link drops out of Peers a moment before its sessions are marked
	eventually(t, 5*time.Second, "beta's entity stays, marked unreachable", func() bool {
		e, _ := a.reg.Get(to)
		return e != nil && e.Status == entity.StatusUnreachable
	})
	for i := 0; i < 50; i++ {
		if res, d := a.m.Send(to, from, line(fmt.Sprintf("p-%03d", i), fmt.Sprintf("part-%03d", i)), 0); res != ResultQueued {
			t.Fatalf("send while away: %s %s", res, d)
		}
	}
	if q := a.sp.Stats().TotalDepth; q != 50 {
		t.Fatalf("queued %d, want 50", q)
	}

	// beta comes back (same stores: it was a graceful stop)
	b2 := w.start("beta", []Peer{{Machine: "alpha", Addr: a.listenOn}}, false, b)
	defer b2.stop()
	eventually(t, 20*time.Second, "all 50 delivered after rejoin", func() bool { return len(b2.lines()) >= 50 })
	time.Sleep(200 * time.Millisecond)
	got := b2.lines()
	if len(got) != 50 {
		t.Fatalf("delivered %d, want exactly 50", len(got))
	}
	for i, l := range got {
		if !strings.Contains(l, fmt.Sprintf("part-%03d", i)) {
			t.Fatalf("position %d: %s", i, l)
		}
	}
}

// A message that the owner already delivered is not delivered again when the origin retries it
// (the ack was lost): dedup answers "delivered" without redelivery.
func TestRetryAfterLostAckIsDeduplicated(t *testing.T) {
	_, a, b := pair(t)
	b.reg.Put(ent("beta", "bbbbbbbb", "tester"))
	eventually(t, 5*time.Second, "alpha sees tester", func() bool { _, ok := a.reg.ByAlias("tester"); return ok })
	to, _ := entity.MakeID("beta", "bbbbbbbb")
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	if res, _ := a.m.Send(to, from, line("same-id", "once"), 0); res != ResultQueued {
		t.Fatal(res)
	}
	eventually(t, 10*time.Second, "delivered", func() bool { return len(b.lines()) == 1 })
	eventually(t, 5*time.Second, "acked", func() bool { return a.sp.Stats().TotalDepth == 0 })
	// the origin "retries" the same msg_id (as if the ack had been lost): the spool dedups the
	// repeated append locally, and if it does reach the owner, dedup stops the redelivery.
	for i := 0; i < 5; i++ {
		a.m.Send(to, from, line("same-id", "once"), 0)
	}
	time.Sleep(500 * time.Millisecond)
	if n := len(b.lines()); n != 1 {
		t.Fatalf("a repeated msg_id was delivered %d times", n)
	}
}

// A message from a machine that claims to be another machine's entity is refused.
func TestForgedSenderRefused(t *testing.T) {
	_, a, b := pair(t)
	b.reg.Put(ent("beta", "bbbbbbbb", "tester"))
	eventually(t, 5*time.Second, "alpha sees tester", func() bool { _, ok := a.reg.ByAlias("tester"); return ok })
	to, _ := entity.MakeID("beta", "bbbbbbbb")
	forged, _ := entity.MakeID("gamma", "ffffffff") // alpha claims to be gamma
	a.m.Send(to, forged, line("forge", "evil"), 0)
	time.Sleep(700 * time.Millisecond)
	if n := len(b.lines()); n != 0 {
		t.Fatalf("a forged sender was delivered: %v", b.lines())
	}
	if a.sp.Stats().TotalDepth == 0 {
		t.Fatal("the refused message should stay queued, not vanish silently")
	}
}

func TestMachinesListing(t *testing.T) {
	_, a, b := pair(t)
	b.reg.Put(ent("beta", "bbbbbbbb", "tester"))
	eventually(t, 5*time.Second, "alpha sees tester", func() bool { _, ok := a.reg.ByAlias("tester"); return ok })
	ms := a.m.Machines()
	if len(ms) != 2 || !ms[0].Self || ms[1].Name != "beta" || !ms[1].Up {
		t.Fatalf("%+v", ms)
	}
}

func newReg(name string) *registry.Registry { return registry.New(name) }

// startOn starts a mesh for an existing node whose stores are already open.
func startOn(t *testing.T, w *world, n *node, peers []Peer) *Mesh {
	t.Helper()
	cfg := Config{
		Machine: n.name, MeshID: n.id.MeshID, Build: "test", Registry: n.reg, Spool: n.sp, Dedup: n.dd,
		Peers: peers, SignFrame: n.id.SignFrame, VerifyFrame: n.id.VerifyFrame,
		ClientTLS: n.id.ClientTLS, ServerTLS: n.id.ServerTLS(), PeerName: pki.PeerName,
		LinkOptions: link.Options{PingInterval: 200 * time.Millisecond, DeadTimeout: 1500 * time.Millisecond,
			BackoffMin: 50 * time.Millisecond, BackoffMax: 300 * time.Millisecond},
		RetryMin: 30 * time.Millisecond, RetryMax: 300 * time.Millisecond, RegistryEach: 300 * time.Millisecond,
		Local: Local{Deliver: func(context.Context, entity.ID, []byte, DeliverEnv) (string, string) { return ResultDelivered, "" }},
	}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m
}
