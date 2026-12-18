package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
)

func putBG(t *testing.T, d *Daemon, id, alias string) entity.Entity {
	t.Helper()
	machine, _, _ := strings.Cut(id, "/")
	e := entity.Entity{ID: entity.ID(id), Machine: machine, Alias: alias, Role: entity.RoleBG, Status: entity.StatusIdle,
		Label: entity.LabelRemote}
	if err := d.Registry.Put(e); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestMachinesOpListsEveryMember(t *testing.T) {
	a, _, _ := threeDaemons(t)
	putBG(t, a, "alpha/00000001", "one")
	waitFor(t, 15*time.Second, "alpha lists three machines with their inventory", func() bool {
		r := a.machines()
		if len(r.Machines) != 3 || !r.InMesh {
			return false
		}
		for _, m := range r.Machines {
			if !m.Known {
				return false
			}
		}
		return true
	})
	for _, m := range a.machines().Machines {
		if m.Self != (m.Name == "alpha") {
			t.Fatalf("self flag: %+v", m)
		}
		if m.Name == "alpha" && (m.Sessions.Idle != 1 || m.CPUs <= 0 || m.OS == "") {
			t.Fatalf("alpha's row lacks its session or detail: %+v", m)
		}
	}
}

func TestResolveOp(t *testing.T) {
	a, _, _ := threeDaemons(t)
	putBG(t, a, "alpha/00000001", "one")
	r := a.resolveOp("@one")
	if r.Code != "" || r.Kind != "session" || r.ID != "alpha/00000001" || !r.Local || !strings.HasPrefix(r.Address, "uds:") {
		t.Fatalf("@one: %+v", r)
	}
	if r := a.resolveOp(r.Address); r.ID != "alpha/00000001" {
		t.Fatalf("by its own uds: address: %+v", r)
	}
	if r := a.resolveOp("@machine:beta"); r.Kind != "machine" || r.Machine != "beta" {
		t.Fatalf("@machine:beta: %+v", r)
	}
	if r := a.resolveOp("nobody"); r.Code != "not_found" {
		t.Fatalf("unknown: %+v", r)
	}
}

// An alias is changed by the machine that owns the session, reserved mesh-wide like a spawn's, and
// every member learns the new name.
func TestAliasOpOwnerOnlyAndMeshWide(t *testing.T) {
	a, b, g := threeDaemons(t)
	putBG(t, b, "beta/00000001", "worker")
	putBG(t, g, "gamma/00000001", "held")
	waitFor(t, 15*time.Second, "every member sees both sessions", func() bool {
		for _, d := range []*Daemon{a, b, g} {
			if _, ok := d.Registry.ByAlias("worker"); !ok {
				return false
			}
			if _, ok := d.Registry.ByAlias("held"); !ok {
				return false
			}
		}
		return true
	})
	ctx := context.Background()
	if r := a.aliasOp(ctx, adminRequest{Sub: "set", To: "@worker", Alias: "x"}); r.Code != "not_owner" || !strings.Contains(r.Error, "beta") {
		t.Fatalf("set on another machine's session: %+v", r)
	}
	if r := b.aliasOp(ctx, adminRequest{Sub: "set", To: "@worker", Alias: "held"}); r.Code != "alias_taken" {
		t.Fatalf("an alias another machine holds: %+v", r)
	}
	if r := b.aliasOp(ctx, adminRequest{Sub: "set", To: "@worker", Alias: "Bad Name"}); r.Code != "bad_alias" {
		t.Fatalf("invalid alias: %+v", r)
	}
	// An alias alpha is reserving for a spawn in flight is in no registry yet: only the mesh-wide
	// reservation (the members' grants) knows it, and a majority refuses.
	if err := a.Registry.ReserveAlias("pending", "alpha/00000005"); err != nil {
		t.Fatal(err)
	}
	if err := a.aliasQuorum(ctx, "pending", "alpha/00000005"); err != nil {
		t.Fatal(err)
	}
	if r := b.aliasOp(ctx, adminRequest{Sub: "set", To: "@worker", Alias: "pending"}); r.Code != "alias_taken" {
		t.Fatalf("an alias reserved mesh-wide by another machine: %+v", r)
	}
	r := b.aliasOp(ctx, adminRequest{Sub: "set", To: "@worker", Alias: "@builder"})
	if r.Code != "" || r.Alias != "builder" || r.OldAlias != "worker" {
		t.Fatalf("set: %+v", r)
	}
	waitFor(t, 15*time.Second, "alpha and gamma learn the new alias", func() bool {
		ea, oka := a.Registry.ByAlias("builder")
		eg, okg := g.Registry.ByAlias("builder")
		_, old := a.Registry.ByAlias("worker")
		return oka && okg && ea.ID == "beta/00000001" && eg.ID == ea.ID && !old
	})
	ls := a.aliasOp(ctx, adminRequest{Sub: "ls"})
	if len(ls.Aliases) != 2 || ls.Aliases[0].Alias != "builder" || ls.Aliases[1].Alias != "held" {
		t.Fatalf("ls: %+v", ls.Aliases)
	}
	if r := b.aliasOp(ctx, adminRequest{Sub: "rm", To: "beta/00000001"}); r.Code != "" || r.OldAlias != "builder" {
		t.Fatalf("rm: %+v", r)
	}
	if e, _ := b.Registry.Get("beta/00000001"); e.Alias != "" {
		t.Fatalf("alias after rm: %q", e.Alias)
	}
	evs, err := audit.ReadAll(filepath.Join(b.cfg.Home, audit.FileName))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range evs {
		if e.Op == audit.OpAliasSet && e.Target == "beta/00000001" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("want 2 alias_set records (set, rm), got %d", n)
	}
}

// Messages for a machine that is down wait in the spool; `spool ls` shows them and `spool purge`
// drops them, a dry run first.
func TestSpoolOpListsAndPurges(t *testing.T) {
	a, b, _ := threeDaemons(t)
	putBG(t, b, "beta/00000001", "far")
	waitFor(t, 15*time.Second, "alpha sees beta's session", func() bool { _, ok := a.Registry.ByAlias("far"); return ok })
	b.Close()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if r := a.send(ctx, "@far", "hello"); r.Result != "queued" {
			t.Fatalf("send to a machine that is down: %+v", r)
		}
	}
	ls := a.spoolOp(adminRequest{Sub: "ls"})
	if ls.Code != "" || ls.TotalDepth != 3 || len(ls.Dests) != 1 || ls.Dests[0].Dest != "beta/00000001" || ls.Dests[0].Alias != "far" {
		t.Fatalf("ls: %+v", ls)
	}
	if st := a.spoolOp(adminRequest{Sub: "stats"}); st.Appends < 3 {
		t.Fatalf("stats: %+v", st)
	}
	if r := a.spoolOp(adminRequest{Sub: "purge", To: "nobody"}); r.Code != "not_found" {
		t.Fatalf("purge unknown: %+v", r)
	}
	dry := a.spoolOp(adminRequest{Sub: "purge", To: "@far", DryRun: true})
	if dry.Code != "" || dry.Purged != 3 || !dry.DryRun || a.Spool.Stats().TotalDepth != 3 {
		t.Fatalf("dry run must count and keep: %+v, depth %d", dry, a.Spool.Stats().TotalDepth)
	}
	p := a.spoolOp(adminRequest{Sub: "purge", To: "@far"})
	if p.Code != "" || p.Purged != 3 || a.Spool.Stats().TotalDepth != 0 {
		t.Fatalf("purge: %+v, depth %d", p, a.Spool.Stats().TotalDepth)
	}
	evs, _ := audit.ReadAll(filepath.Join(a.cfg.Home, audit.FileName))
	found := false
	for _, e := range evs {
		found = found || (e.Op == audit.OpSpoolPurge && e.Target == "beta/00000001" && strings.Contains(e.Detail, "3"))
	}
	if !found {
		t.Fatal("no spool_purge audit record")
	}
}

