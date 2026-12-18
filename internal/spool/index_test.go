package spool

import (
	"fmt"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// The in-memory index must give the same answers as the DB whatever the hash does. With every
// key hashing to the same value, each lookup falls back to the DB and every operation must still
// be exact: duplicates found, unknown acks ignored, the right message acked, purge and reopen.
func TestIndexForcedCollisions(t *testing.T) {
	for _, name := range []string{"real", "constant", "two-buckets"} {
		t.Run(name, func(t *testing.T) {
			switch name {
			case "constant":
				hashFor = func([]byte) uint64 { return 42 }
			case "two-buckets":
				hashFor = func(ik []byte) uint64 { return uint64(ik[len(ik)-1] & 1) }
			}
			t.Cleanup(func() { hashFor = nil })
			indexScenario(t)
		})
	}
}

func indexScenario(t *testing.T) {
	dir := tmpDir(t)
	s := open(t, dir, opts())
	for i := 0; i < 20; i++ {
		seq, err := s.Append(msg(fmt.Sprint("m", i), fA, dA))
		if err != nil || seq != uint64(i+1) {
			t.Fatalf("append %d: %d %v", i, seq, err)
		}
	}
	// Duplicates return the original sequence and queue nothing.
	for i := 0; i < 20; i++ {
		seq, err := s.Append(msg(fmt.Sprint("m", i), fA, dA))
		if err != nil || seq != uint64(i+1) {
			t.Fatalf("dup %d: %d %v", i, seq, err)
		}
	}
	// Unknown ids, and known ids of another destination, ack nothing.
	if err := s.Ack(dA, "nope"); err != nil {
		t.Fatal(err)
	}
	if err := s.Ack(dB, "m3"); err != nil {
		t.Fatal(err)
	}
	if n := len(s.Pending(dA, 0)); n != 20 {
		t.Fatalf("pending %d after unknown acks", n)
	}
	// Ack the odd ones; exactly those go.
	for i := 1; i < 20; i += 2 {
		if err := s.Ack(dA, fmt.Sprint("m", i)); err != nil {
			t.Fatal(err)
		}
	}
	p := s.Pending(dA, 0)
	if len(p) != 10 {
		t.Fatalf("pending %d", len(p))
	}
	for k, m := range p {
		if m.MsgID != fmt.Sprint("m", 2*k) {
			t.Fatalf("pending[%d] = %s", k, m.MsgID)
		}
	}
	// An acked id is new again (a fresh message with the next sequence).
	if seq, err := s.Append(msg("m1", fA, dA)); err != nil || seq != 21 {
		t.Fatalf("re-append acked id: %d %v", seq, err)
	}
	// Reopen rebuilds the index from disk.
	s.Close()
	s = open(t, dir, opts())
	if seq, err := s.Append(msg("m4", fA, dA)); err != nil || seq != 5 {
		t.Fatalf("dup after reopen: %d %v", seq, err)
	}
	if err := s.Ack(dA, "m4"); err != nil {
		t.Fatal(err)
	}
	if n := len(s.Pending(dA, 0)); n != 10 {
		t.Fatalf("pending %d after reopen+ack", n)
	}
	// Purge drops the index entries too: the same ids are new afterwards.
	s.Append(msg("b1", fA, dB))
	if n, err := s.Purge(dA); err != nil || n != 10 {
		t.Fatalf("purge %d %v", n, err)
	}
	if seq, err := s.Append(msg("m0", fA, dA)); err != nil || seq != 22 {
		t.Fatalf("append after purge: %d %v", seq, err)
	}
	if seq, err := s.Append(msg("b1", fA, dB)); err != nil || seq != 1 {
		t.Fatalf("other dest after purge: %d %v", seq, err)
	}
	s.Close()
}

// After a burst of appends and acks the index holds exactly the pending messages: no entry leaks.
func TestIndexNoLeak(t *testing.T) {
	s := open(t, tmpDir(t), opts())
	defer s.Close()
	for i := 0; i < 500; i++ {
		d := entity.ID(fmt.Sprintf("b/%08x", i%7+1))
		id := fmt.Sprint("x", i)
		if _, err := s.Append(msg(id, fA, d)); err != nil {
			t.Fatal(err)
		}
		if i%5 != 0 {
			if err := s.Ack(d, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.Purge(entity.ID("b/00000001"))
	// Synchronise with the committer (it owns idx) before reading it.
	s.Ack(dA, "sync")
	n := 0
	for _, e := range s.idx {
		n += int(e.n)
	}
	if want := s.Stats().TotalDepth; n != want {
		t.Fatalf("index counts %d messages, spool holds %d", n, want)
	}
}

// One pending message and another id with the same hash: the fast path (n == 1, gseq known) must
// verify the stored MsgID, or the ack would delete the wrong message and the append would be
// taken for a duplicate.
func TestIndexSingleEntryCollisionVerified(t *testing.T) {
	hashFor = func([]byte) uint64 { return 7 }
	t.Cleanup(func() { hashFor = nil })
	s := open(t, tmpDir(t), opts())
	defer s.Close()
	if seq, _ := s.Append(msg("only", fA, dA)); seq != 1 {
		t.Fatal(seq)
	}
	if err := s.Ack(dA, "other"); err != nil {
		t.Fatal(err)
	}
	if p := s.Pending(dA, 0); len(p) != 1 || p[0].MsgID != "only" {
		t.Fatalf("ack of a colliding id removed %v", p)
	}
	if seq, err := s.Append(msg("other", fA, dA)); err != nil || seq != 2 {
		t.Fatalf("colliding new id taken as duplicate: %d %v", seq, err)
	}
}
