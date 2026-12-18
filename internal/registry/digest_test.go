package registry

import (
	"fmt"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// Anti-entropy asks for digests every round; an unchanged registry must answer from the cache
// (S10: recomputing 10,000 entries each round was most of an idle daemon's CPU), and any change
// must show in the next answer.
func TestDigestCachedPerSnapshot(t *testing.T) {
	r := New("m1")
	for i := 0; i < 200; i++ {
		if err := r.Put(entity.Entity{ID: entity.ID(fmt.Sprintf("m1/%08x", i)), Machine: "m1", Status: entity.StatusIdle}); err != nil {
			t.Fatal(err)
		}
	}
	d1 := r.DigestFor("m1")
	if a := testing.AllocsPerRun(20, func() { r.DigestFor("m1") }); a != 0 {
		t.Fatalf("DigestFor of an unchanged registry allocated %.0f times: not cached", a)
	}
	if got := r.DigestFor("m9"); got != DigestOf(nil) {
		t.Fatalf("machine with no entities: %s", got)
	}
	if err := r.Put(entity.Entity{ID: "m1/00000000", Machine: "m1", Status: entity.StatusBusy}); err != nil {
		t.Fatal(err)
	}
	d2 := r.DigestFor("m1")
	if d2 == d1 {
		t.Fatal("digest unchanged after a status change: stale cache")
	}
	var ents []entity.Entity
	for _, e := range r.Snapshot().All() {
		ents = append(ents, *e)
	}
	if want := DigestOf(ents); d2 != want || r.Digests()["m1"] != want {
		t.Fatalf("cached %s, Digests %s, computed %s", d2, r.Digests()["m1"], want)
	}
}
