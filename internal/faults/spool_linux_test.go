//go:build linux

package faults

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// spoolLogs lists the spool's write-ahead log files, oldest first.
func spoolLogs(t *testing.T, m *machine) []string {
	t.Helper()
	var out []string
	_ = filepath.Walk(filepath.Join(m.home(), "spool"), func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() && strings.HasSuffix(p, ".log") {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// A spool log segment cut in half while the daemon is down (media damage, not a crash: the cut
// records had been fsynced and acknowledged). Documented behaviour: the daemon starts; everything
// before the cut is delivered, in order, and nothing after it; no partial record is ever
// delivered; new sends work. Pebble reads a cut tail like the torn write of a crash, so the loss of
// the records after the cut is not detected (recorded in prds/WAVE4-sim.md).
func TestTruncatedSpoolSegment(t *testing.T) {
	t.Parallel()
	ms := newMesh(t, "a", "b")
	a, b := ms.m["a"], ms.m["b"]
	s := b.sink("s1")
	a.knows(s.id, 15*time.Second)
	b.signal(syscall.SIGTERM)
	var sent []sendResult
	for i := 1; i <= 30; i++ {
		r := a.send(s.id, i, 200)
		if !r.acked() {
			t.Fatalf("send %d: %+v", i, r)
		}
		sent = append(sent, r)
	}
	a.signal(syscall.SIGKILL)
	logs := spoolLogs(t, a)
	if len(logs) == 0 {
		t.Fatal("no spool log segment")
	}
	last := logs[len(logs)-1]
	fi, err := os.Stat(last)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(last, fi.Size()/2); err != nil {
		t.Fatal(err)
	}
	a.start()
	b.start()
	a.knows(s.id, 15*time.Second)
	// settle: what survived is delivered within a few seconds of the link
	var got []string
	waitUntil(10*time.Second, func() bool {
		prev := len(got)
		got = s.received()
		return len(got) > 0 && len(got) == prev
	})
	for i, tok := range got {
		if tok != sent[i].token {
			t.Fatalf("delivered %v: not the prefix of what was sent", got)
		}
	}
	if len(got) == 0 || len(got) == len(sent) {
		t.Fatalf("delivered %d of %d: the cut should keep a non-empty prefix and lose the rest", len(got), len(sent))
	}
	r := a.send(s.id, 31, 0)
	if !r.acked() {
		t.Fatalf("send after recovery: %+v", r)
	}
	tok := r.token
	if !waitUntil(10*time.Second, func() bool { return strings.Contains(strings.Join(s.received(), " "), tok) }) {
		t.Fatal("a send after recovery was not delivered")
	}
	t.Logf("segment cut to %d of %d bytes: daemon started, %d of 30 delivered as an ordered prefix, %d lost after the cut, new sends work",
		fi.Size()/2, fi.Size(), len(got), len(sent)-len(got))
}
