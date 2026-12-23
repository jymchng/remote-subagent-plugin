package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

func treeDaemon(t *testing.T, lim TreeLimits) *Daemon {
	t.Helper()
	d := &Daemon{Registry: registry.New("alpha")}
	d.cfg.Machine, d.cfg.Tree, d.cfg.Home = "alpha", lim, t.TempDir()
	return d
}

func (d *Daemon) seed(t *testing.T, id string, parent string, root string, depth, grant int) entity.ID {
	t.Helper()
	e := entity.Entity{ID: entity.ID(id), Role: entity.RoleBG, Label: entity.LabelLocal, Status: entity.StatusIdle,
		Parent: entity.ID(parent), Root: entity.ID(root), Depth: depth, Grant: grant}
	e.Machine, _, _ = e.ID.Split()
	if depth == 0 {
		e.Role, e.Label = entity.RoleFG, entity.LabelNone
	}
	if err := d.Registry.Put(e); err != nil {
		t.Fatal(err)
	}
	return e.ID
}

func admitCode(d *Daemon, parent entity.ID, allow int, nested bool) (entity.Tree, string) {
	t, done, err := d.admit(context.Background(), parent, "x", allow, nested, true)
	if err != nil {
		return t, codeOf(err)
	}
	done(false)
	return t, ""
}

func TestSpawnRightsAreHandedDownOneLevelLess(t *testing.T) {
	d := treeDaemon(t, TreeLimits{})
	fg := d.seed(t, "alpha/00000001", "", "", 0, 0)
	plain := d.seed(t, "alpha/00000002", string(fg), "", 0+1, 0)
	two := d.seed(t, "alpha/00000003", string(fg), string(fg), 1, 2)
	one := d.seed(t, "beta/00000004", string(two), string(fg), 2, 1)
	shallow := d.seed(t, "alpha/00000005", string(fg), string(fg), 1, 1)
	for _, c := range []struct {
		name   string
		parent entity.ID
		allow  int
		nested bool
		code   string
		tree   entity.Tree
	}{
		{"operator", "", 0, false, "", entity.Tree{Depth: 1}},
		{"operator, a coordinator", "", 2, false, "", entity.Tree{Depth: 1, Grant: 2}},
		{"foreground", fg, 2, false, "", entity.Tree{Root: fg, Depth: 1, Grant: 2}},
		{"foreground, deeper than max_depth", fg, 3, false, "depth_exceeded", entity.Tree{}},
		{"without the right", plain, 0, false, "depth_exceeded", entity.Tree{}},
		{"coordinator", two, 1, false, "", entity.Tree{Root: fg, Depth: 2, Grant: 1}},
		{"coordinator passing on all it has", two, 2, false, "depth_exceeded", entity.Tree{}},
		{"passing on all it has, within max_depth", shallow, 1, false, "depth_exceeded", entity.Tree{}},
		{"second level", one, 0, true, "", entity.Tree{Root: fg, Depth: 3}},
		{"second level passing on", one, 1, true, "depth_exceeded", entity.Tree{}},
		{"unknown foreground session elsewhere", "beta/0000000f", 0, false, "", entity.Tree{Root: "beta/0000000f", Depth: 1}},
		{"unknown session that says it was spawned", "beta/0000000e", 0, true, "caller_unknown", entity.Tree{}},
		{"negative", "", -1, false, "bad_request", entity.Tree{}},
	} {
		if got, code := admitCode(d, c.parent, c.allow, c.nested); code != c.code || got != c.tree {
			t.Errorf("%s: %+v %q, want %+v %q", c.name, got, code, c.tree, c.code)
		}
	}
	d.cfg.Guest = &GuestMode{}
	if _, code := admitCode(d, fg, 1, false); code != "bad_request" {
		t.Errorf("spawn rights on an SSH host, which has no plugin: %q", code)
	}
}

