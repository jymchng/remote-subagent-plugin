package mesh

import (
	"fmt"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func fill(n *node, count int) {
	for i := 0; i < count; i++ {
		n.reg.Put(ent(n.name, fmt.Sprintf("%08x", i+1), fmt.Sprintf("s%d", i)))
	}
}

// One of 300 entities changes and the frame that said so is lost. The repair must carry a few
// entities, not all of them, and leave beta with a frame it can still pass on (signature intact).
func TestRepairSendsOnlyTheDifferentBuckets(t *testing.T) {
	a, b := quietPair(t)
	fill(a, 300)
	agree := func() bool { return a.reg.DigestFor("alpha") == b.reg.DigestFor("alpha") }
	eventually(t, 20*time.Second, "beta has all 300", func() bool { return b.reg.Snapshot().Len() == 300 && agree() })
	time.Sleep(500 * time.Millisecond) // the last broadcast is in, so beta holds the newest frame

	b.m.regsync.drop.Store(true)
	changed, _ := entity.MakeID("alpha", "00000007")
	gone, _ := entity.MakeID("alpha", "00000008")
	if err := a.reg.SetStatus(changed, entity.StatusBusy); err != nil {
		t.Fatal(err)
	}
	a.reg.Remove(gone)
	a.reg.Put(ent("alpha", "0000ffff", "new"))
	time.Sleep(120 * time.Millisecond) // the broadcast (50 ms after the change) is lost
	p0, e0 := b.m.regsync.parts.Load(), b.m.regsync.partEnt.Load()
	b.m.regsync.drop.Store(false)

	eventually(t, 10*time.Second, "repaired", func() bool {
		e, ok := b.reg.Get(changed)
		_, still := b.reg.Get(gone)
		_, added := b.reg.ByAlias("new")
		return ok && e.Status == entity.StatusBusy && !still && added && agree()
	})
	parts, ents := b.m.regsync.parts.Load()-p0, b.m.regsync.partEnt.Load()-e0
	if parts == 0 {
		t.Fatal("repaired with a complete frame, not with the buckets that differ")
	}
	if ents > 60*parts {
		t.Fatalf("%d entities in %d partial frames: not a small difference", ents, parts)
	}
	r, ok := b.m.heldFrame("alpha")
	if !ok || b.id.VerifyFrame("alpha", regPayload(r), r.Sig, r.Cert) != nil {
		t.Fatal("beta's copy of alpha's frame no longer verifies, so it cannot be relayed")
	}
}

// If the copy beta completes from is not what it said, the signature fails and it asks for all of it.
func TestPartThatDoesNotVerifyFallsBackToTheCompleteFrame(t *testing.T) {
	a, b := quietPair(t)
	fill(a, 100)
	eventually(t, 20*time.Second, "beta has all 100", func() bool { return b.reg.Snapshot().Len() == 100 })
	time.Sleep(500 * time.Millisecond)
	r := a.m.ownFrame()
	have := b.m.haveBuckets([]string{"alpha"})["alpha"]
	for i := range have { // pretend exactly one bucket differs
		if have[i] != "" {
			have[i] = "x"
			break
		}
	}
	b.m.rr.mu.Lock()
	base := b.m.rr.last["alpha"]
	base.Entities = append([]entity.Entity(nil), base.Entities[:50]...)
	b.m.rr.last["alpha"] = base // beta's copy is damaged
	b.m.rr.mu.Unlock()
	if !a.m.sendPart(a.m.connTo("beta"), r, have) {
		t.Fatal("test setup: no partial frame was sent")
	}
	eventually(t, 10*time.Second, "fallback", func() bool {
		f, _ := b.m.heldFrame("alpha")
		return b.m.regsync.full.Load() > 0 && len(f.Entities) == 100
	})
	if b.reg.Snapshot().Len() != 100 {
		t.Fatal("a frame that does not verify changed the registry")
	}
}
