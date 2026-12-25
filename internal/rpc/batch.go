package rpc

import (
	"fmt"
	"slices"
)

// Batch places the sessions of one fan-out (PRD-30 P30-R1): each next one with those before it counted as load, so that
// all of them are placed before the first is started and no machine gets more than it has room for. It is not safe for
// concurrent use.
type Batch struct {
	Cands  []Candidate
	Req    PlaceRequest // Prefer is not used
	Spread bool         // no machine gets one more before every machine that can take one has as many
	Cost   uint64       // free RAM that a session is expected to take

	placed map[string]int
}

// Next chooses the machine of one more session, none of those in not.
func (b *Batch) Next(not ...string) (Candidate, Reason, error) {
	cands := slices.Clone(b.Cands)
	for i := range cands {
		c, n := &cands[i], b.placed[cands[i].Machine]
		c.FreeRAM -= min(c.FreeRAM, uint64(n)*b.Cost)
		c.Load1 += float64(n)
		c.Sessions += n
		if c.Room != nil {
			left := *c.Room - n
			c.Room = &left
		}
	}
	req := b.Req
	req.Prefer, req.Exclude = "", append(slices.Clone(req.Exclude), not...)
	c, why, err := Place(cands, req)
	if err != nil {
		return c, "", err
	}
	for round := 0; b.Spread && b.placed[c.Machine] > round; round++ {
		fewer := req
		fewer.Exclude = slices.Clone(req.Exclude)
		for m, n := range b.placed {
			if n > round {
				fewer.Exclude = append(fewer.Exclude, m)
			}
		}
		if x, y, err := Place(cands, fewer); err == nil {
			c, why = x, y
			break
		}
	}
	if b.placed == nil {
		b.placed = map[string]int{}
	}
	b.placed[c.Machine]++
	return c, why, nil
}

// Drop gives back the place of a session that did not start on machine.
func (b *Batch) Drop(machine string) { b.placed[machine]-- }

// Fits says why n sessions have no room on c, a machine that was asked for by name; nil: they have.
func (b *Batch) Fits(c Candidate, n int) error {
	need := b.Req.MinRAM + uint64(n-1)*b.Cost
	switch {
	case c.Room != nil && n > *c.Room:
		return &PlaceError{"machine_full", fmt.Sprintf("%s has room for %d more session(s) (session.max_running), and this call asks for %d", c.Machine, max(*c.Room, 0), n)}
	case c.FreeRAM < need:
		return &PlaceError{"resource_exhausted", fmt.Sprintf("%d session(s) need about %s of free RAM on %s, which has %s", n, humanBytes(need), c.Machine, humanBytes(c.FreeRAM))}
	case c.FreeDisk < b.Req.MinDisk:
		return &PlaceError{"resource_exhausted", fmt.Sprintf("%s has %s of free disk, and a session needs %s", c.Machine, humanBytes(c.FreeDisk), humanBytes(b.Req.MinDisk))}
	}
	return nil
}
