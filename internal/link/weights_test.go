package link

import (
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// order returns the classes next() picks from full queues, n frames.
func order(t *testing.T, n int) []meshproto.Class {
	t.Helper()
	c := &Conn{}
	for i := range c.queues {
		c.queues[i] = newClassQueue(1000, 1<<20)
	}
	for _, cl := range []meshproto.Class{meshproto.ClassReg, meshproto.ClassMsg, meshproto.ClassRPC, meshproto.ClassBulk} {
		for i := 0; i < 100; i++ {
			b := []byte{byte(cl)}
			c.queues[cl].put(&b)
		}
	}
	var out []meshproto.Class
	pos := 0
	for i := 0; i < n; i++ {
		b := c.next(&pos)
		if b == nil {
			t.Fatal("queues ran dry")
		}
		out = append(out, meshproto.Class((*b)[0]))
	}
	return out
}

func count(cs []meshproto.Class) map[meshproto.Class]int {
	m := map[meshproto.Class]int{}
	for _, c := range cs {
		m[c]++
	}
	return m
}

// SetWeights changes the share of each class on a busy link at once (link.weight_*, P16-R4 hot
// reload of P06-R5's weights).
func TestSetWeightsChangesTheSchedule(t *testing.T) {
	t.Cleanup(func() { SetWeights(DefaultWeightReg, DefaultWeightMsg, DefaultWeightRPC, DefaultWeightBulk) })
	m := count(order(t, 80)) // ten rounds of 1+4+2+1
	if m[meshproto.ClassReg] != 10 || m[meshproto.ClassMsg] != 40 || m[meshproto.ClassRPC] != 20 || m[meshproto.ClassBulk] != 10 {
		t.Fatalf("default shares: %v", m)
	}
	if err := SetWeights(2, 1, 1, 4); err != nil {
		t.Fatal(err)
	}
	m = count(order(t, 80))
	if m[meshproto.ClassReg] != 20 || m[meshproto.ClassMsg] != 10 || m[meshproto.ClassRPC] != 10 || m[meshproto.ClassBulk] != 40 {
		t.Fatalf("2/1/1/4 shares: %v", m)
	}
	if r, ms, rp, b := Weights(); r != 2 || ms != 1 || rp != 1 || b != 4 {
		t.Fatalf("Weights() = %d %d %d %d", r, ms, rp, b)
	}
	for _, bad := range [][4]int{{0, 1, 1, 1}, {1, 17, 1, 1}, {1, 1, -1, 1}} {
		if SetWeights(bad[0], bad[1], bad[2], bad[3]) == nil {
			t.Errorf("SetWeights%v accepted", bad)
		}
	}
	if r, _, _, b := Weights(); r != 2 || b != 4 {
		t.Fatal("a refused SetWeights changed the schedule")
	}
}
