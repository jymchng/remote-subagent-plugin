package registry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func own(machine, short, alias string) entity.Entity {
	id, _ := entity.MakeID(machine, short)
	return entity.Entity{ID: id, Machine: machine, Alias: alias, Role: entity.RoleBG, Label: entity.LabelLocal, Status: entity.StatusIdle}
}

// P07-R8: a restarted daemon gets its own entities, its tombstones and its clock back; replicas of
// other machines are not saved (their owners re-announce them).
func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	r := New("m1")
	_ = r.Put(own("m1", "aaaaaaaa", "keep"))
	_ = r.Put(own("m1", "bbbbbbbb", "gone"))
	r.ReplaceMachine("m2", []entity.Entity{own("m2", "cccccccc", "theirs")})
	if err := r.Remove("m1/bbbbbbbb"); err != nil {
		t.Fatal(err)
	}
	claim, _ := r.Get("m1/aaaaaaaa")
	if err := r.Save(path); err != nil {
		t.Fatal(err)
	}

	r2 := New("m1")
	if err := r2.Load(path); err != nil {
		t.Fatal(err)
	}
	e, ok := r2.ByAlias("keep")
	if !ok || e.ID != "m1/aaaaaaaa" || e.AliasAt != claim.AliasAt || e.UpdatedAt != claim.UpdatedAt {
		t.Fatalf("own entity not restored intact: %+v (want AliasAt %d)", e, claim.AliasAt)
	}
	if _, ok := r2.Get("m2/cccccccc"); ok {
		t.Fatal("a replica of another machine was persisted")
	}
	if r2.Tombstones() != 1 {
		t.Fatalf("tombstones after restart: %d, want 1", r2.Tombstones())
	}
	// the removed entity must not come back from a stale frame that still lists it
	gone := own("m1", "bbbbbbbb", "gone")
	gone.UpdatedAt = 1
	if err := r2.put(gone, true); err != ErrTombstoned {
		t.Fatalf("stale frame revived a removed entity after restart: %v", err)
	}
}

// The clock never goes backwards across a restart, even when the wall clock did (or a remote stamp
// had pulled the saved clock ahead of it): a claim made after the restart is stamped after every
// claim the old process made.
func TestClockSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	r := New("m1")
	later := time.Now().Add(2 * time.Hour) // a remote stamp pulled our clock ahead of the wall clock
	r.clk.observe(later.UnixMilli()<<hlcShift, time.Now())
	_ = r.Put(own("m1", "aaaaaaaa", "first"))
	first, _ := r.ByAlias("first")
	if err := r.Save(path); err != nil {
		t.Fatal(err)
	}
	r2 := New("m1") // wall clock is back at "now"
	if err := r2.Load(path); err != nil {
		t.Fatal(err)
	}
	_ = r2.Put(own("m1", "bbbbbbbb", "second"))
	if second, _ := r2.ByAlias("second"); second.AliasAt <= first.AliasAt {
		t.Fatalf("clock went backwards across a restart: %d <= %d", second.AliasAt, first.AliasAt)
	}
}

func TestLoadMissingFileIsEmpty(t *testing.T) {
	r := New("m1")
	if err := r.Load(filepath.Join(t.TempDir(), "nope.db")); err != nil {
		t.Fatal(err)
	}
	if len(r.Snapshot().All()) != 0 {
		t.Fatal("not empty")
	}
}

