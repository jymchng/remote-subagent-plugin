package registry

import (
	"fmt"
	"sync"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func ent(short, alias string) entity.Entity {
	id, err := entity.MakeID("m1", short)
	if err != nil {
		panic(err)
	}
	return entity.Entity{ID: id, Machine: "m1", Alias: alias, Role: entity.RoleBG, Status: entity.StatusIdle}
}

func TestPutGetAlias(t *testing.T) {
	r := New("m1")
	if err := r.Put(ent("aaaaaaaa", "builder")); err != nil {
		t.Fatal(err)
	}
	if e, ok := r.ByAlias("builder"); !ok || e.ID != "m1/aaaaaaaa" {
		t.Fatalf("alias lookup: %v %v", e, ok)
	}
	if err := r.Put(ent("bbbbbbbb", "builder")); err != ErrAliasTaken {
		t.Fatalf("want ErrAliasTaken, got %v", err)
	}
	if _, ok := r.Get("m1/bbbbbbbb"); ok {
		t.Fatal("rejected put must not insert")
	}
}

func TestAliasMoveAndRemove(t *testing.T) {
	r := New("m1")
	r.Put(ent("aaaaaaaa", "one"))
	if err := r.Update("m1/aaaaaaaa", func(e *entity.Entity) { e.Alias = "two" }); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.ByAlias("one"); ok {
		t.Fatal("old alias must be freed")
	}
	if _, ok := r.ByAlias("two"); !ok {
		t.Fatal("new alias missing")
	}
	r.Remove("m1/aaaaaaaa")
	if _, ok := r.ByAlias("two"); ok {
		t.Fatal("alias must go with the entity")
	}
	if r.Remove("m1/aaaaaaaa") != ErrNotFound {
		t.Fatal("second remove must be ErrNotFound")
	}
}

func TestReserve(t *testing.T) {
	r := New("m1")
	id, _ := entity.MakeID("m1", "cccccccc")
	if err := r.ReserveAlias("x", id); err != nil {
		t.Fatal(err)
	}
	other, _ := entity.MakeID("m1", "dddddddd")
	if r.ReserveAlias("x", other) != ErrAliasTaken {
		t.Fatal("second reserve must fail")
	}
	r.ReleaseAlias("x", id)
	if err := r.ReserveAlias("x", other); err != nil {
		t.Fatal("release must free the alias:", err)
	}
	if r.ReserveAlias("rsap", id) == nil || r.ReserveAlias("Bad Name", id) == nil {
		t.Fatal("reserved and invalid aliases must be rejected")
	}
}

func TestSnapshotImmutable(t *testing.T) {
	r := New("m1")
	r.Put(ent("aaaaaaaa", "a"))
	s1 := r.Snapshot()
	r.Put(ent("bbbbbbbb", "b"))
	if s1.Len() != 1 || r.Snapshot().Len() != 2 {
		t.Fatal("old snapshot changed")
	}
	if r.Snapshot().Version <= s1.Version {
		t.Fatal("version must increase")
	}
}

func TestWatch(t *testing.T) {
	r := New("m1")
	ch, cancel := r.Watch()
	r.Put(ent("aaaaaaaa", "a"))
	r.SetStatus("m1/aaaaaaaa", entity.StatusBusy)
	r.Remove("m1/aaaaaaaa")
	want := []EventKind{Added, Updated, Removed}
	for i, k := range want {
		if ev := <-ch; ev.Kind != k {
			t.Fatalf("event %d: got %v want %v", i, ev.Kind, k)
		}
	}
	cancel()
	if _, ok := <-ch; ok {
		t.Fatal("channel must be closed after cancel")
	}
}

// Exactly one of many concurrent claims on one alias wins.
func TestConcurrentAliasRace(t *testing.T) {
	r := New("m1")
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if r.Put(ent(fmt.Sprintf("%08x", i), "contested")) == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("want exactly 1 winner, got %d", wins)
	}
}