func TestTreeBudget(t *testing.T) {
	d := treeDaemon(t, TreeLimits{Live: 5, Total: 8})
	co := d.seed(t, "alpha/00000001", "", "alpha/00000001", 1, 1)
	other := d.seed(t, "alpha/00000002", "", "alpha/00000002", 1, 1)
	spawn := func(parent entity.ID, n int) (entity.ID, string) {
		alias := fmt.Sprintf("w%d", n)
		tr, done, err := d.admit(context.Background(), parent, alias, 0, false, true)
		if err != nil {
			return "", codeOf(err)
		}
		id := entity.ID(fmt.Sprintf("alpha/%08x", 0x100+n))
		e := entity.Entity{ID: id, Machine: "alpha", Alias: alias, Role: entity.RoleBG, Label: entity.LabelLocal, Status: entity.StatusBusy,
			Parent: parent, Root: tr.Root, Depth: tr.Depth}
		if err := d.Registry.Put(e); err != nil {
			t.Error(err)
		}
		done(true)
		return id, ""
	}
	// 20 at once: exactly the limit get through, although all of them look before any has registered
	var mu sync.Mutex
	var ids []entity.ID
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, code := spawn(co, i)
			mu.Lock()
			defer mu.Unlock()
			if code == "" {
				ids = append(ids, id)
			} else if code != codeTreeBudget {
				t.Errorf("refused with %q", code)
			}
		}()
	}
	wg.Wait()
	if len(ids) != 5 {
		t.Fatalf("%d sessions started, want 5", len(ids))
	}
	if _, code := spawn(other, 50); code != "" {
		t.Errorf("another tree is refused: %s", code)
	}
	// ended sessions make room, until the total is reached; a removed one still counts
	for i := range 5 {
		if i < 2 {
			_ = d.Registry.Remove(ids[i])
		} else {
			_ = d.Registry.SetStatus(ids[i], entity.StatusStopped)
		}
	}
	n := 0
	for i := range 6 {
		if _, code := spawn(co, 100+i); code == "" {
			n++
		} else if code != codeTreeBudget {
			t.Errorf("refused with %q", code)
		}
	}
	if n != 3 {
		t.Errorf("%d more sessions started, want 3 (8 in all)", n)
	}
	if e, _ := d.Registry.Get(co); e.Started != 8 {
		t.Errorf("the coordinator's count is %d", e.Started)
	}
}

func TestBelowListsLeavesFirst(t *testing.T) {
	d := treeDaemon(t, TreeLimits{})
	fg := d.seed(t, "alpha/00000001", "", "", 0, 0)
	co := d.seed(t, "alpha/00000002", string(fg), string(fg), 1, 2)
	mid := d.seed(t, "beta/00000003", string(co), string(fg), 2, 1)
	leaf := d.seed(t, "alpha/00000004", string(mid), string(fg), 3, 0)
	lost := d.seed(t, "alpha/00000005", "beta/0000dead", string(fg), 3, 0) // its parent is gone
	d.seed(t, "alpha/00000006", "", "", 1, 0)                              // somebody else's
	ids := func(top entity.ID) (out []entity.ID) {
		for _, e := range d.below(top) {
			out = append(out, e.ID)
		}
		return
	}
	if got, want := fmt.Sprint(ids(co)), fmt.Sprint([]entity.ID{leaf, mid}); got != want {
		t.Errorf("below the coordinator: %s, want %s", got, want)
	}
	if got, want := fmt.Sprint(ids(fg)), fmt.Sprint([]entity.ID{leaf, lost, mid, co}); got != want {
		t.Errorf("below the root: %s, want %s", got, want)
	}
}

func TestGrantSettingsKeepTheOperatorsOwn(t *testing.T) {
	d := treeDaemon(t, TreeLimits{})
	d.cfg.SettingsFile = filepath.Join(d.cfg.Home, "claude-settings.json")
	if err := os.WriteFile(d.cfg.SettingsFile, []byte(`{"env":{"A":"b"},"model":"m"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := d.grantSettings(2, "")
	b, _ := os.ReadFile(p)
	var got struct {
		Env   map[string]string
		Model string
	}
	if json.Unmarshal(b, &got) != nil || got.Env["A"] != "b" || got.Env["RSAP_SPAWN_DEPTH"] != "2" || got.Model != "m" {
		t.Errorf("%s", b)
	}
	if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("mode of a file that can hold a token: %v %v", st, err)
	}
	if d.grantSettings(0, "") == p {
		t.Error("one file for different rights")
	}
}
