package spool

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// BenchmarkSpoolAppend1024 is S9 / P09-R9: appends per second with 1,024 appends in flight
// (1,024 goroutines, 16 destinations, 256-byte lines), and the append latency p50/p99. Compare
// p99 with BenchmarkFsync's p99 on the same disk (S9: p99 <= 4 x fsync p99). Set
// RSAP_TEST_DISK_DIR to put the spool on a real disk when the temp dir is a RAM disk.
// "max" keeps all 1,024 busy (throughput; latency is then queueing: 1,024 / rate). "paced10k"
// offers the S9 rate, 10,000 appends/s, from the same 1,024 goroutines, so its latency is the
// spool's own at the target load.
func BenchmarkSpoolAppend1024(b *testing.B) {
	b.Run("max", func(b *testing.B) { benchSpoolAppend(b, 0) })
	b.Run("paced10k", func(b *testing.B) { benchSpoolAppend(b, 10000) })
}

func benchSpoolAppend(b *testing.B, rate int) {
	o := opts()
	o.MaxPerDest, o.MaxBytesPerDest = 1<<30, 1<<40 // measure appends, not the per-destination cap
	s := open(b, tmpDir(b), o)
	defer s.Close()
	const inflight = 1024
	line := make([]byte, 256)
	lat := make([]time.Duration, b.N)
	var next atomic.Int64
	var wg sync.WaitGroup
	b.ReportAllocs()
	b.ResetTimer()
	start := time.Now()
	for g := 0; g < inflight; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			from := entity.ID(fmt.Sprintf("a/%08x", g+1))
			dest := entity.ID(fmt.Sprintf("b/%08x", g%16+1))
			for {
				i := next.Add(1) - 1
				if i >= int64(b.N) {
					return
				}
				if rate > 0 {
					if d := time.Until(start.Add(time.Duration(i) * time.Second / time.Duration(rate))); d > 0 {
						time.Sleep(d)
					}
				}
				t0 := time.Now()
				if _, err := s.Append(Message{MsgID: fmt.Sprint(i), From: from, Dest: dest, Line: line}); err != nil {
					b.Error(err)
					return
				}
				lat[i] = time.Since(t0)
			}
		}(g)
	}
	wg.Wait()
	b.StopTimer()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "appends/s")
	b.ReportMetric(float64(lat[b.N/2].Microseconds()), "p50-us")
	b.ReportMetric(float64(lat[b.N*99/100].Microseconds()), "p99-us")
}

// BenchmarkFsync is the disk's own fsync latency on the spool's directory: one 4 KiB write
// plus fsync per op, sequential, p50/p99 reported. It is the denominator of S9's p99 bound.
func BenchmarkFsync(b *testing.B) {
	f, err := os.Create(filepath.Join(tmpDir(b), "fsync.dat"))
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, 4096)
	lat := make([]time.Duration, b.N)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		t0 := time.Now()
		if _, err := f.Write(buf); err != nil {
			b.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			b.Fatal(err)
		}
		lat[i] = time.Since(t0)
	}
	b.StopTimer()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	b.ReportMetric(float64(lat[b.N/2].Microseconds()), "p50-us")
	b.ReportMetric(float64(lat[b.N*99/100].Microseconds()), "p99-us")
}
