package rpc

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"
)

func batchOf(n int, mod func(i int, c *Candidate)) *Batch {
	b := &Batch{Req: PlaceRequest{MinRAM: 1 << 30, MinDisk: 1 << 30}, Cost: 1 << 30}
	for i := range n {
		c := Candidate{Machine: string(rune('a' + i)), Alive: true, HasClaude: true, FreeRAM: 8 << 30, FreeDisk: 9 << 30, InventoryAt: time.Now()}
		if mod != nil {
			mod(i, &c)
		}
		b.Cands = append(b.Cands, c)
	}
	return b
}

func placeAll(b *Batch, max int) (counts map[string]int, err error) {
	counts = map[string]int{}
	for range max {
		c, _, err := b.Next()
		if err != nil {
			return counts, err
		}
		counts[c.Machine]++
	}
	return counts, nil
}

func TestBatchSpreadsOverEqualMachines(t *testing.T) {
	got, err := placeAll(batchOf(3, nil), 6)
	if err != nil || got["a"] != 2 || got["b"] != 2 || got["c"] != 2 {
		t.Errorf("%v %v", got, err)
	}
}

func TestBatchNeverOverfillsAMachine(t *testing.T) {
	two := 2
	b := batchOf(3, func(i int, c *Candidate) {
		switch i {
		case 0: // the best by far, for three sessions
			c.FreeRAM, c.FreeDisk = 3<<30, 900<<30
		case 1:
			c.Room = &two
		case 2:
			c.FreeRAM = 1 << 30
		}
	})
	got, err := placeAll(b, 100)
	var pe *PlaceError
	if !errors.As(err, &pe) || pe.Code != CodeNoMachineFits || got["a"] != 3 || got["b"] != 2 || got["c"] != 1 {
		t.Errorf("%v %v", got, err)
	}
	if two != 2 || b.Cands[0].FreeRAM != 3<<30 {
		t.Error("the candidates were changed")
	}
	b.Drop("b")
	if c, _, err := b.Next(); err != nil || c.Machine != "b" {
		t.Errorf("after a session that did not start: %v %v", c.Machine, err)
	}
}

func TestBatchSpreadPutsASecondOnlyWhenAllHaveOne(t *testing.T) {
	b := batchOf(4, func(i int, c *Candidate) {
		switch i {
		case 0: // would get them all
			c.FreeRAM, c.FreeDisk = 90<<30, 900<<30
		case 2: // takes one
			c.FreeRAM = 1 << 30
		case 3: // takes none
			c.HasClaude = false
		}
	})
	if got, _ := placeAll(b, 4); got["a"] != 4 {
		t.Fatalf("without spread %v", got)
	}
	b.placed, b.Spread = nil, true
	for i, want := range []map[string]int{{"a": 1, "b": 1, "c": 1}, {"a": 2, "b": 2, "c": 1}, {"a": 3, "b": 2, "c": 1}} {
		if _, err := placeAll(b, 3-i); err != nil || !maps.Equal(b.placed, want) {
			t.Errorf("%d: %v, want %v (%v)", i, b.placed, want, err)
		}
	}
	b = batchOf(3, nil)
	if c, _, err := b.Next("a", "b"); err != nil || c.Machine != "c" {
		t.Errorf("%v %v", c.Machine, err)
	}
}

func TestFitsOnANamedMachine(t *testing.T) {
	b, two := batchOf(1, nil), 2
	c := b.Cands[0]
	for _, x := range []struct {
		n    int
		mod  func(c *Candidate)
		want string
	}{
		{8, func(*Candidate) {}, ""},
		{9, func(*Candidate) {}, "resource_exhausted: 9 session(s) need about 9 GiB of free RAM on a, which has 8 GiB"},
		{2, func(c *Candidate) { c.Room = &two }, ""},
		{3, func(c *Candidate) { c.Room = &two }, "machine_full: a has room for 2 more"},
		{1, func(c *Candidate) { c.FreeDisk = 5 }, "resource_exhausted: a has 5 B of free disk"},
	} {
		y := c
		x.mod(&y)
		if err := b.Fits(y, x.n); (err == nil) != (x.want == "") || err != nil && !strings.HasPrefix(err.Error(), x.want) {
			t.Errorf("%d: %v, want %q", x.n, err, x.want)
		}
	}
}
