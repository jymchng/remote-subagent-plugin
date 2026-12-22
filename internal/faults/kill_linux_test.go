//go:build linux

package faults

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// SIGKILL of the RECEIVING daemon mid-burst. Documented behaviour: sends keep being acknowledged
// ("queued" in the sender's spool) while the receiver is gone; when it comes back every
// acknowledged message is delivered, in order.
func TestKillReceiverMidBurst(t *testing.T) {
	t.Parallel()
	ms := newMesh(t, "a", "b")
	a, b := ms.m["a"], ms.m["b"]
	s := b.sink("s1")
	a.knows(s.id, 15*time.Second)
	var sent []sendResult
	for i := 1; i <= 60; i++ {
		if i == 21 {
			b.signal(syscall.SIGKILL)
		}
		if i == 41 {
			b.start()
		}
		r := a.send(s.id, i, 0)
		sent = append(sent, r)
		if !r.acked() {
			t.Fatalf("send %d not acknowledged: %+v", i, r)
		}
	}
	dups := checkDelivery(t, s, sent, 30*time.Second)
	t.Logf("60 acknowledged, all delivered in order, %d duplicates", dups)
}

// The same with a receiver that comes back knowing nothing: killed before it saved its registry, and
// with a slow `claude agents`, so its link is up well before it has found its session. The queued
// messages wait for that; they used to be dropped as "unknown destination".
func TestKilledReceiverFindsItsSessionsAfterTheLink(t *testing.T) {
	t.Parallel()
	ms := newMesh(t, "a", "b")
	a, b := ms.m["a"], ms.m["b"]
	s := b.sink("s1")
	a.knows(s.id, 15*time.Second)
	b.signal(syscall.SIGKILL)
	var sent []sendResult
	for i := 1; i <= 20; i++ {
		r := a.send(s.id, i, 0)
		sent = append(sent, r)
		if !r.acked() {
			t.Fatalf("send %d not acknowledged: %+v", i, r)
		}
	}
	if err := os.Remove(filepath.Join(b.home(), "registry.db")); err != nil {
		t.Fatal(err)
	}
	b.extra = append(b.extra, "FAKE_AGENTS_DELAY_MS=2000")
	b.start()
	ms.waitLink("a", "b", "up", 10*time.Second)
	for i := 21; i <= 30; i++ { // b has announced nothing yet, so a still knows the session
		r := a.send(s.id, i, 0)
		sent = append(sent, r)
		if !r.acked() {
			t.Fatalf("send %d not acknowledged: %+v", i, r)
		}
	}
	checkDelivery(t, s, sent, 30*time.Second)
}

// The same with paced delivery (PRD-23): a message is acknowledged to the origin only once it has been written, so
// those that were waiting in the receiver's inbox when it was killed are still in the origin's spool.
func TestKillReceiverWithAPacedInbox(t *testing.T) {
	t.Parallel()
	ms := newMesh(t, "a", "b")
	a, b := ms.m["a"], ms.m["b"]
	b.signal(syscall.SIGTERM)
	b.extra = append(b.extra, "RSAP_DELIVERY_INTERVAL=1500ms")
	b.start()
	s := b.sink("s1")
	a.knows(s.id, 15*time.Second)
	var sent []sendResult
	for i := 1; i <= 40; i++ {
		if i == 21 { // the first is written, most of the others wait for the slot
			b.signal(syscall.SIGKILL)
		}
		if i == 31 {
			b.start()
		}
		r := a.send(s.id, i, 0)
		sent = append(sent, r)
		if !r.acked() {
			t.Fatalf("send %d not acknowledged: %+v", i, r)
		}
	}
	checkDelivery(t, s, sent, 30*time.Second)
}

// SIGKILL of the SENDING daemon while its spool holds messages for a machine that is down.
// Documented behaviour: what was acknowledged was persisted first, so after the restart the
// sender delivers all of it once the receiver is back.
func TestKillSenderWithAFullSpool(t *testing.T) {
	t.Parallel()
	ms := newMesh(t, "a", "b")
	a, b := ms.m["a"], ms.m["b"]
	s := b.sink("s1")
	a.knows(s.id, 15*time.Second)
	b.signal(syscall.SIGTERM)
	var sent []sendResult
	for i := 1; i <= 40; i++ {
		r := a.send(s.id, i, 0)
		sent = append(sent, r)
		if !r.acked() {
			t.Fatalf("send %d not acknowledged: %+v", i, r)
		}
	}
	a.signal(syscall.SIGKILL)
	b.start()
	a.start()
	dups := checkDelivery(t, s, sent, 30*time.Second)
	t.Logf("40 queued, sender killed, all delivered in order after restart, %d duplicates", dups)
}
