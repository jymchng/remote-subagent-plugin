package pki

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The link between a sponsor and its guest: the guest takes only the member it works for, the sponsor only the one
// certificate it pinned.
func TestGuestTLS(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	beta := joinIdentity(t, m, "beta")
	dir := t.TempDir()
	guest, err := NewGuest(dir, m.Self.MeshID, "box", m.Self.CACert())
	if err != nil {
		t.Fatal(err)
	}
	pin := guest.Fingerprint()

	// the identity is the same after a restart, and only its owner can read the key
	again, err := LoadGuest(dir, m.Self.MeshID, "box")
	if err != nil || again.Fingerprint() != pin || again.Machine != "box" {
		t.Errorf("loaded again: %v", err)
	}
	if st, err := os.Stat(filepath.Join(pkiDir(dir), "guest.key")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("guest.key: %v %v", st, err)
	}

	works := func(sponsor string, from *Identity, guestName, pin string) error {
		_, _, err := tryPair(guest, from, "", guest.GuestServerTLS(func() string { return sponsor }), from.GuestClientTLS(guestName, pin))
		return err
	}
	if err := works("alpha", m.Self, "box", pin); err != nil {
		t.Errorf("the sponsor: %v", err)
	}
	if err := works("beta", beta, "box", pin); err != nil {
		t.Errorf("another member, after a takeover: %v", err)
	}
	other, err := NewGuest(t.TempDir(), m.Self.MeshID, "box", m.Self.CACert())
	if err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"a member that is not the sponsor":     works("alpha", beta, "box", pin),
		"a guest without a sponsor":            works("", m.Self, "box", pin),
		"another certificate of the same name": works("alpha", m.Self, "box", other.Fingerprint()),
		"a guest of another name":              works("alpha", m.Self, "box2", pin),
		"no pin":                               works("alpha", m.Self, "box", ""),
	} {
		if err == nil {
			t.Errorf("%s: the handshake succeeded", name)
		}
	}
	// a guest is no member: the mesh does not take its certificate
	if _, _, err := tryPair(m.Self, guest, "", m.Self.ServerTLS(), guest.ClientTLS("alpha")); err == nil {
		t.Error("a guest entered the mesh with its own certificate")
	}

	// the sponsor is revoked: its certificate is still valid, the guest refuses it
	l, err := m.Revoke("beta")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guest.StoreRevocations(l); err != nil {
		t.Fatal(err)
	}
	if err := works("beta", beta, "box", pin); err == nil {
		t.Error("a revoked sponsor still reaches the guest")
	}
}

func TestGuestTrouble(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	ca := m.Self.CACert()
	if _, err := NewGuest(t.TempDir(), m.Self.MeshID, "../x", ca); !errors.Is(err, ErrBadMachine) {
		t.Errorf("a bad name: %v", err)
	}
	if _, err := NewGuest(t.TempDir(), m.Self.MeshID, "box", []byte("junk")); err == nil {
		t.Error("a bad CA certificate is accepted")
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewGuest(file, m.Self.MeshID, "box", ca); err == nil {
		t.Error("a file as directory is accepted")
	}
	dir := t.TempDir()
	if _, err := LoadGuest(dir, m.Self.MeshID, "box"); err == nil {
		t.Error("a guest that was never made loads")
	}
	if _, err := NewGuest(dir, m.Self.MeshID, "box", ca); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadGuest(dir, m.Self.MeshID, "box2"); err == nil || !strings.Contains(err.Error(), "another mesh or machine") {
		t.Errorf("under another name: %v", err)
	}
	if _, err := LoadGuest(dir, "another", "box"); err == nil {
		t.Error("in another mesh it loads too")
	}
	for _, name := range []string{"guest.crt", "ca.crt"} {
		p := filepath.Join(pkiDir(dir), name)
		b, _ := os.ReadFile(p)
		_ = os.WriteFile(p, []byte("junk"), 0o600)
		if _, err := LoadGuest(dir, m.Self.MeshID, "box"); err == nil {
			t.Errorf("a broken %s loads", name)
		}
		_ = os.WriteFile(p, b, 0o600)
	}
}
