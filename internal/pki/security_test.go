package pki

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
)

// Threat review S-1: a token holder must not obtain a certificate that names an existing member.
// Before the fix HandleJoin checked only the revocation list, so `--name alpha` (the founder) or
// the name of any live machine got a valid certificate for that machine.
func TestJoinRefusesANameInUse(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	if err := joinAs(t, m, "beta"); err != nil {
		t.Fatal(err)
	}
	tok := tokenFor(t, m, time.Hour, 1)
	send := func(name string) error {
		_, err := Join(tok, name, func(r JoinRequest) (JoinResponse, error) { return m.HandleJoin(r) })
		return err
	}
	if err := send("beta"); !errors.Is(err, ErrJoinRejected) {
		t.Fatalf("a second machine joined as live member beta: %v", err)
	}
	if err := send("alpha"); !errors.Is(err, ErrJoinRejected) {
		t.Fatalf("a machine joined under the founder's name: %v", err)
	}
	// the refusals did not spend the single use
	if err := send("gamma"); err != nil {
		t.Fatalf("token spent by a refused name: %v", err)
	}
	// revoke, then --replace: the name is free again (P04-R8)
	if _, err := m.Revoke("beta"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Replace("beta"); err != nil {
		t.Fatal(err)
	}
	if err := joinAs(t, m, "beta"); err != nil {
		t.Fatalf("a replaced name must join: %v", err)
	}
}

// P22 acceptance: a joiner with a replayed token fails, over the real TLS join protocol.
func TestReplayedJoinTokenFailsOverTLS(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	addr := joinServer(t, m, m.JoinServerTLS())
	tok := tokenFor(t, m, time.Hour, 1)
	if _, err := joinOver(addr, tok, "beta"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gamma", "beta"} {
		if _, err := joinOver(addr, tok, name); !errors.Is(err, ErrJoinRejected) {
			t.Fatalf("replayed token joined as %s: %v", name, err)
		}
	}
}

func TestReadKeyFileRefusesSymlinkLooseModeAndHugeFile(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.key")
	if err := os.WriteFile(real, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.key")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readKeyFile(link); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("read a key through a symlink: %v", err)
	}
	loose := filepath.Join(dir, "loose.key")
	if err := os.WriteFile(loose, []byte("k"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := readKeyFile(loose); !errors.Is(err, ErrKeyPerm) {
		t.Fatalf("loose key read: %v", err)
	}
	huge := filepath.Join(dir, "huge.key")
	if err := os.WriteFile(huge, make([]byte, maxKeyFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readKeyFile(huge); err == nil {
		t.Fatal("a key file over the size limit was read")
	}
	if b, err := readKeyFile(real); err != nil || string(b) != "k" {
		t.Fatalf("good key: %q %v", b, err)
	}
}

// P22-R3: init, token, join, renew and revoke leave records on the founder; the joiner records its
// own join. P22-R4: no record carries the token secret or its hash.
func TestAuditTrailOfMeshOperations(t *testing.T) {
	m, c := newMesh(t, "alpha")
	tokStr, err := m.NewToken(time.Hour, 2, []string{"127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := ParseToken(tokStr)
	secretB64 := base64.RawURLEncoding.EncodeToString(tok.Secret)
	h := sha256.Sum256(tok.Secret)
	secretHash := hex.EncodeToString(h[:])

	beta, err := Join(tok, "beta", func(r JoinRequest) (JoinResponse, error) { return m.HandleJoin(r) })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Join(tok, "alpha", func(r JoinRequest) (JoinResponse, error) { return m.HandleJoin(r) }); err == nil {
		t.Fatal("joined as the founder")
	}
	joinerHome := t.TempDir()
	if err := beta.Save(joinerHome); err != nil {
		t.Fatal(err)
	}
	beta.Now = c.now
	c.t = t0.Add(61 * 24 * time.Hour)
	req, err := beta.RenewRequest()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.HandleRenew(req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Revoke("beta"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Unrevoke("beta"); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(m.dir, audit.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secretB64) || strings.Contains(string(raw), secretHash) {
		t.Fatal("the audit trail holds the token secret or its hash")
	}
	evs, _ := audit.ReadAll(filepath.Join(m.dir, audit.FileName))
	var ops []string
	for _, e := range evs {
		ops = append(ops, e.Op+":"+e.Result+":"+e.Target)
	}
	want := []string{
		"mesh_init:ok:" + m.ID(), "token:ok:", "join:ok:beta", "join:refused:alpha", "renew:ok:beta",
		"revoke:ok:beta", "unrevoke:ok:beta",
	}
	if strings.Join(ops, " ") != strings.Join(want, " ") {
		t.Fatalf("founder audit ops\n got %v\nwant %v", ops, want)
	}
	for _, e := range evs {
		if e.Machine != "alpha" {
			t.Fatalf("record not attributed to the founder: %+v", e)
		}
		if e.Op == audit.OpJoin && e.Result == audit.ResultOK && (e.ActorMachine != "beta" || len(e.Serials) != 1) {
			t.Fatalf("join record %+v", e)
		}
		if e.Op == audit.OpRevoke && len(e.Serials) != 2 {
			t.Fatalf("revoke must list both certificates of beta: %+v", e)
		}
	}
	jevs, err := audit.ReadAll(filepath.Join(joinerHome, audit.FileName))
	if err != nil || len(jevs) != 1 || jevs[0].Op != audit.OpJoin || jevs[0].Machine != "beta" {
		t.Fatalf("joiner audit = %+v, %v", jevs, err)
	}
	if st, _ := os.Stat(filepath.Join(m.dir, audit.FileName)); st.Mode().Perm() != 0o600 {
		t.Fatalf("audit.log mode %04o", st.Mode().Perm())
	}
}

// A newer signed list received from a peer is recorded on the receiver.
func TestAuditRecordsStoredRevocationList(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	beta := joinIdentity(t, m, "beta")
	home := t.TempDir()
	if err := beta.Save(home); err != nil {
		t.Fatal(err)
	}
	l, err := m.Revoke("gamma")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := beta.StoreRevocations(l); !ok || err != nil {
		t.Fatalf("store: %v %v", ok, err)
	}
	if ok, _ := beta.StoreRevocations(l); ok {
		t.Fatal("the same list stored twice")
	}
	evs, _ := audit.ReadAll(filepath.Join(home, audit.FileName))
	n := 0
	for _, e := range evs {
		if e.Op == audit.OpRevocations {
			n++
			if e.Version != l.Version || e.Machine != "beta" || !strings.Contains(e.Detail, "gamma") {
				t.Fatalf("record %+v", e)
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d revocation records, want 1", n)
	}
}

// Threat review S-9: an identity that was never saved reads and writes no revocation file. Before
// the fix it used the relative path pki/revoked.json, a file in the process's working directory.
func TestUnsavedIdentityTouchesNoRelativeRevocationFile(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	tok := tokenFor(t, m, time.Hour, 1)
	beta, err := Join(tok, "beta", func(r JoinRequest) (JoinResponse, error) { return m.HandleJoin(r) })
	if err != nil { // not saved: no directory
		t.Fatal(err)
	}
	l, err := m.Revoke("gamma")
	if err != nil {
		t.Fatal(err)
	}
	wd := t.TempDir()
	if err := os.Mkdir(filepath.Join(wd, "pki"), 0o700); err != nil { // so a relative write would succeed
		t.Fatal(err)
	}
	t.Chdir(wd)
	if ok, err := beta.StoreRevocations(l); ok || err == nil {
		t.Fatalf("an unsaved identity stored a list: %v %v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(wd, "pki", "revoked.json")); !os.IsNotExist(err) {
		t.Fatalf("revocation list written relative to the working directory: %v", err)
	}
	if got := beta.LoadRevocations(); got.Version != 0 {
		t.Fatalf("unsaved identity loaded a list: %+v", got)
	}
}
