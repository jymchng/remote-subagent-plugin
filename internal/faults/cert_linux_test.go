//go:build linux

package faults

import (
	"strings"
	"syscall"
	"testing"
	"time"
)

// The founder revokes c while c's session is known everywhere. Documented behaviour (P04-R7/R8):
// a and b close their links to c within seconds and refuse it after a restart; c's sessions stay
// listed as orphaned, and a message for them is refused (unreachable, never acknowledged); a and b
// keep working with each other.
func TestRevokedCertificate(t *testing.T) {
	t.Parallel()
	ms := newMesh(t, "a", "b", "c")
	a, b, c := ms.m["a"], ms.m["b"], ms.m["c"]
	s := c.sink("s1")
	sb := b.sink("sb")
	a.knows(s.id, 15*time.Second)
	a.knows(sb.id, 15*time.Second)
	if r := a.send(s.id, 1, 0); !r.acked() {
		t.Fatalf("send before revoking: %+v", r)
	}
	a.must("mesh", "revoke", "c", "--yes")
	ms.waitLink("a", "c", "down", 10*time.Second)
	ms.waitLink("b", "c", "down", 10*time.Second)
	r := a.send(s.id, 2, 0)
	if r.acked() || r.result != "unreachable" {
		t.Fatalf("send to a revoked machine's session: %+v, want unreachable and not acknowledged", r)
	}
	c.signal(syscall.SIGTERM)
	c.start()
	time.Sleep(3 * time.Second) // c redials a and b with its revoked certificate
	if l := ms.link("a", "c"); l == "up" {
		t.Fatal("a took a link from the revoked c after its restart")
	}
	if l := ms.link("b", "c"); l == "up" {
		t.Fatal("b took a link from the revoked c after its restart")
	}
	var sent []sendResult
	for i := 10; i <= 14; i++ {
		sent = append(sent, a.send(sb.id, i, 0))
	}
	checkDelivery(t, sb, sent, 15*time.Second)
	if got := s.received(); len(got) != 1 || got[0] != "m-00001" {
		t.Fatalf("c's session got %v, want only the message sent before the revocation", got)
	}
	t.Log("revoked c: links closed on a and b, refused after restart, sends refused, a and b unaffected")
}

// Expired machine certificates. The mesh was founded 100 days ago (the founder's certificate
// expired 10 days ago) and b's certificate expired 5 days ago. Documented behaviour: the founder,
// which holds the CA key, renews its own certificate at start; b cannot link (its peers refuse an
// expired certificate, and it cannot renew without a link), and says so: health FAILING with
// certificate=expired and a critical cert_expired alert. It comes back by rejoining: the founder
// revokes the old certificate and mints a token with --replace, and b runs `mesh join --replace`.
func TestExpiredCertificate(t *testing.T) {
	t.Parallel()
	ms := emptyMesh(t)
	a, b := ms.add("a"), ms.add("b")
	foundIn(t, a, time.Now().Add(-100*24*time.Hour))
	joinIn(t, a, b)
	expireCert(t, a, b, time.Now().Add(-95*24*time.Hour))
	a.start()
	b.start()
	s := b.sink("s1")

	if o := a.must("status"); !strings.Contains(o, "certificate=ok") {
		t.Fatalf("the founder did not renew its expired certificate:\n%s", o)
	}
	o := b.must("status")
	if !strings.Contains(o, "certificate=expired") || !strings.Contains(o, "cert_expired") {
		t.Fatalf("b does not report its expired certificate:\n%s", o)
	}
	time.Sleep(3 * time.Second) // b keeps dialling a
	if l := ms.link("b", "a"); l == "up" {
		t.Fatal("a accepted a link from b's expired certificate")
	}

	a.must("mesh", "revoke", "b", "--yes")
	tok := strings.TrimSpace(a.must("mesh", "token", "--host", a.listen, "--replace", "b"))
	b.signal(syscall.SIGTERM)
	b.must("mesh", "join", tok, "--name", "b", "--listen", b.listen, "--replace")
	b.start()
	ms.waitLink("a", "b", "up", 20*time.Second)
	if o := b.must("status"); !strings.Contains(o, "certificate=ok") {
		t.Fatalf("b after rejoining:\n%s", o)
	}
	a.knows(s.id, 15*time.Second)
	r := a.send(s.id, 1, 0)
	if !r.acked() {
		t.Fatalf("send after rejoining: %+v", r)
	}
	checkDelivery(t, s, []sendResult{r}, 15*time.Second)
	t.Log("founder self-renewed; b reported cert_expired and stayed unlinked; after revoke + token --replace + join --replace it linked and received")
}
