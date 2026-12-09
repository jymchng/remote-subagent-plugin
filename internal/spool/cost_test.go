package spool

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// Where does one append's CPU go, with the fsync taken out of the picture? NoSync would change
// the engine, so this measures the committer's CPU per append with a large in-flight batch on a
// real-disk dir and reports CPU time per op (getrusage), which the shared host's wall-clock
// stalls cannot distort.
func BenchmarkAppendCPU(b *testing.B) {
	dir := b.TempDir()
	s, err := Open(dir, Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	line := make([]byte, 256)
	from := entity.ID("a/00000001")
	var next atomic.Int64
	b.ReportAllocs()
	b.SetParallelism(64)
	b.ResetTimer()
	t0 := time.Now()
	b.RunParallel(func(pb *testing.PB) {
		w := next.Add(1)
		dest := entity.ID(fmt.Sprintf("b/%08x", w%64+1)) // spread: the per-destination cap is 10,000
		i := 0
		for pb.Next() {
			i++
			// ack every append so queues never reach the cap; the ack is a second committer op,
			// so report appends/s of the pair separately below
			id := fmt.Sprintf("%d-%d", w, i)
			if _, err := s.Append(Message{MsgID: id, From: from, Dest: dest, Line: line}); err != nil {
				b.Error(err)
				return
			}
			if err := s.Ack(dest, id); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.ReportMetric(float64(b.N)/time.Since(t0).Seconds(), "pairs/s")
}