// tail streams the span events of one session, after a first line that says the watch is on.
func TestTailOpStreamsAndFilters(t *testing.T) {
	a, _, _ := threeDaemons(t)
	putBG(t, a, "alpha/00000001", "one")
	putBG(t, a, "alpha/00000002", "two")
	srv, cli := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { a.tailOp(ctx, srv, "@one"); close(done) }()
	rd := bufio.NewReader(cli)
	first, err := rd.ReadString('\n')
	if err != nil || !strings.Contains(first, "tail_started") {
		t.Fatalf("first line: %q %v", first, err)
	}
	a.tracer.Emit(obs.Event{Name: obs.SpanIngress, Entity: "alpha/00000002", MsgID: "skip"})
	a.tracer.Emit(obs.Event{Name: obs.SpanIngress, Entity: "alpha/00000001", MsgID: "keep"})
	line, err := rd.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var ev obs.Event
	if json.Unmarshal([]byte(line), &ev) != nil || ev.MsgID != "keep" || ev.Machine != "alpha" {
		t.Fatalf("filtered event: %q", line)
	}
	cli.Close() // the client hangs up: tailOp returns and unsubscribes
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("tail did not end when the client left")
	}
	if a.tracer.SubscriberCount() != 0 {
		t.Fatal("tail left its subscription behind")
	}
}
