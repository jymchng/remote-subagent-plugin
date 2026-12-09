package spool

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
)

// The engine floor: the same shape of work as BenchmarkAppendCPU (64 callers, one 256-byte
// value each, one durable commit per call, then a delete) straight on pebble with NO spool
// logic: no committer goroutine, no duplicate lookup, no per-pair sequence, no counters. If the
// spool is close to this, the engine and the disk are the limit and not our code.
func BenchmarkPebbleFloor(b *testing.B) {
	db, err := pebble.Open(b.TempDir(), &pebble.Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	val := make([]byte, 256)
	var next atomic.Int64
	b.ReportAllocs()
	b.SetParallelism(64)
	b.ResetTimer()
	t0 := time.Now()
	b.RunParallel(func(pb *testing.PB) {
		w := next.Add(1)
		i := 0
		for pb.Next() {
			i++
			k := []byte(fmt.Sprintf("m/%04d/%08d", w, i))
			if err := db.Set(k, val, pebble.Sync); err != nil {
				b.Error(err)
				return
			}
			if err := db.Delete(k, pebble.Sync); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.ReportMetric(float64(b.N)/time.Since(t0).Seconds(), "pairs/s")
}
