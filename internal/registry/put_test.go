package registry

import (
	"fmt"
	"testing"
	"time"
)

// Cost of one Put at several registry sizes (PRD-07 P07-R3 wants cost ~ the change).
func TestPutCostByRegistrySize(t *testing.T) {
	for _, n := range []int{100, 1000, 5000} {
		r := New("m1")
		for i := 0; i < n; i++ {
			r.Put(ent(fmt.Sprintf("%08x", i), fmt.Sprintf("a%d", i)))
		}
		t0 := time.Now()
		const k = 50
		for i := 0; i < k; i++ {
			r.Put(ent(fmt.Sprintf("%08x", n+i), fmt.Sprintf("z%d", i)))
		}
		t.Logf("n=%-5d Put = %v each", n, time.Since(t0)/k)
	}
}
