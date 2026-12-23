package registry

import (
	"fmt"
	"sync"
	"testing"
	"time"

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

// An alias race across machines has one winner everywhere: the earlier claim, then the smaller ID.
func TestAliasRaceHasOneWinnerOnEveryMachine(t *testing.T) {
	mk := func(machine, short string, at int64) entity.Entity {
		id, _ := entity.MakeID(machine, short)
		return entity.Entity{ID: id, Machine: machine, Alias: "build", Role: entity.RoleBG, Status: entity.StatusIdle, AliasAt: at}
	}
	x, y := mk("x", "aaaaaaaa", 200), mk("y", "bbbbbbbb", 100) // y claimed first
	// machine x holds its own claim, then hears y's; machine y the other way round
	rx, ry := New("x"), New("y")
	_ = rx.Put(x)
	_ = ry.Put(y)
	rx.ReplaceMachine("y", []entity.Entity{y})
	ry.ReplaceMachine("x", []entity.Entity{x})
	for name, r := range map[string]*Registry{"x": rx, "y": ry} {
		e, ok := r.ByAlias("build")
		if !ok || e.ID != y.ID {
			t.Fatalf("machine %s: alias build -> %+v, want y's entity (earlier claim)", name, e)
		}
		// P07-R4: the loser's OWNER renames it <alias>-<4hex>; every other machine shows it without the
		// alias until the owner's next announcement carries the new name
		want := ""
		if name == "x" {
			want = "build-aaaa"
		}
		if loser, _ := r.Get(x.ID); loser == nil || loser.Alias != want {
			t.Fatalf("machine %s: loser alias %+v, want %q", name, loser, want)
		}
	}
	// x announces its renamed session; y then shows it under the new name and the winner is untouched
	renamed, _ := rx.Get(x.ID)
	ry.ReplaceMachine("x", []entity.Entity{*renamed})
	if e, _ := ry.ByAlias("build-aaaa"); e == nil || e.ID != x.ID {
		t.Fatalf("y did not learn the renamed alias: %+v", e)
	}
	if e, _ := ry.ByAlias("build"); e == nil || e.ID != y.ID {
		t.Fatalf("the winner lost its alias on y: %+v", e)
	}
	// equal claim times: the smaller ID wins on both sides
	x.AliasAt, y.AliasAt = 100, 100
	rx, ry = New("x"), New("y")
	_ = rx.Put(x)
	_ = ry.Put(y)
	rx.ReplaceMachine("y", []entity.Entity{y})
	ry.ReplaceMachine("x", []entity.Entity{x})
	for name, r := range map[string]*Registry{"x": rx, "y": ry} {
		if e, _ := r.ByAlias("build"); e == nil || e.ID != x.ID {
			t.Fatalf("tie, machine %s: %+v, want x/aaaaaaaa", name, e)
		}
	}
}

// P07-R7: a removed entity stays removed when a late frame that still lists it arrives; a strictly
// newer version (the owner really re-created it) revives it; pruning forgets the tombstone.
func TestTombstonePreventsResurrection(t *testing.T) {
	r := New("m1")
	now := time.Unix(1_800_000_000, 0)
	r.now = func() time.Time { return now }
	old := entOn("m2", "bbbbbbbb", "b1")
	old.UpdatedAt = 1000
	r.ReplaceMachine("m2", []entity.Entity{old})
	if _, ok := r.Get(old.ID); !ok {
		t.Fatal("not stored")
	}
	r.ReplaceMachine("m2", nil) // m2 says it is gone
	if _, ok := r.Get(old.ID); ok {
		t.Fatal("not removed")
	}
	r.ReplaceMachine("m2", []entity.Entity{old}) // a stale frame arrives late
	if _, ok := r.Get(old.ID); ok {
		t.Fatal("a stale frame resurrected a removed entity")
	}
	if r.Tombstones() != 1 {
		t.Fatalf("tombstones %d", r.Tombstones())
	}
	newer := old
	newer.UpdatedAt = 2000
	r.ReplaceMachine("m2", []entity.Entity{newer})
	if _, ok := r.Get(old.ID); !ok {
		t.Fatal("a strictly newer version must revive the entity")
	}
	r.ReplaceMachine("m2", nil)
	now = now.Add(25 * time.Hour)
	if n := r.PruneTombstones(); n != 1 || r.Tombstones() != 0 {
		t.Fatalf("pruned %d, left %d", n, r.Tombstones())
	}
}

// P07-R5: a machine whose wall clock is far behind still loses to an earlier claim it has SEEN,
// and a claim it makes after seeing a remote claim is stamped after it.
func TestHybridClockOrdersAcrossSkew(t *testing.T) {
	slow, fast := New("slow"), New("fast")
	base := time.Unix(1_800_000_000, 0)
	slow.now = func() time.Time { return base.Add(-time.Hour) } // an hour behind
	fast.now = func() time.Time { return base }
	f := entOn("fast", "aaaaaaaa", "job")
	_ = fast.Put(f)
	fe, _ := fast.Get(f.ID)
	slow.ReplaceMachine("fast", []entity.Entity{*fe}) // slow sees fast's claim
	s := entOn("slow", "bbbbbbbb", "other")
	s.Alias = "job2"
	_ = slow.Put(s)
	se, _ := slow.Get(s.ID)
	if se.AliasAt <= fe.AliasAt {
		t.Fatalf("a claim made after seeing a remote claim must be stamped after it: %d <= %d", se.AliasAt, fe.AliasAt)
	}
}

// The address of a session that has moved leads to it, also after a second move and one back.
func TestFollow(t *testing.T) {
	r := New("a")
	put := func(e entity.Entity) {
		if err := r.Put(e); err != nil {
			t.Fatal(err)
		}
	}
	at := func(id, want entity.ID) {
		t.Helper()
		if e, ok := r.Snapshot().Follow(id); !ok || e.ID != want {
			t.Fatalf("%s leads to %+v, not %s", id, e, want)
		}
	}
	e := entity.Entity{ID: "a/11111111", Machine: "a", Role: entity.RoleBG, Alias: "x", SessionID: "11111111-0"}
	put(e.Moved("b/11111111"))
	at("a/11111111", "a/11111111") // b has not told of it yet
	now := e
	now.ID, now.Machine = "b/11111111", "b"
	put(now)
	at("a/11111111", "b/11111111")
	put(now.Moved("c/11111111"))
	now.ID, now.Machine = "c/11111111", "c"
	put(now)
	at("a/11111111", "c/11111111")
	put(now.Moved("a/11111111")) // back; a's own entity is still what it left behind
	if _, ok := r.Snapshot().Follow("b/11111111"); !ok {
		t.Fatal("lost")
	}
	put(e)
	at("b/11111111", "a/11111111")
	at("a/11111111", "a/11111111")
	if e.MovedTo() != "" || e.Moved("nonsense").MovedTo() != "" {
		t.Fatal("not a move")
	}
}
