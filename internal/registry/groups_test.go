package registry

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// groupMesh is some registries that exchange their own entities as registry frames do.
type groupMesh struct {
	t    *testing.T
	regs map[string]*Registry
	at   time.Time
}

func newGroupMesh(t *testing.T, machines ...string) *groupMesh {
	g := &groupMesh{t: t, regs: map[string]*Registry{}, at: time.Now()}
	for _, m := range machines {
		r := New(m)
		r.now = func() time.Time { return g.at }
		g.regs[m] = r
	}
	return g
}

// tell brings one machine's own entities to another, through JSON as a frame carries them.
func (g *groupMesh) tell(from, to string) {
	g.t.Helper()
	var own []entity.Entity
	for _, e := range g.regs[from].Snapshot().All() {
		if e.Machine == from {
			own = append(own, *e)
		}
	}
	b, _ := json.Marshal(own)
	var got []entity.Entity
	if err := json.Unmarshal(b, &got); err != nil {
		g.t.Fatal(err)
	}
	g.regs[to].ReplaceMachine(from, got)
}

func (g *groupMesh) sync() {
	for a := range g.regs {
		for b := range g.regs {
			if a != b {
				g.tell(a, b)
			}
		}
	}
}

func (g *groupMesh) session(id, alias string) entity.ID {
	g.t.Helper()
	e := entity.Entity{ID: entity.ID(id), Alias: alias, Role: entity.RoleBG, Label: entity.LabelLocal, SessionID: "s-" + id, Status: entity.StatusIdle}
	e.Machine, _, _ = e.ID.Split()
	if err := g.regs[e.Machine].Put(e); err != nil {
		g.t.Fatal(err)
	}
	return e.ID
}

func members(r *Registry, group string) string {
	v, ok := r.Snapshot().Group(group)
	if !ok {
		return "no group"
	}
	var out []string
	for _, e := range v.Members {
		out = append(out, string(e.ID))
	}
	slices.Sort(out)
	return strings.Join(append(out, v.Starting...), " ")
}

