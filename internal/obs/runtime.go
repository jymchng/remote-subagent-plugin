package obs

import (
	"math"
	"runtime"
	"runtime/metrics"
	"sync"
	"time"
)

// RegisterRuntime adds the Go runtime series (P18-R3): goroutines, GC pauses, open file
// descriptors and heap size.
func RegisterRuntime(r *Registry) {
	r.GaugeFunc("rsap_go_goroutines", "Goroutines in the daemon.", nil, func(e Emit) {
		e(float64(runtime.NumGoroutine()))
	})
	r.GaugeFunc("rsap_go_heap_bytes", "Bytes of allocated heap objects.", nil, func(e Emit) {
		e(float64(readUint("/memory/classes/heap/objects:bytes")))
	})
	r.CounterFunc("rsap_go_gc_cycles_total", "Completed GC cycles.", nil, func(e Emit) {
		e(float64(readUint("/gc/cycles/total:gc-cycles")))
	})
	r.HistogramFunc("rsap_go_gc_pause_seconds", "Stop-the-world GC pause latencies (bucketed at the runtime's bucket edges).", GCPauses)
	r.GaugeFunc("rsap_process_open_fds", "Open file descriptors of the daemon (-1 when unknown).", nil, func(e Emit) {
		e(float64(OpenFDs()))
	})
}

var rtMu sync.Mutex

func readUint(name string) uint64 {
	rtMu.Lock()
	defer rtMu.Unlock()
	s := []metrics.Sample{{Name: name}}
	metrics.Read(s)
	if s[0].Value.Kind() == metrics.KindUint64 {
		return s[0].Value.Uint64()
	}
	return 0
}

// GCPauses maps the runtime's GC pause histogram onto our fixed buckets. Each runtime bucket is
// counted at its upper edge (its lower edge for the open-ended last one).
func GCPauses() HistSnapshot {
	rtMu.Lock()
	s := []metrics.Sample{{Name: "/sched/pauses/total/gc:seconds"}}
	metrics.Read(s)
	rtMu.Unlock()
	var out HistSnapshot
	if s[0].Value.Kind() != metrics.KindFloat64Histogram {
		return out
	}
	h := s[0].Value.Float64Histogram()
	for i, c := range h.Counts {
		if c == 0 {
			continue
		}
		edge := h.Buckets[i+1]
		if math.IsInf(edge, 0) {
			edge = h.Buckets[i]
		}
		if math.IsInf(edge, 0) || edge < 0 {
			edge = 0
		}
		d := time.Duration(edge * float64(time.Second))
		out.Counts[bucketOf(d)] += c
		out.Count += c
		out.Sum += d * time.Duration(c)
	}
	return out
}
