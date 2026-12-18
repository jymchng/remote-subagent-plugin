package pki

import (
	"errors"
	"testing"
	"time"
)

func joinAs(t *testing.T, m *Mesh, name string) error {
	t.Helper()
	tokStr, err := m.NewToken(time.Hour, 1, []string{"127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := ParseToken(tokStr)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Join(tok, name, func(r JoinRequest) (JoinResponse, error) { return m.HandleJoin(r) })
	return err
}

func TestRevokedNameCannotRejoinUntilUnrevoked(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	if err := joinAs(t, m, "beta"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Revoke("beta"); err != nil {
		t.Fatal(err)
	}
	if err := joinAs(t, m, "beta"); !errors.Is(err, ErrJoinRejected) {
		t.Fatalf("revoked name joined: %v", err)
	}
	if err := joinAs(t, m, "gamma"); err != nil {
		t.Fatalf("an unrelated name must still join: %v", err)
	}
	if _, err := m.Unrevoke("beta"); err != nil {
		t.Fatal(err)
	}
	if err := joinAs(t, m, "beta"); err != nil {
		t.Fatalf("unrevoked name must join again: %v", err)
	}
}

func TestRevocationListIsSignedAndOnlyGrowsInVersion(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	l, err := m.Revoke("beta")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Self.VerifyRevocations(l); err != nil {
		t.Fatal(err)
	}
	forged := l
	forged.Machines = []string{"beta", "alpha"} // a member adds the founder
	if err := m.Self.VerifyRevocations(forged); !errors.Is(err, ErrBadRevocation) {
		t.Fatalf("forged list verified: %v", err)
	}
	if ok, err := m.Self.StoreRevocations(forged); ok || err == nil {
		t.Fatal("forged list stored")
	}
	l2, _ := m.Unrevoke("beta")
	if l2.Version <= l.Version {
		t.Fatalf("version %d not above %d", l2.Version, l.Version)
	}
	if ok, _ := m.Self.StoreRevocations(l); ok { // replaying the older list must not undo the unrevoke
		t.Fatal("stale list replaced a newer one")
	}
	if m.Self.LoadRevocations().Has("beta") {
		t.Fatal("replay re-revoked beta")
	}
	if _, err := m.Revoke("alpha"); err == nil {
		t.Fatal("the founder revoked itself")
	}
}