func (g *groupMesh) want(group, want string) {
	g.t.Helper()
	for m, r := range g.regs {
		if got := members(r, group); got != want {
			g.t.Errorf("%s: the group %s is %q, want %q", m, group, got, want)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestGroupMadeOnTwoMachinesAtOnceIsOneGroup(t *testing.T) {
	g := newGroupMesh(t, "a", "b", "c")
	a1, b1 := g.session("a/00000001", "a1"), g.session("b/00000001", "b1")
	must(t, g.regs["a"].GroupAdd("review", string(a1)))
	must(t, g.regs["b"].GroupAdd("review", string(b1)))
	g.sync()
	g.want("review", "a/00000001 b/00000001")
	if gs := g.regs["c"].Snapshot().Groups(); len(gs) != 1 || gs[0].Name != "review" {
		t.Errorf("groups: %+v", gs)
	}
}

func TestGroupChangedWhileTheLinkIsDown(t *testing.T) {
	g := newGroupMesh(t, "a", "b")
	a1, a2, b1 := g.session("a/00000001", ""), g.session("a/00000002", ""), g.session("b/00000001", "")
	must(t, g.regs["a"].GroupAdd("x", string(a1)))
	g.sync()
	// apart: a adds a2 and takes a1 out; b, later, puts a1 in again and adds its own
	must(t, g.regs["a"].GroupAdd("x", string(a2)))
	must(t, g.regs["a"].GroupRemove("x", string(a1)))
	g.at = g.at.Add(time.Second)
	must(t, g.regs["b"].GroupAdd("x", string(b1), string(a1)))
	for range 2 { // in either order, and again
		g.tell("b", "a")
		g.tell("a", "b")
	}
	g.want("x", "a/00000001 a/00000002 b/00000001")
	// a removal of what another machine added holds, also after that machine is heard again
	must(t, g.regs["a"].GroupRemove("x", string(b1)))
	g.sync()
	g.sync()
	g.want("x", "a/00000001 a/00000002")
}

func TestGroupMemberThatMovedCountsOnce(t *testing.T) {
	g := newGroupMesh(t, "a", "b")
	old := g.session("a/00000001", "w")
	must(t, g.regs["a"].GroupAdd("x", string(old)))
	g.sync()
	e, _ := g.regs["a"].Get(old)
	must(t, g.regs["a"].Put(e.Moved("b/00000009")))
	g.sync()
	g.want("x", "a/00000001") // its new entity is not known yet: the old address leads there
	now := g.session("b/00000009", "w")
	must(t, g.regs["b"].GroupAdd("x", string(now)))
	g.sync()
	g.want("x", "b/00000009")
	must(t, g.regs["a"].GroupRemove("x", string(now)))
	g.sync()
	g.want("x", "")
}

func TestGroupHoldsASessionFromBeforeItHasAnID(t *testing.T) {
	g := newGroupMesh(t, "a", "b")
	r := g.regs["a"]
	must(t, r.GroupAdd("x", "x-1", "x-2", "x-3"))
	g.sync()
	g.want("x", "x-1 x-2 x-3")
	id := g.session("b/00000001", "x-1") // it runs; the machine that asked for it has heard nothing
	g.sync()
	g.want("x", "b/00000001 x-2 x-3")
	must(t, r.GroupRemove("x", "x-3")) // taken out before it started: it stays out
	must(t, r.GroupStarted("x", "x-3", g.session("b/00000003", "x-3")))
	must(t, r.GroupStarted("x", "x-1", id))
	must(t, r.GroupWithdraw("x", "x-2"))
	g.sync()
	g.want("x", "b/00000001")
	// a person's own session of that name is not what was started
	must(t, r.GroupAdd("y", "mine"))
	must(t, r.Put(entity.Entity{ID: "a/0000000f", Machine: "a", Alias: "mine", Role: entity.RoleFG, Status: entity.StatusIdle}))
	if got := members(r, "y"); got != "mine" {
		t.Errorf("y is %q", got)
	}
	must(t, r.GroupWithdraw("y", "mine"))
	if got := members(r, "y"); got != "no group" {
		t.Errorf("a group with nothing in it: %q", got)
	}
	if err := r.GroupAdd("No Name", "x"); err == nil {
		t.Error("a bad name was accepted")
	}
}

func TestGroupEndsAfterItsMembers(t *testing.T) {
	g := newGroupMesh(t, "a", "b")
	a1, b1 := g.session("a/00000001", ""), g.session("b/00000001", "")
	must(t, g.regs["a"].GroupAdd("x", string(a1), string(b1)))
	must(t, g.regs["b"].GroupAdd("x", string(b1)))
	g.sync()
	gone := map[string]map[string]time.Time{"a": {}, "b": {}}
	sweep := func() {
		g.sync()
		for m, r := range g.regs {
			r.SweepGroups(24*time.Hour, gone[m])
		}
		g.sync()
	}
	sweep()
	g.want("x", "a/00000001 b/00000001")
	must(t, g.regs["b"].Remove(b1))
	must(t, g.regs["a"].GroupRemove("x", string(a1)))
	sweep()
	g.want("x", "") // empty, and still there
	g.at = g.at.Add(23 * time.Hour)
	sweep()
	g.want("x", "")
	g.at = g.at.Add(2 * time.Hour)
	sweep()
	g.want("x", "no group")
	for m, r := range g.regs {
		if n := r.Snapshot().Len(); n != 1 { // a1
			t.Errorf("%s holds %d entities", m, n)
		}
	}
	// never, with 0
	must(t, g.regs["a"].GroupAdd("y", "a/000000ff"))
	g.at = g.at.Add(1000 * time.Hour)
	g.regs["a"].SweepGroups(0, map[string]time.Time{})
	if got := members(g.regs["a"], "y"); got != "" {
		t.Errorf("y is %q", got)
	}
}

func TestSweepKeepsARemovalWhileAnyoneSaysOtherwise(t *testing.T) {
	g := newGroupMesh(t, "a", "b")
	a1 := g.session("a/00000001", "")
	must(t, g.regs["b"].GroupAdd("x", string(a1)))
	g.sync()
	must(t, g.regs["a"].GroupRemove("x", string(a1)))
	g.at = g.at.Add(100 * time.Hour) // b was off all the time
	g.regs["a"].SweepGroups(time.Hour, map[string]time.Time{})
	g.sync()
	g.want("x", "")
	g.regs["b"].SweepGroups(time.Hour, map[string]time.Time{}) // it drops what was overtaken
	g.sync()
	g.regs["a"].SweepGroups(time.Hour, map[string]time.Time{}) // now nobody says so
	g.sync()
	g.want("x", "no group")
}

// What an rsap from before groups makes of a record: a trace of a moved session, which it hides, and which leads nowhere.
func TestGroupRecordIsHiddenFromOlderVersions(t *testing.T) {
	g := newGroupMesh(t, "a")
	r := g.regs["a"]
	must(t, r.GroupAdd("x", string(g.session("a/00000001", ""))))
	for _, e := range r.Snapshot().All() {
		if GroupName(e) != "x" {
			continue
		}
		if e.MovedTo() == "" || e.Role != entity.RoleBG || e.Status != entity.StatusStopped || e.Alias != "" {
			t.Errorf("older versions would show %+v", e)
		}
		if f, ok := r.Snapshot().Follow(e.ID); !ok || f.ID != e.ID {
			t.Errorf("it leads to %+v", f)
		}
		b, _ := json.Marshal(e)
		if fields := strings.Count(string(b), `":`); fields != 16 {
			t.Errorf("%d fields in %s: an older version cannot check the signature over one it does not know", fields, b)
		}
		return
	}
	t.Fatal("no record")
}

func TestGroupRecordsThatCannotBeRead(t *testing.T) {
	r := New("a")
	must(t, r.Put(entity.Entity{ID: "b/00000001", Machine: "b", Role: entity.RoleBG, Label: entity.LabelLocal, Status: entity.StatusIdle}))
	for i, body := range []string{"", "group:", "group:Bad Name", "nonsense", "group:ok\nb/00000001 zz! +\nb/00000001 1\nb/00000001 5 ?\nb/00000001 6 +\nb/00000001 6 -"} {
		must(t, r.Put(entity.GroupRecord(entity.ID(fmt.Sprintf("c/%08x", i)), "c", body)))
	}
	if gs := r.Snapshot().Groups(); len(gs) != 1 || gs[0].Name != "ok" || len(gs[0].Members) != 1 {
		t.Errorf("groups: %+v", gs)
	}
	// a record is no member
	must(t, r.GroupAdd("ok", "c/00000000"))
	if got := members(r, "ok"); got != "b/00000001" {
		t.Errorf("ok is %q", got)
	}
	// its place is taken by a session
	r2 := New("a")
	must(t, r2.GroupAdd("x", "k"))
	id := r2.Snapshot().All()[0].ID
	r3 := New("a")
	must(t, r3.Put(entity.Entity{ID: id, Machine: "a", Role: entity.RoleBG, Status: entity.StatusIdle}))
	must(t, r3.GroupAdd("x", "k"))
	if members(r3, "x") != "k" || r3.Snapshot().Len() != 2 {
		t.Error("a session was overwritten")
	}
}
