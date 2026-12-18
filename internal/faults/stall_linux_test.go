//go:build linux

package faults

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// SIGSTOP of the receiving daemon for 4 s mid-burst. Documented behaviour: the sender does not
// hang on it: every send is acknowledged within the deliver wait (it is queued once the stalled
// peer does not answer); after SIGCONT the backlog is delivered in order and nothing is lost.
func TestStalledReceiver(t *testing.T) {
	t.Parallel()
	ms := newMesh(t, "a", "b")
	a, b := ms.m["a"], ms.m["b"]
	s := b.sink("s1")
	a.knows(s.id, 15*time.Second)
	var sent []sendResult
	var slowest time.Duration
	var resumed time.Time
	for i := 1; i <= 40; i++ {
		if i == 11 {
			b.signal(syscall.SIGSTOP)
			go func() { time.Sleep(4 * time.Second); _ = b.cmd.Process.Signal(syscall.SIGCONT) }()
			resumed = time.Now().Add(4 * time.Second)
		}
		r := a.send(s.id, i, 0)
		sent = append(sent, r)
		if !r.acked() {
			t.Fatalf("send %d not acknowledged: %+v", i, r)
		}
		slowest = max(slowest, r.took)
	}
	if slowest > 12*time.Second {
		t.Fatalf("a send took %v while the receiver was stalled", slowest)
	}
	dups := checkDelivery(t, s, sent, 30*time.Second)
	t.Logf("40 acknowledged (slowest send %v), all delivered in order %v after SIGCONT, %d duplicates",
		slowest.Round(time.Millisecond), time.Since(resumed).Round(100*time.Millisecond), dups)
}

// A session that does not read its socket for 6 s, sent 64 KiB lines. Documented behaviour: a
// slow receiver holds up only its own messages. Another session on the same machine keeps getting
// its messages at once, and the slow one gets all of its messages, in order, once it reads.
func TestSlowReadingReceiver(t *testing.T) {
	t.Parallel()
	ms := newMesh(t, "a", "b")
	a, b := ms.m["a"], ms.m["b"]
	slow := b.sink("slow", "-pause", "6s")
	fast := b.sink("fast")
	a.knows(slow.id, 15*time.Second)
	a.knows(fast.id, 15*time.Second)
	var sentSlow, sentFast []sendResult
	start := time.Now()
	for i := 1; i <= 20; i++ {
		sentSlow = append(sentSlow, a.send(slow.id, i, 64<<10))
		r := a.send(fast.id, 100+i, 0)
		sentFast = append(sentFast, r)
		if !r.acked() {
			t.Fatalf("send to the fast session %d: %+v", i, r)
		}
		tok := r.token
		if !waitUntil(3*time.Second, func() bool { return strings.Contains(strings.Join(fast.received(), " "), tok) }) {
			t.Fatalf("the fast session did not get %s within 3 s while the slow one was not reading", tok)
		}
	}
	fastDone := time.Since(start)
	for i, r := range sentSlow {
		if !r.acked() {
			t.Fatalf("send to the slow session %d not acknowledged: %+v", i+1, r)
		}
	}
	dups := checkDelivery(t, slow, sentSlow, 60*time.Second)
	t.Logf("fast session served throughout (%v for 20 rounds); slow session got 20 x 64 KiB in order once it read, %d duplicates",
		fastDone.Round(100*time.Millisecond), dups)
}

// A full disk on the sender, made with RSAP_SPOOL_MIN_FREE above the free space (the spool's own
// guard, as it trips on a real full disk). Documented behaviour: a message for another machine
// is refused with queue_full and a non-zero exit, so it is never acknowledged; what was queued
// before is kept and delivered; a message to a session on the same machine still goes through
// (it does not use the spool); after the disk is freed, sends are accepted again.
func TestDiskFull(t *testing.T) {
	t.Parallel()
	ms := newMesh(t, "a", "b")
	a, b := ms.m["a"], ms.m["b"]
	s := b.sink("s1")
	local := a.sink("local")
	a.knows(s.id, 15*time.Second)
	a.knows(local.id, 15*time.Second)
	b.signal(syscall.SIGTERM)
	var sent []sendResult
	for i := 1; i <= 10; i++ {
		sent = append(sent, a.send(s.id, i, 0)) // queued while b is down
	}
	a.signal(syscall.SIGTERM)
	a.extra = []string{fmt.Sprintf("RSAP_SPOOL_MIN_FREE=%d", uint64(1)<<62)}
	a.start()
	// The restarted sender knows remote sessions again once their machine is back (P07-R8 keeps
	// only its own); its spool still holds the 10, and a full disk does not stop it reading them.
	b.start()
	a.knows(s.id, 15*time.Second)
	checkDelivery(t, s, sent, 30*time.Second)
	for i := 11; i <= 15; i++ {
		r := a.send(s.id, i, 0)
		if r.acked() || r.code == 0 {
			t.Fatalf("send %d on a full disk was acknowledged: %+v", i, r)
		}
		if r.result != "queue_full" {
			t.Fatalf("send %d on a full disk: result %q, want queue_full", i, r.result)
		}
	}
	if r := a.send(local.id, 200, 0); !r.acked() {
		t.Fatalf("a local send on a full disk: %+v", r)
	}
	time.Sleep(time.Second)
	for _, tok := range s.received() {
		if tok >= "m-00011" && tok <= "m-00015" {
			t.Fatalf("refused message %s was delivered", tok)
		}
	}
	a.signal(syscall.SIGTERM)
	a.extra = nil
	a.start()
	a.knows(s.id, 15*time.Second)
	if r := a.send(s.id, 16, 0); !r.acked() {
		t.Fatalf("send after the disk was freed: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(a.home(), "spool")); err != nil {
		t.Fatal(err)
	}
	t.Log("full disk: 5 sends refused with queue_full, 10 queued before it delivered, local send unaffected, sends accepted after")
}
