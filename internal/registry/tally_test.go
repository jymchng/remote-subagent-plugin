package registry

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// scratch computes the tally without any cache.
func scratch(r *Registry) map[string]MachineTally {
	by := map[string][]entity.Entity{}
	for _, e := range r.Snapshot().All() {
		by[e.Machine] = append(by[e.Machine], *e)
	}
	out := map[string]MachineTally{}
	for m, ents := range by {
		t := MachineTally{Digest: DigestOf(ents), Any: len(ents)}
		for _, e := range ents {
			switch {
			case e.Role == entity.RoleExt:
			case e.Status == entity.StatusBusy:
				t.Busy++
			case e.Status == entity.StatusIdle:
				t.Idle++
			default:
				t.Other++
			}
		}
		out[m] = t
	}
	return out
}

// The incremental sums equal those made from nothing after any sequence of writes, the ones without a watch event
// included.
func TestTallyIsExactAfterEveryKindOfWrite(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	r := New("m0")
	sts := []entity.Status{entity.StatusIdle, entity.StatusBusy, entity.StatusStopped, entity.StatusUnreachable}
	roles := []entity.Role{entity.RoleBG, entity.RoleFG, entity.RoleExt}
	id := func(m int) entity.ID { return entity.ID(fmt.Sprintf("m%d/%08x", m, rnd.IntN(60))) }
	for step := 0; step < 3000; step++ {
		m := rnd.IntN(3)
		switch rnd.IntN(8) {
		default:
			_ = r.Put(entity.Entity{ID: id(m), Machine: fmt.Sprintf("m%d", m), Role: roles[rnd.IntN(3)], Status: sts[rnd.IntN(4)], Alias: fmt.Sprintf("a%d", rnd.IntN(100))})
		case 0:
			_ = r.Remove(id(m))
		case 1:
			_ = r.ReserveAlias(fmt.Sprintf("a%d", rnd.IntN(100)), id(m))
		case 2:
			r.MarkMachine(fmt.Sprintf("m%d", m), sts[rnd.IntN(4)])
		case 3:
			var ents []entity.Entity
			for _, e := range r.Snapshot().All() {
				if e.Machine == "m1" && rnd.IntN(4) > 0 {
					c := *e
					c.UpdatedAt, c.Ver = c.UpdatedAt+int64(rnd.IntN(2)), c.Ver+1
					ents = append(ents, c)
				}
			}
			r.ReplaceMachine("m1", ents)
		}
		if rnd.IntN(3) == 0 { // not after every write: several may fall between two looks
			got, want := r.Tally(), scratch(r)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("step %d:\n got %v\nwant %v", step, got, want)
			}
		}
	}
}

func TestTallyAfterOneWriteHashesOneBucket(t *testing.T) {
	r := tallyRegistry(t, 5000)
	r.Tally()
	before := r.tally.Load()
	if err := r.SetStatus("m0/00000008", entity.StatusBusy); err != nil {
		t.Fatal(err)
	}
	r.Tally()
	n := 0
	for b := range before.buckets {
		if fmt.Sprintf("%p", before.buckets[b]) != fmt.Sprintf("%p", r.tally.Load().buckets[b]) {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d buckets were hashed again after one write, want 1", n)
	}
}

// What Load brings back wakes the watchers: nothing polls the registry for it (PRD-40).
func TestLoadWakesWatchers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	r := New("m0")
	if err := r.Put(entity.Entity{ID: "m0/00000001", Machine: "m0", Status: entity.StatusIdle}); err != nil {
		t.Fatal(err)
	}
	if err := r.Save(path); err != nil {
		t.Fatal(err)
	}
	r2 := New("m0")
	ev, cancel := r2.Watch()
	defer cancel()
	if err := r2.Load(path); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-ev:
		if e.Entity.ID != "m0/00000001" {
			t.Errorf("event for %q", e.Entity.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
}

func tallyRegistry(tb testing.TB, n int) *Registry {
	r := New("m0")
	for i := 0; i < n; i++ {
		if err := r.Put(entity.Entity{ID: entity.ID(fmt.Sprintf("m%d/%08x", i%2, i)), Machine: fmt.Sprintf("m%d", i%2), Status: entity.StatusIdle, Alias: fmt.Sprintf("s%d", i)}); err != nil {
			tb.Fatal(err)
		}
	}
	return r
}

// One status change and the digests after it, with 10,000 entities.
func BenchmarkTallyAfterWrite10k(b *testing.B) {
	r := tallyRegistry(b, 10000)
	r.Tally()
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		_ = r.SetStatus("m0/00000000", []entity.Status{entity.StatusBusy, entity.StatusIdle}[i%2])
		r.Tally()
	}
}

func BenchmarkTallyFromScratch10k(b *testing.B) {
	r := tallyRegistry(b, 10000)
	for b.Loop() {
		r.tally.Store(nil)
		r.Tally()
	}
}

func TestEach(t *testing.T) {
	r := New("m0")
	for i := range 700 {
		id, _ := entity.MakeID("m0", fmt.Sprintf("%08x", i))
		if err := r.Put(entity.Entity{ID: id, Machine: "m0", Role: entity.RoleBG, Status: entity.StatusIdle}); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[entity.ID]bool{}
	for e := range r.Snapshot().Each {
		seen[e.ID] = true
		if err := r.Remove(e.ID); err != nil { // the snapshot stays as it was
			t.Fatal(err)
		}
	}
	if len(seen) != 700 || r.Snapshot().Len() != 0 {
		t.Fatalf("saw %d, left %d", len(seen), r.Snapshot().Len())
	}
	for range r.Snapshot().Each {
		t.Fatal("an entity in an empty registry")
	}
}
