//go:build linux

package faults

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/pki"
)

// Corrupt frames on a connection that passed mTLS as a real member (b's own certificate):
// a length over the 16 MiB limit, a kind length that runs past the end of the frame, and random
// bytes. Documented behaviour: the receiving daemon closes that connection (ErrFrameTooLarge,
// ErrBadFrame) and nothing else: it keeps running, its real link to b stays up, and messages
// sent before, during and after are all delivered in order.
func TestCorruptFrames(t *testing.T) {
	t.Parallel()
	ms := newMesh(t, "a", "b")
	a, b := ms.m["a"], ms.m["b"]
	s := b.sink("s1")
	a.knows(s.id, 15*time.Second)
	id, err := pki.Load(b.home())
	if err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 4)
	binary.BigEndian.PutUint32(big, 64<<20)
	short := []byte{0, 0, 0, 12, 1, 1, 0, 0, 0, 0, 0, 0, 0, 1, 200, 'x'} // kind length 200, 1 byte left
	noise := make([]byte, 4096)
	_, _ = rand.Read(noise)
	payloads := map[string][]byte{"oversize length": big, "kind past the end": short, "random bytes": noise}

	var sent []sendResult
	n := 0
	send := func(k int) {
		for i := 0; i < k; i++ {
			n++
			r := a.send(s.id, n, 0)
			if !r.acked() {
				t.Fatalf("send %d: %+v", n, r)
			}
			sent = append(sent, r)
		}
	}
	send(5)
	for name, p := range payloads {
		raw, err := net.DialTimeout("tcp", a.listen, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c := tls.Client(raw, id.ClientTLS("a"))
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if err := c.Handshake(); err != nil {
			t.Fatalf("%s: mTLS as b failed: %v", name, err)
		}
		_, _ = c.Write(p)
		buf := make([]byte, 1)
		for {
			if _, err := c.Read(buf); err != nil { // the daemon closes the connection
				break
			}
		}
		c.Close()
		send(5)
	}
	if !a.running() {
		t.Fatal("the daemon exited after corrupt frames")
	}
	if l := ms.link("a", "b"); l != "up" {
		t.Fatalf("a's link to b is %q after corrupt frames", l)
	}
	dups := checkDelivery(t, s, sent, 20*time.Second)
	t.Logf("3 corrupt connections closed; daemon up, link up, %d messages delivered in order, %d duplicates", len(sent), dups)
}
