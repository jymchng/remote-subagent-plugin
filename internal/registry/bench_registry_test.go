package registry

import (
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// BenchmarkLookupP99 is S7 (registry lookup p99 < 1 us, 0 allocs) on a 10,000-entity table.
// One lookup (tens of ns) is below the clock's resolution, so lookups are timed in groups of
// 64 and the per-lookup p50/p99 of the groups is reported.
func BenchmarkLookupP99(b *testing.B) {
	r := New("m1")
	ids := make([]entity.ID, 10000)
	for i := range ids {
		e := ent(fmt.Sprintf("%08x", i), fmt.Sprintf("a%d", i))
		r.Put(e)
		ids[i] = e.ID
	}
	const group = 64
	samples := make([]time.Duration, 0, b.N/group+1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; {
		t0 := time.Now()
		for k := 0; k < group && i < b.N; k, i = k+1, i+1 {
			if _, ok := r.Get(ids[(i*7919)%len(ids)]); !ok {
				b.Fatal("missing")
			}
		}
		samples = append(samples, time.Since(t0)/group)
	}
	b.StopTimer()
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	b.ReportMetric(float64(samples[len(samples)/2].Nanoseconds()), "p50-ns")
	b.ReportMetric(float64(samples[len(samples)*99/100].Nanoseconds()), "p99-ns")
}
