package pki

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const day = 24 * time.Hour

func renew(t *testing.T, m *Mesh, id *Identity) error {
	t.Helper()
	req, err := id.RenewRequest()
	if err != nil {
		t.Fatal(err)
	}
	resp, err := m.HandleRenew(req)
	if err != nil {
		return err
	}
	return id.InstallRenewed(resp)
}

// A year passes. Both machines renew whenever it is due, and TLS configurations made on day 0 must
// keep working: they have to present the renewed certificates, because the first ones expire on day 90.
func TestRenewalKeepsTheMeshAliveForAYear(t *testing.T) {
	m, c := newMesh(t, "alpha")
	b := joinedIdentity(t, m, c, "beta")
	dir := t.TempDir()
	if err := b.Save(dir); err != nil {
		t.Fatal(err)
	}
	srv, cli := m.Self.ServerTLS(), b.ClientTLS("alpha")
	renewals := 0
	for d := 0; d <= 365; d++ {
		c.t = t0.Add(time.Duration(d) * day)
		if m.Self.RenewalDue() {
			if err := m.RenewSelf(); err != nil {
				t.Fatalf("day %d: founder: %v", d, err)
			}
		}
		if b.RenewalDue() {
			if err := renew(t, m, b); err != nil {
				t.Fatalf("day %d: beta: %v", d, err)
			}
			renewals++
		}
		if d%30 == 5 {
			if _, _, err := tryPair(m.Self, b, "", srv, cli); err != nil {
				t.Fatalf("day %d: link: %v", d, err)
			}
		}
	}
	if renewals < 5 || renewals > 7 {
		t.Fatalf("%d renewals in a year, want about 6", renewals)
	}
	again, err := Load(dir) // what a restarted daemon reads
	if err != nil {
		t.Fatal(err)
	}
	if again.Serial().Cmp(b.Serial()) != 0 {
		t.Fatal("the renewed certificate was not stored")
	}
}

func TestRenewalRefusals(t *testing.T) {
	m, c := newMesh(t, "alpha")
	b := joinedIdentity(t, m, c, "beta")
	if err := renew(t, m, b); !errors.Is(err, ErrRenewRejected) {
		t.Fatalf("not due yet: %v", err)
	}
	thief := joinedIdentity(t, m, c, "thief")
	c.t = t0.Add(91 * day)
	if err := renew(t, m, b); !errors.Is(err, ErrRenewRejected) {
		t.Fatalf("expired: %v", err)
	}
	c.t = t0.Add(61 * day)
	stranger, sc := newMesh(t, "gamma")
	sc.t = c.t
	if err := renew(t, m, stranger.Self); !errors.Is(err, ErrRenewRejected) {
		t.Fatalf("another mesh: %v", err)
	}
	// beta's certificate (public) with a CSR signed by somebody else's key
	forged := &Identity{MeshID: b.MeshID, Machine: "beta", key: thief.key, leaf: newLeaf(b.cert()), ca: b.ca, Now: b.Now}
	if err := renew(t, m, forged); !errors.Is(err, ErrRenewRejected) {
		t.Fatalf("key theft: %v", err)
	}
	if _, err := m.HandleRenew([]byte("{")); !errors.Is(err, ErrRenewRejected) {
		t.Fatalf("junk: %v", err)
	}
	if _, err := m.Revoke("beta"); err != nil {
		t.Fatal(err)
	}
	if err := renew(t, m, b); !errors.Is(err, ErrRenewRejected) {
		t.Fatalf("revoked: %v", err)
	}
}

// After a renewal the previous certificate is valid for another month. Revoking the machine and
// letting its name back in must leave BOTH certificates dead.
func TestRevokeListsEveryCertificateStillValid(t *testing.T) {
	m, c := newMesh(t, "alpha")
	b := joinedIdentity(t, m, c, "beta")
	if err := os.Remove(m.issuedPath()); err != nil { // as if beta had joined under 2.0.0, which kept no record
		t.Fatal(err)
	}
	old := &Identity{MeshID: b.MeshID, Machine: "beta", key: b.key, leaf: newLeaf(b.cert()), ca: b.ca, Now: b.Now}
	c.t = t0.Add(61 * day)
	if err := renew(t, m, b); err != nil {
		t.Fatal(err)
	}
	if err := m.RenewSelf(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := tryPair(m.Self, old, "", m.Self.ServerTLS(), old.ClientTLS("alpha")); err != nil {
		t.Fatalf("test setup: the old certificate should still work: %v", err)
	}
	if _, err := m.Revoke("beta"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Unrevoke("beta"); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]*Identity{"old": old, "renewed": b} {
		if _, _, err := tryPair(m.Self, id, "", m.Self.ServerTLS(), id.ClientTLS("alpha")); err == nil {
			t.Fatalf("the %s certificate still links after revoke", name)
		}
	}
}

func TestInstallRefusesAWrongCertificate(t *testing.T) {
	m, c := newMesh(t, "alpha")
	b, g := joinedIdentity(t, m, c, "beta"), joinedIdentity(t, m, c, "gamma")
	before := b.Serial()
	if err := b.install(b.cert().Raw); err == nil {
		t.Fatal("installed a certificate that lasts no longer")
	}
	c.t = t0.Add(61 * day)
	if err := renew(t, m, g); err != nil {
		t.Fatal(err)
	}
	if err := b.install(g.cert().Raw); err == nil {
		t.Fatal("installed another machine's certificate")
	}
	if b.Serial().Cmp(before) != 0 {
		t.Fatal("a refused certificate replaced the current one")
	}
}

// issued.json of a mesh made before renewal existed holds one serial per machine, as a string.
func TestIssuedFileFromBeforeRenewal(t *testing.T) {
	m, c := newMesh(t, "alpha")
	if err := writeFileAtomic(filepath.Join(pkiDir(m.dir), "issued.json"), []byte(`{"beta":"abc1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// beta holds a live certificate (abc1), so its name is in use: a renewal records the new serial
	// next to the old one. (A second join as beta is refused: TestJoinRefusesANameInUse.)
	_ = c
	m.mu.Lock()
	err := m.recordIssued("beta", "def2")
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	got := m.issuedSerials("beta")
	if len(got) != 2 || got[0] != "abc1" || got[1] != "def2" {
		t.Fatalf("serials %v", got)
	}
}
