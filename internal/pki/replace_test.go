package pki

import (
	"crypto/tls"
	"errors"
	"net"
	"testing"
	"time"
)

func joinIdentity(t *testing.T, m *Mesh, name string) *Identity {
	t.Helper()
	tokStr, err := m.NewToken(time.Hour, 1, []string{"127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := ParseToken(tokStr)
	id, err := Join(tok, name, func(r JoinRequest) (JoinResponse, error) { return m.HandleJoin(r) })
	if err != nil {
		t.Fatalf("join %s: %v", name, err)
	}
	id.Now, id.dir = m.Now, t.TempDir()
	return id
}

// dials server (an identity) from client (an identity) and reports the handshake error, if any.
func handshake(t *testing.T, server, client *Identity) error {
	t.Helper()
	l, err := tls.Listen("tcp", "127.0.0.1:0", server.ServerTLS())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		tc := c.(*tls.Conn)
		err = tc.Handshake()
		if err == nil {
			_, _ = tc.Write([]byte{1})
		}
		done <- err
	}()
	c, err := tls.Dial("tcp", l.Addr().String(), client.ClientTLS(""))
	if err == nil {
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, err = c.Read(make([]byte, 1))
	}
	if serr := <-done; serr != nil {
		return serr
	}
	return err
}

// P04-R8: revoke, then replace. The name joins again with a NEW certificate; the OLD certificate
// stays rejected because its serial is on the signed list (P04-R7).
func TestReplaceRejoinsNameButOldCertificateStaysRevoked(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	old := joinIdentity(t, m, "beta")
	if err := handshake(t, m.Self, old); err != nil {
		t.Fatalf("a good certificate must connect: %v", err)
	}
	l, err := m.Revoke("beta")
	if err != nil {
		t.Fatal(err)
	}
	if !l.HasSerial(SerialHex(old.Serial())) {
		t.Fatalf("revoke must list the certificate serial: %+v", l)
	}
	if err := joinAs(t, m, "beta"); !errors.Is(err, ErrJoinRejected) {
		t.Fatalf("a revoked name must not join without --replace: %v", err)
	}
	if _, err := m.Replace("beta"); err != nil {
		t.Fatal(err)
	}
	fresh := joinIdentity(t, m, "beta")
	if fresh.Serial().Cmp(old.Serial()) == 0 {
		t.Fatal("a replaced machine must get a new certificate")
	}
	if err := handshake(t, m.Self, fresh); err != nil {
		t.Fatalf("the new certificate must connect: %v", err)
	}
	// the founder's stored list is what the handshake consults
	if err := handshake(t, m.Self, old); err == nil {
		t.Fatal("the OLD certificate connected after the name was replaced")
	}
}

func TestReplaceRefusesAMachineThatWasNotRevoked(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	joinIdentity(t, m, "beta")
	if _, err := m.Replace("beta"); err == nil {
		t.Fatal("--replace must not take over the name of a live machine")
	}
}

func TestListWithSerialsIsSignedOverTheSerials(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	joinIdentity(t, m, "beta")
	l, _ := m.Revoke("beta")
	forged := l
	forged.Serials = nil
	forged.Sig = l.Sig
	if err := m.Self.VerifyRevocations(forged); err == nil {
		t.Fatal("dropping a serial must break the signature")
	}
	_ = net.IPv4zero
}
