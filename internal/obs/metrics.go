// Package obs is RSAP's observability kit (PRD-18): allocation-free counters, gauges and
// fixed-bucket histograms, a Prometheus text writer, UUIDv7 trace IDs with span events, and the
// daemon's structured logger with rotation and payload redaction. It uses the standard library
// only.
//
// The hot path never allocates: Counter.Add, Gauge.Set and Histogram.Observe are a few atomic
// operations each, and every one of them is a no-op after SetEnabled(false), which benchmarks
// use to measure the cost of observability itself (P18-R11).
package obs

import (
	"math"
	"math/bits"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var enabled atomic.Bool

func init() { enabled.Store(true) }

// SetEnabled turns every metric update and span event on or off for the whole process.
func SetEnabled(on bool) { enabled.Store(on) }

// Enabled reports whether metric updates are recorded.
func Enabled() bool { return enabled.Load() }

// Counter is a monotonically increasing count.
type Counter struct{ v atomic.Uint64 }

// Inc adds one.
func (c *Counter) Inc() {
	if enabled.Load() {
		c.v.Add(1)
	}
}

// Add adds n.
func (c *Counter) Add(n uint64) {
	if enabled.Load() {
		c.v.Add(n)
	}
}

// Value is the current count.
func (c *Counter) Value() uint64 { return c.v.Load() }

// Gauge is a value that goes up and down.
type Gauge struct{ v atomic.Int64 }

// Set stores v.
func (g *Gauge) Set(v int64) {
	if enabled.Load() {
		g.v.Store(v)
	}
}

// Add adds d (negative to subtract).
func (g *Gauge) Add(d int64) {
	if enabled.Load() {
		g.v.Add(d)
	}
}

// Value is the current value.
func (g *Gauge) Value() int64 { return g.v.Load() }

// Histogram bucket layout (PRD-18 design): exponential from 50 µs, doubling up to 6.5536 s, then
// 10 s, then +Inf. Bucket i < histPow2 holds durations <= 50µs·2^i.
const (
	histBase    = 50 * time.Microsecond
	histPow2    = 18 // 50µs .. 6.5536s
	histBuckets = histPow2 + 2
)

// HistogramBounds are the upper bounds of the finite buckets, in seconds.
var HistogramBounds = func() []float64 {
	out := make([]float64, 0, histPow2+1)
	for i := 0; i < histPow2; i++ {
		out = append(out, float64(int64(50)<<i)/1e6) // exact decimal: 5e-05, 0.0001, ... 6.5536
	}
	return append(out, 10)
}()

// Histogram counts durations in fixed buckets, lock-free.
type Histogram struct {
	counts [histBuckets]atomic.Uint64
	sumNS  atomic.Uint64
	count  atomic.Uint64
}

func bucketOf(d time.Duration) int {
	if d <= histBase {
		return 0
	}
	i := bits.Len64(uint64((d - 1) / histBase))
	if i < histPow2 {
		return i
	}
	if d <= 10*time.Second {
		return histPow2
	}
	return histPow2 + 1
}

// Observe records one duration.
func (h *Histogram) Observe(d time.Duration) {
	if !enabled.Load() {
		return
	}
	if d < 0 {
		d = 0
	}
	h.counts[bucketOf(d)].Add(1)
	h.sumNS.Add(uint64(d))
	h.count.Add(1)
}

// Since records the time elapsed since t.
func (h *Histogram) Since(t time.Time) { h.Observe(time.Since(t)) }

// HistSnapshot is a consistent-enough copy for export: Counts are per bucket, not cumulative.
type HistSnapshot struct {
	Counts [histBuckets]uint64
	Sum    time.Duration
	Count  uint64
}

// Snapshot copies the histogram.
func (h *Histogram) Snapshot() HistSnapshot {
	var s HistSnapshot
	for i := range h.counts {
		s.Counts[i] = h.counts[i].Load()
	}
	s.Sum = time.Duration(h.sumNS.Load())
	s.Count = h.count.Load()
	return s
}

// Quantile estimates the q-quantile (0..1) as the upper bound of the bucket it falls in; 0 when
// empty, +Inf when it is in the overflow bucket.
func (s HistSnapshot) Quantile(q float64) float64 {
	var total uint64
	for _, c := range s.Counts {
		total += c
	}
	if total == 0 {
		return 0
	}
	rank := uint64(math.Ceil(q * float64(total)))
	if rank == 0 {
		rank = 1
	}
	var acc uint64
	for i, c := range s.Counts {
		acc += c
		if acc >= rank {
			if i < len(HistogramBounds) {
				return HistogramBounds[i]
			}
			return math.Inf(1)
		}
	}
	return math.Inf(1)
}

// ---------------------------------------------------------------- labelled families

// Vec holds one child per label-value combination. Children are created on first use and never
// removed, so callers must only use bounded label values (P18-R4: no entity or msg_id labels).
// Cache the child returned by With on a hot path: With itself takes a read lock and a map lookup.
type Vec[T any] struct {
	mu       sync.RWMutex
	children map[string]*T
	order    []string
	labels   []string
}

func newVec[T any](labels []string) *Vec[T] {
	return &Vec[T]{children: map[string]*T{}, labels: labels}
}

func vecKey(vals []string) string {
	switch len(vals) {
	case 0:
		return ""
	case 1:
		return vals[0]
	}
	return strings.Join(vals, "\xff")
}

// With returns the child for the label values (in the order the labels were declared).
func (v *Vec[T]) With(vals ...string) *T {
	k := vecKey(vals)
	v.mu.RLock()
	c := v.children[k]
	v.mu.RUnlock()
	if c != nil {
		return c
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if c = v.children[k]; c == nil {
		c = new(T)
		v.children[k] = c
		v.order = append(v.order, k)
	}
	return c
}

// Each calls f for every child in a stable (sorted) order.
func (v *Vec[T]) Each(f func(vals []string, c *T)) { v.each(f) }

func (v *Vec[T]) each(f func(vals []string, c *T)) {
	v.mu.RLock()
	keys := append([]string(nil), v.order...)
	kids := make([]*T, len(keys))
	for i, k := range keys {
		kids[i] = v.children[k]
	}
	v.mu.RUnlock()
	idx := make([]int, len(keys))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool { return keys[idx[a]] < keys[idx[b]] })
	for _, i := range idx {
		var vals []string
		if len(v.labels) == 1 {
			vals = []string{keys[i]}
		} else if len(v.labels) > 1 {
			vals = strings.Split(keys[i], "\xff")
		}
		f(vals, kids[i])
	}
}

// CounterVec is a family of counters.
type CounterVec = Vec[Counter]

// GaugeVec is a family of gauges.
type GaugeVec = Vec[Gauge]

// HistogramVec is a family of histograms.
type HistogramVec = Vec[Histogram]
