package registry

import (
	"sync"
	"time"
)

// Hybrid logical clock (PRD-07 P07-R5). A stamp is wall milliseconds shifted left 16 bits plus a
// counter, so stamps from machines with skewed clocks still order consistently once each machine
// has seen the other's: observe pulls our clock up to anything we are shown, so a claim we make
// after learning of a remote claim is stamped after it. Comparison is plain integer comparison.
//
// Stamps from a build that wrote plain unix milliseconds are smaller than any stamp here; that
// only matters in a mixed-version mesh, where the older claim wins.
type hlc struct {
	mu   sync.Mutex
	last int64
}

const hlcShift = 16

// maxAhead bounds how far a remote stamp may pull the clock ahead of the wall clock, so one
// garbage value cannot make every later claim lose.
const maxAhead = 24 * time.Hour

func (c *hlc) now(wall time.Time) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := wall.UnixMilli() << hlcShift
	if w > c.last {
		c.last = w
	} else {
		c.last++
	}
	return c.last
}

func (c *hlc) observe(remote int64, wall time.Time) {
	if remote <= 0 || remote > (wall.Add(maxAhead).UnixMilli()<<hlcShift) {
		return
	}
	c.mu.Lock()
	if remote > c.last {
		c.last = remote
	}
	c.mu.Unlock()
}

// peek is the current high-water mark (for persistence).
func (c *hlc) peek() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}
