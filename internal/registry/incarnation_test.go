package registry

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// P07-R4: when this machine's own session loses an alias race it is renamed <alias>-<4hex>, and the
// owner is told once (the daemon turns that into a message to the session).
func TestOwnedLoserIsRenamedAndOwnerIsTold(t *testing.T) {
	x := New("x")
	var told []string
	x.OnAliasRenamed = func(e entity.Entity, old string) { told = append(told, string(e.ID)+":"+old+"->"+e.Alias) }
	mine := entOn("x", "aaaaaaaa", "build")
	if err := x.Put(mine); err != nil {
		t.Fatal(err)
	}
	// y claimed "build" earlier than x did
	theirs := entOn("y", "bbbbbbbb", "build")
	theirs.AliasAt = 1
	x.ReplaceMachine("y", []entity.Entity{theirs})
	if e, _ := x.ByAlias("build"); e == nil || e.ID != theirs.ID {
		t.Fatalf("the earlier claim must win: %+v", e)
	}
	got, _ := x.Get(mine.ID)
	if got.Alias != "build-aaaa" {
		t.Fatalf("loser alias %q, want build-aaaa", got.Alias)
	}
	if len(told) != 1 || told[0] != "x/aaaaaaaa:build->build-aaaa" {
		t.Fatalf("owner told %v", told)
	}
	// the rename itself must not be repeated by a re-announcement
	x.ReplaceMachine("y", []entity.Entity{theirs})
	if len(told) != 1 {
		t.Fatalf("told again: %v", told)
	}
}

// P07-R8: a restarted daemon announces a higher incarnation, and a frame from the old run that is
// still in flight is ignored by the receiver.
func TestRestartBumpsIncarnationAndStaleFrameIsIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	a := New("m1")
	a.inc = 1 // deterministic; New starts from the clock so that a lost file still bumps
	if a.Incarnation() != 1 {
		t.Fatalf("first incarnation %d", a.Incarnation())
	}
	_ = a.Put(entOn("m1", "aaaaaaaa", "one"))
	if err := a.Save(path); err != nil {
		t.Fatal(err)
	}
	b := New("m1")
	b.inc = 1
	if err := b.Load(path); err != nil {
		t.Fatal(err)
	}
	if b.Incarnation() != 2 {
		t.Fatalf("after one restart incarnation %d, want 2", b.Incarnation())
	}
	e, _ := b.Get("m1/aaaaaaaa")
	if e == nil || e.Incarnation != 2 {
		t.Fatalf("restored entity must carry the new incarnation: %+v", e)
	}
	if err := b.Save(path); err != nil {
		t.Fatal(err)
	}
	c := New("m1")
	c.inc = 1
	_ = c.Load(path)
	if c.Incarnation() != 3 {
		t.Fatalf("after two restarts incarnation %d, want 3", c.Incarnation())
	}

	// a receiver: sees the new run first, then a straggler from the old run
	rx := New("m2")
	newRun := *e
	oldRun := newRun
	oldRun.Incarnation, oldRun.Alias = 1, "stale"
	rx.ReplaceMachine("m1", []entity.Entity{newRun})
	rx.ReplaceMachine("m1", []entity.Entity{oldRun})
	got, ok := rx.Get("m1/aaaaaaaa")
	if !ok || got.Alias != "one" || got.Incarnation != 2 {
		t.Fatalf("a frame from the old incarnation was applied: %+v", got)
	}
}

// P07-R5/R7: tombstones are compared on the hybrid clock, so an owner whose wall clock stepped back
// after removing an entity can still create a new one.
func TestBackwardsWallClockDoesNotHideANewEntity(t *testing.T) {
	r := New("m1")
	wall := time.Unix(1_800_000_000, 0)
	r.now = func() time.Time { return wall }
	e := entOn("m1", "aaaaaaaa", "one")
	_ = r.Put(e)
	_ = r.Remove(e.ID)
	wall = wall.Add(-2 * time.Hour) // the clock steps back
	e2 := entOn("m1", "aaaaaaaa", "two")
	if err := r.Put(e2); err != nil {
		t.Fatalf("own re-create after a backwards step: %v", err)
	}
	if _, ok := r.Get(e.ID); !ok {
		t.Fatal("the new entity was lost")
	}
	// and the version a peer sees orders after the removal: replicate it into another registry
	// that remembers the removal
	rx := New("m2")
	rx.now = func() time.Time { return wall.Add(2 * time.Hour) }
	first, _ := r.Get(e.ID)
	cp := *first
	rx.ReplaceMachine("m1", []entity.Entity{cp})
	_ = rx.Remove(e.ID)
	_ = r.Remove(e.ID)
	wall = wall.Add(-time.Hour)
	_ = r.Put(entOn("m1", "aaaaaaaa", "three"))
	third, _ := r.Get(e.ID)
	rx.ReplaceMachine("m1", []entity.Entity{*third})
	if _, ok := rx.Get(e.ID); !ok {
		t.Fatalf("a receiver that holds a tombstone ignored a re-created entity (ver %d)", third.Ver)
	}
}

// A daemon whose registry.db is gone still announces a higher incarnation than its previous run: the
// clock-based start value keeps peers from ignoring it as a straggler.
func TestFreshStartIsHigherThanAnEarlierRun(t *testing.T) {
	a := New("m1")
	time.Sleep(3 * time.Millisecond)
	b := New("m1") // as after deleting registry.db
	if b.Incarnation() <= a.Incarnation() {
		t.Fatalf("a fresh start (%d) must outrank the earlier run (%d)", b.Incarnation(), a.Incarnation())
	}
}
