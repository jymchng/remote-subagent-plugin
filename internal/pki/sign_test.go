package pki

import (
	"crypto/ecdsa"
	"crypto/rand"
	"errors"
	"testing"
)

func joinedIdentity(t *testing.T, m *Mesh, c *clock, name string) *Identity {
	t.Helper()
	tokStr, err := m.NewToken(0, 1, []string{"127.0.0.1:1"})
	if err != nil {
		tokStr, err = m.NewToken(3600e9, 1, []string{"127.0.0.1:1"})
		if err != nil {
			t.Fatal(err)
		}
	}
	tok, err := ParseToken(tokStr)
	if err != nil {
		t.Fatal(err)
	}
	id, err := Join(tok, name, func(r JoinRequest) (JoinResponse, error) { return m.HandleJoin(r) })
	if err != nil {
		t.Fatal(err)
	}
	id.Now = c.now
	return id
}

func TestSignedFrameVerifies(t *testing.T) {
	m, c := newMesh(t, "alpha")
	beta := joinedIdentity(t, m, c, "beta")
	payload := []byte(`{"machine":"beta","seq":7}`)
	sig, cert, err := beta.SignFrame(payload)
	if err != nil {
		t.Fatal(err)
	}
	// a third machine verifies it, never having talked to beta
	if err := m.Self.VerifyFrame("beta", payload, sig, cert); err != nil {
		t.Fatalf("good frame refused: %v", err)
	}
}

func TestTamperedFrameRefused(t *testing.T) {
	m, c := newMesh(t, "alpha")
	beta := joinedIdentity(t, m, c, "beta")
	sig, cert, _ := beta.SignFrame([]byte(`{"entities":[1]}`))
	if err := m.Self.VerifyFrame("beta", []byte(`{"entities":[1,2]}`), sig, cert); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("a relay that altered the frame got through: %v", err)
	}
}

// A member cannot speak for another machine: its own valid certificate names the wrong machine.
func TestWrongMachineCertRefused(t *testing.T) {
	m, c := newMesh(t, "alpha")
	beta := joinedIdentity(t, m, c, "beta")
	gamma := joinedIdentity(t, m, c, "gamma")
	payload := []byte(`{"machine":"beta"}`)
	sig, cert, _ := gamma.SignFrame(payload) // gamma signs a frame that claims to be beta's
	if err := m.Self.VerifyFrame("beta", payload, sig, cert); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("gamma spoke for beta: %v", err)
	}
	_ = beta
}

func TestForeignCAFrameRefused(t *testing.T) {
	m, c := newMesh(t, "alpha")
	other, oc := newMesh(t, "alpha")
	evil := joinedIdentity(t, other, oc, "beta") // a "beta" of a different mesh
	payload := []byte(`x`)
	sig, cert, _ := evil.SignFrame(payload)
	if err := m.Self.VerifyFrame("beta", payload, sig, cert); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("a frame from another mesh got through: %v", err)
	}
	_ = c
}

func TestRevokedMachineAndSerialFramesRefused(t *testing.T) {
	m, c := newMesh(t, "alpha")
	beta := joinedIdentity(t, m, c, "beta")
	payload := []byte(`p`)
	sig, cert, _ := beta.SignFrame(payload)
	if _, err := m.Revoke("beta"); err != nil {
		t.Fatal(err)
	}
	if err := m.Self.VerifyFrame("beta", payload, sig, cert); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("a revoked machine's frame got through: %v", err)
	}
	// the name is re-joined with --replace; the OLD certificate must stay refused (by serial)
	if _, err := m.Replace("beta"); err != nil {
		t.Fatal(err)
	}
	if err := m.Self.VerifyFrame("beta", payload, sig, cert); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("the old certificate's frame got through after the name was freed: %v", err)
	}
}

func TestUnsignedFrameRefused(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	if err := m.Self.VerifyFrame("beta", []byte("p"), nil, nil); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("%v", err)
	}
}

// A malicious member signs the digest that NAMES beta with its own key and its own certificate:
// only the certificate-name check stops it (the digest alone would verify).
func TestMemberForgingAnotherMachinesDigestRefused(t *testing.T) {
	m, c := newMesh(t, "alpha")
	_ = joinedIdentity(t, m, c, "beta")
	gamma := joinedIdentity(t, m, c, "gamma")
	payload := []byte(`{"machine":"beta","entities":["evil"]}`)
	d := frameDigest(gamma.MeshID, "beta", payload)
	sig, err := ecdsa.SignASN1(rand.Reader, gamma.key, d[:])
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Self.VerifyFrame("beta", payload, sig, gamma.cert().Raw); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("gamma forged a frame for beta: %v", err)
	}
}
