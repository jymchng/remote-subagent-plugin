package spool

import (
	"encoding/binary"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func wantPending(t *testing.T, s *Spool, d entity.ID, limit, first, last int) {
	t.Helper()
	p := s.Pending(d, limit)
	if len(p) != last-first+1 {
		t.Fatalf("%d pending, want %d to %d", len(p), first, last)
	}
	for i, m := range p {
		if m.MsgID != fmt.Sprint("m", first+i) || m.Dest != d || string(m.Line) != string(msg(m.MsgID, fA, d).Line) || m.Seq != uint64(first+i) {
			t.Fatalf("position %d: %+v", i, m)
		}
	}
}

// The messages that fit in memory come from there and the rest from the DB, in one order without a gap or
// a repetition, whatever has been acknowledged; and the memory is given back.
func TestCacheSpillsToTheDB(t *testing.T) {
	old := cacheMax
	defer func() { cacheMax = old }()
	one := msg("m1", fA, dA)
	cacheMax = int64(encodedSize(&one))*4 + 10
	s := open(t, tmpDir(t), opts())
	defer s.Close()
	for i := 1; i <= 9; i++ {
		if _, err := s.Append(msg(fmt.Sprint("m", i), fA, dA)); err != nil {
			t.Fatal(err)
		}
	}
	if q := s.dests[dA]; len(q.q) != 4 || !q.short {
		t.Fatalf("%d in memory, short %v", len(q.q), q.short)
	}
	wantPending(t, s, dA, 0, 1, 9)
	wantPending(t, s, dA, 3, 1, 3)
	wantPending(t, s, dA, 6, 1, 6)
	for i := 1; i <= 5; i++ {
		p := s.Pending(dA, 1)
		if err := s.AckMany([]AckRef{p[0].Ref()}); err != nil {
			t.Fatal(err)
		}
		wantPending(t, s, dA, 0, i+1, 9)
	}
	if s.cached != 0 {
		t.Fatalf("%d bytes counted for an empty cache", s.cached)
	}
	// One out of the middle, then the rest: the destination starts afresh in memory.
	if err := s.Ack(dA, "m7"); err != nil {
		t.Fatal(err)
	}
	for _, m := range s.Pending(dA, 0) {
		if err := s.AckMany([]AckRef{m.Ref()}); err != nil {
			t.Fatal(err)
		}
	}
	if p := s.Pending(dA, 0); p != nil {
		t.Fatal(p)
	}
	s.Append(msg("m10", fA, dA))
	s.Append(msg("m11", fA, dA))
	wantPending(t, s, dA, 0, 10, 11)
	if q := s.dests[dA]; len(q.q) != 2 || q.short {
		t.Fatalf("%d in memory, short %v", len(q.q), q.short)
	}
	if n := s.DepthWhere(func(d entity.ID) bool { return d == dA }); n != 2 {
		t.Fatal(n)
	}
	if n, err := s.Purge(dA); n != 2 || err != nil || s.cached != 0 {
		t.Fatalf("purge: %d %v, %d bytes still counted", n, err, s.cached)
	}
}

// The spool keeps its own copy of a line: a router's buffer is used again after Append.
func TestAppendCopiesTheLine(t *testing.T) {
	s := open(t, tmpDir(t), opts())
	defer s.Close()
	m := msg("m1", fA, dA)
	want := string(m.Line)
	if _, err := s.Append(m); err != nil {
		t.Fatal(err)
	}
	clear(m.Line)
	if got := string(s.Pending(dA, 0)[0].Line); got != want {
		t.Fatalf("%q", got)
	}
}

// A spool written by a build up to 2.14 has an index record per message. They are removed, and
// repetition, order and acknowledgement work on its messages.
func TestSpoolOfAnOlderBuild(t *testing.T) {
	dir := tmpDir(t)
	s := open(t, dir, opts())
	for i := 1; i <= 3; i++ {
		s.Append(msg(fmt.Sprint("m", i), fA, dA))
		var g [8]byte
		binary.BigEndian.PutUint64(g[:], uint64(i))
		if err := s.db.Set(iKey(dA, fmt.Sprint("m", i)), g[:], pebble.Sync); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	s = open(t, dir, opts())
	defer s.Close()
	it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: []byte{pI}, UpperBound: []byte{pI + 1}})
	if err != nil {
		t.Fatal(err)
	}
	if it.First() {
		t.Error("the old index records are still there")
	}
	it.Close()
	if seq, err := s.Append(msg("m2", fA, dA)); err != nil || seq != 2 {
		t.Fatal(seq, err)
	}
	if err := s.Ack(dA, "m1"); err != nil {
		t.Fatal(err)
	}
	wantPending(t, s, dA, 0, 2, 3)
}

// Pruning and the first load of the table replace the filter while deliveries are recorded: none of them
// may be missing from it afterwards, or the message would be delivered twice.
func TestFilterMissesNothingWhilePruned(t *testing.T) {
	d := openDedup(t, tmpDir(t), DedupOptions{})
	defer d.Close()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				d.Prune(time.Now())
			}
		}
	}()
	var ids []string
	for i := 0; i < 300; i++ {
		id := fmt.Sprint("m", i)
		if err := d.Done("a", id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	close(stop)
	wg.Wait()
	was, err := d.Delivered("a", ids)
	if err != nil {
		t.Fatal(err)
	}
	for i := range was {
		if !was[i] {
			t.Fatalf("%s was recorded and is not known", ids[i])
		}
	}
}

// An old "seen" record that turns into a delivery while it is being pruned stays.
func TestPruneKeepsWhatBecameDelivered(t *testing.T) {
	past := time.Now().Add(-2 * time.Hour)
	now := past
	d := openDedup(t, tmpDir(t), DedupOptions{Now: func() time.Time { return now }})
	defer d.Close()
	d.Begin("a", "m1")
	d.Begin("a", "m2")
	now = time.Now()
	d.Done("a", "m1") // after Prune has read the old record
	d.dropSeen(dKey("a", "m1"))
	d.dropSeen(dKey("a", "never"))
	d.Prune(now)
	if st, _ := d.Begin("a", "m1"); st != DedupDelivered {
		t.Error("m1:", st)
	}
	if st, _ := d.Begin("a", "m2"); st != DedupNew {
		t.Error("m2:", st)
	}
}