// A corrupt or foreign file never stops the daemon: it is moved aside and the registry starts empty.
func TestLoadCorruptFailsSoft(t *testing.T) {
	for name, content := range map[string]string{
		"garbage":       "not json at all {{{",
		"truncated":     `{"v":1,"machine":"m1","entities":[{"ID":"m1/aaaa`,
		"other machine": `{"v":1,"machine":"someone-else","entities":[]}`,
		"future format": `{"v":99,"machine":"m1","entities":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "registry.db")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			r := New("m1")
			err := r.Load(path)
			if err == nil || !strings.Contains(err.Error(), "corrupt") {
				t.Fatalf("want a corrupt error, got %v", err)
			}
			if _, serr := os.Stat(path); serr == nil {
				t.Fatal("the bad file was left in place")
			}
			if m, _ := filepath.Glob(path + ".corrupt-*"); len(m) != 1 {
				t.Fatalf("bad file not moved aside: %v", m)
			}
			if err := r.Put(own("m1", "aaaaaaaa", "ok")); err != nil { // usable, and saves fresh
				t.Fatal(err)
			}
			if err := r.Save(path); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Save is atomic: no temporary files are left behind, and the file is private.
func TestSaveLeavesNoTempAndIsPrivate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.db")
	r := New("m1")
	_ = r.Put(own("m1", "aaaaaaaa", ""))
	for i := 0; i < 3; i++ {
		if err := r.Save(path); err != nil {
			t.Fatal(err)
		}
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("directory holds %d files, want only registry.db", len(ents))
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
}

func TestAutoSaveWritesOnChangeAndOnStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	r := New("m1")
	stop := r.AutoSave(path, 20*time.Millisecond, nil)
	_ = r.Put(own("m1", "aaaaaaaa", "a"))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, _ := os.ReadFile(path); strings.Contains(string(b), "aaaaaaaa") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "aaaaaaaa") {
		t.Fatal("a change was not saved")
	}
	_ = r.Put(own("m1", "bbbbbbbb", "b"))
	stop() // the final save catches what the timer had not written yet
	stop() // and stop is safe twice
	r2 := New("m1")
	if err := r2.Load(path); err != nil {
		t.Fatal(err)
	}
	if _, ok := r2.Get("m1/bbbbbbbb"); !ok {
		t.Fatal("the final save on stop was lost")
	}
}

// P07-R2: equal entity sets have equal digests whatever the order, and any change of ID, version,
// status or alias changes it. An owner never reports itself unreachable, so a replica's local
// "unreachable" overlay does not count as a difference.
func TestDigest(t *testing.T) {
	a, b := own("m1", "aaaaaaaa", "x"), own("m1", "bbbbbbbb", "y")
	a.UpdatedAt, b.UpdatedAt = 10, 20
	base := DigestOf([]entity.Entity{a, b})
	if DigestOf([]entity.Entity{b, a}) != base {
		t.Fatal("order matters")
	}
	if DigestOf(nil) == base {
		t.Fatal("empty equals non-empty")
	}
	for name, mut := range map[string]func(e *entity.Entity){
		"version": func(e *entity.Entity) { e.UpdatedAt++ },
		"status":  func(e *entity.Entity) { e.Status = entity.StatusBusy },
		"alias":   func(e *entity.Entity) { e.Alias = "z" },
		"id":      func(e *entity.Entity) { e.ID = "m1/cccccccc" },
	} {
		c := a
		mut(&c)
		if DigestOf([]entity.Entity{c, b}) == base {
			t.Fatalf("%s change not detected", name)
		}
	}
	u := a
	u.Status = entity.StatusUnreachable
	if DigestOf([]entity.Entity{u, b}) != DigestOf([]entity.Entity{a, b}) {
		t.Fatal("a replica's unreachable overlay changed the digest")
	}
	ext := own("m1", "eeeeeeee", "")
	ext.Role = entity.RoleExt
	if DigestOf([]entity.Entity{a, b, ext}) != base {
		t.Fatal("an ext entity changed the digest")
	}
}

// Two registries converge to the same digest for a machine once one has applied the other's
// announcement, including after the owner refreshed an entity without changing it.
func TestDigestsAgreeAfterReplace(t *testing.T) {
	owner, replica := New("m1"), New("m2")
	_ = owner.Put(own("m1", "aaaaaaaa", "a"))
	_ = owner.Put(own("m1", "bbbbbbbb", ""))
	announce := func() {
		var ents []entity.Entity
		for _, e := range owner.Snapshot().All() {
			ents = append(ents, *e)
		}
		replica.ReplaceMachine("m1", ents)
	}
	announce()
	if owner.DigestFor("m1") != replica.DigestFor("m1") {
		t.Fatal("digests differ after the first announcement")
	}
	time.Sleep(3 * time.Millisecond)
	_ = owner.Update("m1/bbbbbbbb", func(e *entity.Entity) {}) // a refresh: new UpdatedAt, same content
	announce()
	if owner.DigestFor("m1") != replica.DigestFor("m1") {
		t.Fatal("a refresh left the replica's digest different for good")
	}
	_ = owner.SetStatus("m1/aaaaaaaa", entity.StatusBusy)
	if owner.DigestFor("m1") == replica.DigestFor("m1") {
		t.Fatal("a change was not visible in the digest")
	}
	announce()
	if owner.DigestFor("m1") != replica.DigestFor("m1") {
		t.Fatal("digests differ after the change was announced")
	}
}
