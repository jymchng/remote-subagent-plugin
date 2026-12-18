package mesh

import (
	"encoding/json"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"sync"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/pki"
)

// revStore keeps one node's list in memory and verifies like the daemon does.
type revStore struct {
	mu  sync.Mutex
	id  *pki.Identity
	cur pki.RevocationList
}

func (r *revStore) get() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur.Version == 0 {
		return nil
	}
	b, _ := json.Marshal(r.cur)
	return b
}

func (r *revStore) store(raw []byte) (bool, error) {
	var l pki.RevocationList
	if err := json.Unmarshal(raw, &l); err != nil {
		return false, err
	}
	if err := r.id.VerifyRevocations(l); err != nil {
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if l.Version <= r.cur.Version {
		return false, nil
	}
	r.cur = l
	return true, nil
}

func revTrio(t *testing.T) (*world, map[string]*revStore, *node, *node, *node) {
	w := newWorld(t, "alpha", "beta", "gamma")
	stores := map[string]*revStore{}
	for n, id := range w.ids {
		stores[n] = &revStore{id: id}
	}
	w.cfgHook = func(n *node, cfg *Config) {
		cfg.Revocations, cfg.StoreRevocations = stores[n.name].get, stores[n.name].store
		cfg.RevokePoll = 100 * time.Millisecond
	}
	a := w.start("alpha", nil, true, nil)
	seed := []Peer{{Machine: "", Addr: a.listenOn}}
	b := w.start("beta", seed, true, nil)
	g := w.start("gamma", seed, true, nil)
	t.Cleanup(func() { a.stop(); b.stop(); g.stop() })
	eventually(t, 10*time.Second, "full mesh", func() bool {
		return len(a.m.Peers()) == 2 && len(b.m.Peers()) == 2 && len(g.m.Peers()) == 2
	})
	return w, stores, a, b, g
}

// The founder revokes gamma: the list reaches beta by gossip, and both machines close their
// links to gamma and refuse to take it back.
func TestRevokedMachineIsCutOffMeshWide(t *testing.T) {
	w, stores, a, b, g := revTrio(t)
	l, err := w.mesh.Revoke("gamma")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := stores["alpha"].store(mustJSON(l)); err != nil || !ok { // the founder's own file
		t.Fatalf("founder store: %v %v", ok, err)
	}
	eventually(t, 10*time.Second, "alpha and beta have no link to gamma", func() bool {
		return a.m.connTo("gamma") == nil && b.m.connTo("gamma") == nil
	})
	if !b.m.IsRevoked("gamma") {
		t.Fatal("beta never learned the list")
	}
	time.Sleep(1500 * time.Millisecond) // gamma keeps redialling: it must stay refused
	if a.m.connTo("gamma") != nil || b.m.connTo("gamma") != nil {
		t.Fatal("a revoked machine got a link back")
	}
	if g.m.connTo("alpha") != nil && a.m.connTo("gamma") != nil {
		t.Fatal("link survived")
	}
	// a message for a session of the revoked machine is refused, not queued (found by the
	// fault-injection test TestRevokedCertificate)
	to := entity.ID("gamma/abcd0123")
	if err := a.m.cfg.Registry.Put(entity.Entity{ID: to, Machine: "gamma", Role: entity.RoleBG, Status: entity.StatusIdle}); err != nil {
		t.Fatal(err)
	}
	if res, detail := a.m.Send(to, "alpha/00000001", []byte(`{"from":"x","message":{"content":"hi"}}`), 0); res != ResultUnreachable {
		t.Fatalf("send to a revoked machine's session: %s %s, want %s", res, detail, ResultUnreachable)
	}
	if n := a.m.cfg.Spool.Pending(to, 10); len(n) != 0 {
		t.Fatalf("%d messages queued for a revoked machine", len(n))
	}
}

// A list that does not verify against the mesh CA is ignored.
func TestForgedRevocationListIgnored(t *testing.T) {
	_, _, a, b, _ := revTrio(t)
	forged := pki.RevocationList{Version: time.Now().UnixNano() + 1e12, Machines: []string{"alpha"}, Sig: []byte("nope")}
	if ch := b.m.acceptRevoked(mustJSON(forged)); ch {
		t.Fatal("forged list accepted")
	}
	time.Sleep(300 * time.Millisecond)
	if b.m.IsRevoked("alpha") || len(a.m.Peers()) != 2 {
		t.Fatal("forged list took effect")
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }
