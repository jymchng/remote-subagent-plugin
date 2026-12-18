package spool

import (
	"testing"

	"github.com/cockroachdb/pebble/vfs"
)

// withStrictFS makes pebble use a strict in-memory filesystem, on which cut drops everything
// that was not synced (a power cut).
func withStrictFS(t *testing.T) *vfs.MemFS {
	t.Helper()
	fs := vfs.NewStrictMem()
	for _, d := range []string{"/spool", "/dedup"} { // the directories themselves exist durably
		if err := fs.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	root, err := fs.OpenDir("/")
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Sync(); err != nil {
		t.Fatal(err)
	}
	root.Close()
	testFS = fs
	t.Cleanup(func() { testFS = nil })
	return fs
}

func cut(fs *vfs.MemFS, closeFn func() error) {
	fs.SetIgnoreSyncs(true)
	_ = closeFn() // Close's own syncs are ignored: only what was synced before survives
	fs.ResetToSyncedState()
	fs.SetIgnoreSyncs(false)
}

// Persist before ack: every Append that returned survives a power cut. An Ack does not sync
// (it is off the serial delivery path), so an acked message may come back after a cut, to be
// delivered again and answered "duplicate" by the receiver's dedup; a later Append's sync makes
// the earlier deletes durable (WAL order).
func TestPowerCutAppendDurableAckLazy(t *testing.T) {
	fs := withStrictFS(t)
	s := open(t, "/spool", opts())
	for _, id := range []string{"m1", "m2", "m3"} {
		if _, err := s.Append(msg(id, fA, dA)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Ack(dA, "m1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(msg("m4", fA, dA)); err != nil { // syncs, and with it the m1 delete
		t.Fatal(err)
	}
	if err := s.Ack(dA, "m2"); err != nil { // nothing syncs after this one
		t.Fatal(err)
	}
	cut(fs, s.Close)
	s = open(t, "/spool", opts())
	defer s.Close()
	var got []string
	for _, m := range s.Pending(dA, 0) {
		got = append(got, m.MsgID)
	}
	if want := "m2 m3 m4"; join(got) != want {
		t.Fatalf("after the cut pending is %q, want %q (m1's delete synced by m4's append, m2's ack lost)", join(got), want)
	}
}

// Dedup: Begin's "seen" record is not synced (losing it changes nothing: seen and new both
// mean deliver); Done's "delivered" is, because it is what stops a redelivery.
func TestPowerCutDedupOnlyDoneIsDurable(t *testing.T) {
	fs := withStrictFS(t)
	d, err := OpenDedup("/dedup", DedupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := d.Begin("a", "delivered"); st != DedupNew {
		t.Fatal(st)
	}
	if err := d.Done("a", "delivered"); err != nil {
		t.Fatal(err)
	}
	if st, _ := d.Begin("a", "begun"); st != DedupNew {
		t.Fatal(st)
	}
	cut(fs, d.Close)
	d, err = OpenDedup("/dedup", DedupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if st, _ := d.Begin("a", "delivered"); st != DedupDelivered {
		t.Fatalf("Done lost in a power cut: %v", st)
	}
	if st, _ := d.Begin("a", "begun"); st != DedupNew {
		t.Fatalf("Begin's record survived the cut (%v): it is synced, which costs an fsync per message for nothing", st)
	}
}

func join(s []string) string {
	out := ""
	for i, x := range s {
		if i > 0 {
			out += " "
		}
		out += x
	}
	return out
}

// A batch of deliveries is recorded with one synced write: every id DoneMany was given survives a
// power cut, and so a resent batch is answered "duplicate" instead of being delivered again.
func TestPowerCutDoneManyIsDurable(t *testing.T) {
	fs := withStrictFS(t)
	d, err := OpenDedup("/dedup", DedupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"m1", "m2", "m3", "m4"}
	for _, id := range ids {
		if st, _ := d.Begin("a", id); st != DedupNew {
			t.Fatal(st)
		}
	}
	if err := d.DoneMany("a", ids); err != nil {
		t.Fatal(err)
	}
	cut(fs, d.Close)
	d, err = OpenDedup("/dedup", DedupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, id := range ids {
		if st, _ := d.Begin("a", id); st != DedupDelivered {
			t.Fatalf("%s: DoneMany lost in a power cut: %v", id, st)
		}
	}
}
