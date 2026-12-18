package registry

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// FuzzLoad: registry.db is the registry's persisted state (P20-R4, config parser). Loading any
// bytes never panics; a file that is refused is moved aside; a file that is accepted gives a
// registry that holds only this machine's entities, whose alias index agrees with its entities,
// and which saves and loads back to the same entities.
func FuzzLoad(f *testing.F) {
	r := New("m1")
	_ = r.Put(entity.Entity{ID: "m1/aaaaaaaa", Machine: "m1", Alias: "alpha", Status: entity.StatusIdle})
	_ = r.Put(entity.Entity{ID: "m1/bbbbbbbb", Machine: "m1", Status: entity.StatusBusy})
	_ = r.Remove("m1/bbbbbbbb")
	dir := f.TempDir()
	if err := r.Save(filepath.Join(dir, "r.db")); err != nil {
		f.Fatal(err)
	}
	good, _ := os.ReadFile(filepath.Join(dir, "r.db"))
	f.Add(good)
	for _, s := range []string{
		``, `{}`, `null`, `{"v":1,"machine":"m2"}`, `{"v":2,"machine":"m1"}`, `{"v":1,"machine":"m1","entities":[{"ID":""}]}`,
		`{"v":1,"machine":"m1","entities":[{"ID":"m1/aaaaaaaa","Machine":"m1","Alias":"x"},{"ID":"m1/bbbbbbbb","Machine":"m1","Alias":"x"}]}`,
		`{"v":1,"machine":"m1","entities":[{"ID":"m2/aaaaaaaa","Machine":"m2","Alias":"x"}]}`,
		`{"v":1,"machine":"m1","clock":-1,"inc":18446744073709551615,"tombs":[{"id":"m1/cccccccc","ver":-5,"at":0}]}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		dir := t.TempDir()
		p := filepath.Join(dir, "registry.db")
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		r := New("m1")
		err := r.Load(p)
		if err != nil {
			if errors.Is(err, ErrCorrupt) {
				if _, serr := os.Stat(p); serr == nil {
					t.Fatalf("a refused file was left in place: %v", err)
				}
			}
			return
		}
		all := r.Snapshot().All()
		for _, e := range all {
			if e.Machine != "m1" {
				t.Fatalf("loaded an entity of another machine: %+v", e)
			}
			if e.Alias != "" {
				if h, ok := r.ByAlias(e.Alias); !ok || h.ID != e.ID {
					t.Fatalf("alias %q of %s resolves to %v", e.Alias, e.ID, h)
				}
			}
		}
		q := filepath.Join(dir, "again.db")
		if err := r.Save(q); err != nil {
			t.Fatal(err)
		}
		r2 := New("m1")
		if err := r2.Load(q); err != nil {
			t.Fatalf("a saved registry does not load: %v", err)
		}
		all2 := r2.Snapshot().All()
		if len(all) != len(all2) {
			t.Fatalf("save and load changed the entity count: %d -> %d", len(all), len(all2))
		}
		for i := range all {
			a, b := *all[i], *all2[i]
			a.Incarnation, b.Incarnation = 0, 0
			if a != b {
				t.Fatalf("save and load changed an entity:\n %+v\n %+v", a, b)
			}
		}
	})
}
