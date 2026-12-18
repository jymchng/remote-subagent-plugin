package rpc

import (
	"fmt"
	"testing"
	"time"
)

// BenchmarkPlace50 is P19-R1 "placement scoring": choose a machine for `--machine auto` among
// the 50 machines of the S5 mesh, with a RAM floor and a tag filter.
func BenchmarkPlace50(b *testing.B) {
	now := time.Now()
	cands := make([]Candidate, 50)
	for i := range cands {
		cands[i] = Candidate{
			Machine: fmt.Sprintf("m%02d", i), Alive: i%17 != 0, HasClaude: true,
			FreeRAM: uint64(1+i%8) << 30, FreeDisk: uint64(10+i) << 30, Load1: float64(i%5) / 2,
			Sessions: i % 9, Tags: []string{"gpu", "eu"}[:1+i%2], RTT: time.Duration(i) * time.Millisecond,
			InventoryAt: now,
		}
	}
	req := PlaceRequest{MinRAM: 2 << 30, Tags: []string{"gpu"}, Now: now}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := Place(cands, req); err != nil {
			b.Fatal(err)
		}
	}
}
