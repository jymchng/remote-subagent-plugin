package mesh

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// P22 acceptance: a revoked member cannot reconnect. The founder revokes gamma; gamma is cut off,
// then restarts (a fresh process dials again with its old certificate) and still gets no link to
// any member, while alpha and beta stay linked to each other.
func TestSecurityRevokedMemberCannotReconnectAfterRestart(t *testing.T) {
	w, stores, a, b, g := revTrio(t)
	l, err := w.mesh.Revoke("gamma")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := stores["alpha"].store(mustJSON(l)); err != nil || !ok {
		t.Fatalf("founder store: %v %v", ok, err)
	}
	eventually(t, 10*time.Second, "gamma cut off", func() bool {
		return a.m.connTo("gamma") == nil && b.m.connTo("gamma") == nil
	})
	g.stop()
	g2 := w.start("gamma", []Peer{{Machine: "alpha", Addr: a.listenOn}, {Machine: "beta", Addr: b.listenOn}}, true, g)
	t.Cleanup(g2.stop)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if a.m.connTo("gamma") != nil || b.m.connTo("gamma") != nil {
			t.Fatal("a revoked member reconnected after a restart")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(a.m.Peers()) != 1 || len(b.m.Peers()) != 1 {
		t.Fatalf("alpha and beta lost each other: %v %v", a.m.Peers(), b.m.Peers())
	}
}

// P22-R3: alias grants and cancellations given to other machines are in the audit trail, beside the
// grants file, with the claimant machine as the actor.
func TestSecurityAliasGrantsAreAudited(t *testing.T) {
	w := newWorld(t, "alpha")
	dir := t.TempDir()
	w.cfgHook = func(n *node, cfg *Config) { cfg.GrantsFile = filepath.Join(dir, "alias-grants.json") }
	n := w.start("alpha", nil, false, nil)
	defer n.stop()
	first := meshproto.AliasReserve{Alias: "build", ID: "beta/11111111", Stamp: 10}
	second := meshproto.AliasReserve{Alias: "build", ID: "gamma/22222222", Stamp: 20}
	if !n.m.grantAlias("beta", first).Granted {
		t.Fatal("first claim refused")
	}
	if n.m.grantAlias("gamma", second).Granted {
		t.Fatal("second claim granted")
	}
	n.m.cancelAliasBy("beta", first)
	n.m.cancelAliasBy("beta", first) // nothing left to cancel: no record
	evs, err := audit.ReadAll(filepath.Join(dir, audit.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 3 {
		t.Fatalf("%d records, want 3: %+v", len(evs), evs)
	}
	want := []struct{ op, result, actor, entity string }{
		{audit.OpAliasGrant, audit.ResultOK, "beta", "beta/11111111"},
		{audit.OpAliasGrant, audit.ResultRefused, "gamma", "gamma/22222222"},
		{audit.OpAliasCancel, audit.ResultOK, "beta", "beta/11111111"},
	}
	for i, wv := range want {
		e := evs[i]
		if e.Op != wv.op || e.Result != wv.result || e.ActorMachine != wv.actor || e.ActorEntity != wv.entity || e.Alias != "build" || e.Machine != "alpha" {
			t.Fatalf("record %d = %+v, want %+v", i, e, wv)
		}
	}
}
