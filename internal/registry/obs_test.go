package registry

import (
	"fmt"
	"testing"
)

// Lookups on the message path record nothing (they used to time one in 64, at a cost of 24%
// on BenchmarkLookup); SampleLookups records real lookups of the live snapshot.
func TestLookupTimingIsOffTheHotPath(t *testing.T) {
	r := New("m1")
	for i := 0; i < 100; i++ {
		r.Put(ent(fmt.Sprintf("%08x", i), fmt.Sprintf("a%d", i)))
	}
	before := lookupSeconds.Snapshot().Count
	for i := 0; i < 1000; i++ {
		r.Get("m1/00000010")
		r.ByAlias("a10")
	}
	if got := lookupSeconds.Snapshot().Count; got != before {
		t.Fatalf("Get and ByAlias recorded %d lookups; they must record none", got-before)
	}
	r.SampleLookups(8)
	if got := lookupSeconds.Snapshot().Count - before; got != 16 {
		t.Fatalf("SampleLookups(8) recorded %d lookups, want 16 (by ID and by alias)", got)
	}
	New("m2").SampleLookups(8) // empty: nothing to time, no panic
	if allocs := testing.AllocsPerRun(1000, func() { r.Get("m1/00000010") }); allocs != 0 {
		t.Fatalf("Get allocates %v", allocs)
	}
}