func TestReadsDuringWrites(t *testing.T) {
	r := New("m1")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					r.Snapshot().All()
					r.ByAlias("a0")
				}
			}
		}()
	}
	for i := 0; i < 500; i++ {
		r.Put(ent(fmt.Sprintf("%08x", i), fmt.Sprintf("a%d", i)))
	}
	close(stop)
	wg.Wait()
}

func BenchmarkLookup(b *testing.B) {
	r := New("m1")
	for i := 0; i < 10000; i++ {
		r.Put(ent(fmt.Sprintf("%08x", i), fmt.Sprintf("a%d", i)))
	}
	id := entity.ID("m1/00000a00")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := r.Get(id); !ok {
			b.Fatal("missing")
		}
	}
}

func entOn(machine, short, alias string) entity.Entity {
	id, err := entity.MakeID(machine, short)
	if err != nil {
		panic(err)
	}
	return entity.Entity{ID: id, Machine: machine, Alias: alias, Role: entity.RoleBG, Status: entity.StatusIdle}
}

func TestReplaceMachine(t *testing.T) {
	r := New("m1")
	r.Put(entOn("m1", "aaaaaaaa", "mine"))
	ch, cancel := r.Watch()
	defer cancel()

	// first broadcast from m2
	set := []entity.Entity{entOn("m2", "bbbbbbbb", "b1"), entOn("m2", "cccccccc", "c1")}
	if c := r.ReplaceMachine("m2", set); len(c) != 0 {
		t.Fatalf("conflicts %v", c)
	}
	if r.Snapshot().Len() != 3 {
		t.Fatalf("len %d", r.Snapshot().Len())
	}
	// an identical re-broadcast changes nothing and emits no events
	for len(ch) > 0 {
		<-ch
	}
	r.ReplaceMachine("m2", set)
	if len(ch) != 0 {
		t.Fatalf("identical re-send produced %d events", len(ch))
	}
	// a smaller set removes the missing one; own entities are untouched
	r.ReplaceMachine("m2", set[:1])
	if _, ok := r.Get("m2/cccccccc"); ok {
		t.Fatal("stale entity not removed")
	}
	if _, ok := r.Get("m1/aaaaaaaa"); !ok {
		t.Fatal("an entity of another machine was removed")
	}
	// a machine cannot write for another machine
	r.ReplaceMachine("m2", []entity.Entity{entOn("m2", "bbbbbbbb", "b1"), entOn("m1", "dddddddd", "evil")})
	if _, ok := r.Get("m1/dddddddd"); ok {
		t.Fatal("m2 wrote an entity owned by m1")
	}
	// alias conflict: stored without the alias, reported
	c := r.ReplaceMachine("m2", []entity.Entity{entOn("m2", "bbbbbbbb", "b1"), entOn("m2", "eeeeeeee", "mine")})
	if len(c) != 1 || c[0] != "m2/eeeeeeee" {
		t.Fatalf("conflicts %v", c)
	}
	if e, _ := r.Get("m2/eeeeeeee"); e == nil || e.Alias != "" {
		t.Fatalf("conflicting alias kept: %+v", e)
	}
	if e, _ := r.ByAlias("mine"); e == nil || e.Machine != "m1" {
		t.Fatal("the original holder lost its alias")
	}
}

func TestMarkMachine(t *testing.T) {
	r := New("m1")
	r.Put(entOn("m1", "aaaaaaaa", "mine"))
	r.ReplaceMachine("m2", []entity.Entity{entOn("m2", "bbbbbbbb", "b1")})
	r.MarkMachine("m2", entity.StatusUnreachable)
	if e, _ := r.Get("m2/bbbbbbbb"); e.Status != entity.StatusUnreachable {
		t.Fatalf("status %v", e.Status)
	}
	if e, _ := r.Get("m1/aaaaaaaa"); e.Status != entity.StatusIdle {
		t.Fatal("own entity changed")
	}
	// the link comes back: the machine's own broadcast restores the real status
	r.ReplaceMachine("m2", []entity.Entity{entOn("m2", "bbbbbbbb", "b1")})
	if e, _ := r.Get("m2/bbbbbbbb"); e.Status != entity.StatusIdle {
		t.Fatalf("status after re-broadcast %v", e.Status)
	}
}
