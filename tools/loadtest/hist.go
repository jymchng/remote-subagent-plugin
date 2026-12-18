package main

import (
	"math"
	"math/bits"
	"sync/atomic"
	"time"
)

// histogram is a lock-free latency histogram: 8 buckets per power of two of microseconds
// (12% resolution), 1 us to about 1,100 s.
type histogram struct {
	b   [41 * 8]atomic.Int64
	n   atomic.Int64
	max atomic.Int64
}

func newHistogram() *histogram { return &histogram{} }

func bucketOf(us int64) int {
	if us < 1 {
		us = 1
	}
	e := 63 - bits.LeadingZeros64(uint64(us)) // floor(log2)
	frac := int64(0)
	if e >= 3 {
		frac = (us >> (e - 3)) & 7
	} else {
		frac = (us << (3 - e)) & 7
	}
	i := e*8 + int(frac)
	if i >= 41*8 {
		i = 41*8 - 1
	}
	return i
}

// bucketValue is the upper edge of bucket i in microseconds.
func bucketValue(i int) float64 {
	e, f := i/8, i%8
	return math.Ldexp(1+float64(f+1)/8, e)
}

func (h *histogram) add(d time.Duration) {
	us := d.Microseconds()
	h.b[bucketOf(us)].Add(1)
	h.n.Add(1)
	for {
		m := h.max.Load()
		if us <= m || h.max.CompareAndSwap(m, us) {
			break
		}
	}
}

func (h *histogram) reset() {
	for i := range h.b {
		h.b[i].Store(0)
	}
	h.n.Store(0)
	h.max.Store(0)
}

type histSnap struct {
	N      int64       `json:"n"`
	Counts map[int]int `json:"counts,omitempty"` // bucket -> count, for merging
	MaxUS  int64       `json:"max_us"`
}

func (h *histogram) snap() histSnap {
	s := histSnap{N: h.n.Load(), MaxUS: h.max.Load(), Counts: map[int]int{}}
	for i := range h.b {
		if v := h.b[i].Load(); v > 0 {
			s.Counts[i] = int(v)
		}
	}
	return s
}

func (s *histSnap) merge(o histSnap) {
	if s.Counts == nil {
		s.Counts = map[int]int{}
	}
	for k, v := range o.Counts {
		s.Counts[k] += v
	}
	s.N += o.N
	if o.MaxUS > s.MaxUS {
		s.MaxUS = o.MaxUS
	}
}

// pct returns the p-quantile (0..1) in microseconds (bucket upper edge, capped at max).
func (s histSnap) pct(p float64) float64 {
	var total int
	for _, v := range s.Counts {
		total += v
	}
	if total == 0 {
		return 0
	}
	want := int(math.Ceil(p * float64(total)))
	if want < 1 {
		want = 1
	}
	seen := 0
	for i := 0; i < 41*8; i++ {
		seen += s.Counts[i]
		if seen >= want {
			v := bucketValue(i)
			if m := float64(s.MaxUS); v > m && m > 0 {
				v = m
			}
			return v
		}
	}
	return float64(s.MaxUS)
}
