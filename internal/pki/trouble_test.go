package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// damage replaces one file of the store in dir (nil removes it) until the returned function is called.
func damage(t *testing.T, dir, name string, with []byte) (restore func()) {
	t.Helper()
	p := filepath.Join(pkiDir(dir), name)
	old, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if with == nil {
		err = os.Remove(p)
	} else {
		err = os.WriteFile(p, with, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.WriteFile(p, old, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func fileOf(t *testing.T, path ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(path...))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A store that is damaged, or put together from two meshes, must not load: the daemon would act under a wrong name.
func TestDamagedStoreDoesNotLoad(t *testing.T) {
	a, _ := newMesh(t, "alpha")
	b, _ := newMesh(t, "alpha")
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(p384)
	good := fileOf(t, pkiDir(a.dir), "machine.key")
	block, _ := pem.Decode(good)
	other := func(name string) []byte { return fileOf(t, pkiDir(b.dir), name) }
	for _, x := range []struct {
		name string
		with []byte
		want string
	}{
		{"machine.key", nil, "no such file"},
		{"machine.key", []byte("junk"), "not PKCS8 PEM"},
		{"machine.key", pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: []byte("junk")}), "cannot parse key file"},
		{"machine.key", pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: der}), "not ECDSA P-256"},
		{"machine.key", other("machine.key"), "machine.key does not match machine.crt"},
		{"machine.crt", nil, "no such file"},
		{"machine.crt", []byte("junk"), "not a PEM certificate"},
		{"machine.crt", other("machine.crt"), "pki: "},
		{"ca.crt", nil, "no such file"},
		{"ca.crt", []byte("junk"), "not a PEM certificate"},
		{"ca.crt", other("ca.crt"), "does not chain to ca.crt"},
		{"mesh.json", nil, "no such file"},
		{"mesh.json", []byte("{"), "bad mesh.json"},
		{"ca.key", nil, "no such file"},
		{"ca.key", []byte("junk"), "not PKCS8 PEM"},
		{"ca.key", other("ca.key"), "ca.key does not match ca.crt"},
	} {
		restore := damage(t, a.dir, x.name, x.with)
		if _, err := LoadMesh(a.dir); err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s = %.20q: %v, want %q", x.name, x.with, err, x.want)
		}
		restore()
	}
	if _, err := LoadMesh(a.dir); err != nil {
		t.Errorf("the store put back: %v", err)
	}
	key := filepath.Join(pkiDir(a.dir), "machine.key")
	_ = os.Remove(key)
	if err := os.Mkdir(key, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(a.dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("a directory as key file: %v", err)
	}
}

func TestInitAndSaveTrouble(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(file, "alpha", t0); err == nil {
		t.Error("Init into a file succeeded")
	}
	d := t.TempDir()
	if err := os.WriteFile(pkiDir(d), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(d, "alpha", t0); err == nil {
		t.Error("Init with a file in place of pki/ succeeded")
	}
	m, _ := newMesh(t, "alpha")
	beta := joinIdentity(t, m, "beta")
	if err := beta.Save(file); err == nil {
		t.Error("Save into a file succeeded")
	}
	if err := beta.Save(m.dir); !errors.Is(err, ErrMeshExists) {
		t.Errorf("Save over another machine: %v", err)
	}
	if id, err := Load(m.dir); err != nil || id.Machine != "alpha" {
		t.Errorf("the machine that was there: %v", err)
	}
}

// What the signer answers is checked against the token: a signer that lies gives the joiner no identity.
func TestJoinRefusesAForgedAnswer(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	evil, _ := newMesh(t, "alpha")
	tok := tokenFor(t, m, time.Hour, 100)
	evilTok := tokenFor(t, evil, time.Hour, 100)
	for name, change := range map[string]func(q JoinRequest, r *JoinResponse){
		"nca":  func(_ JoinRequest, r *JoinResponse) { r.CAPEM = nil },
		"oca":  func(_ JoinRequest, r *JoinResponse) { r.CAPEM = evil.Self.CACert() },
		"mesh": func(_ JoinRequest, r *JoinResponse) { r.MeshID = evil.meshID },
		"junk": func(_ JoinRequest, r *JoinResponse) { r.CertPEM = []byte("junk") },
		"evil": func(q JoinRequest, r *JoinResponse) { // a certificate of another CA for the right key
			q.Secret = evilTok.Secret
			x, err := evil.HandleJoin(q)
			if err != nil {
				t.Error(err)
			}
			r.CertPEM = x.CertPEM
		},
		"self": func(_ JoinRequest, r *JoinResponse) { r.CertPEM = encodeCert(m.Self.cert().Raw) }, // the signer's own
	} {
		id, err := Join(tok, name, func(q JoinRequest) (JoinResponse, error) {
			r, err := m.HandleJoin(q)
			change(q, &r)
			return r, err
		})
		if err == nil || id != nil || !strings.Contains(err.Error(), "failed verification") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := Join(tok, "UPPER/case", nil); !errors.Is(err, ErrBadMachine) {
		t.Errorf("a bad name: %v", err)
	}
	gone := errors.New("the line is dead")
	if _, err := Join(tok, "gamma", func(JoinRequest) (JoinResponse, error) { return JoinResponse{}, gone }); !errors.Is(err, gone) {
		t.Errorf("a dead line: %v", err)
	}
}

func TestJoinWire(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	serve := func(send string) (answer string, err error) {
		a, b := net.Pipe()
		done := make(chan error, 1)
		go func() { done <- m.ServeJoin(b); b.Close() }()
		if send != "" {
			if _, err := io.WriteString(a, send); err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(a)
			answer = strings.TrimSpace(string(got))
		}
		a.Close()
		return answer, <-done
	}
	if _, err := serve(""); err == nil {
		t.Error("a joiner that goes away is no error")
	}
	for _, q := range []string{"not json\n", `{"machine":"` + strings.Repeat("x", 100) + `"}` + "\n"} {
		if got, err := serve(q); err != nil || got != `{"rejected":true}` {
			t.Errorf("%.20q: %q %v", q, got, err)
		}
	}
	if s := string(fileOf(t, m.dir, "audit.log")); strings.Contains(s, strings.Repeat("x", 65)) || !strings.Contains(s, strings.Repeat("x", 64)) {
		t.Error("the audit trail must hold an unauthenticated name, cut to 64 bytes")
	}

	// the joiner's side of a signer that breaks off or answers nonsense
	for answer, want := range map[string]string{"": "EOF", "nonsense\n": "bad join response"} {
		a, b := net.Pipe()
		go func() {
			_, _ = b.Read(make([]byte, 4096))
			_, _ = io.WriteString(b, answer)
			b.Close()
		}()
		if _, err := JoinOverConn(a)(JoinRequest{Machine: "beta"}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("answer %q: %v, want %q", answer, err, want)
		}
		a.Close()
		if _, err := JoinOverConn(a)(JoinRequest{Machine: "beta"}); err == nil {
			t.Error("a closed line took a request")
		}
	}
}

// When the signer cannot read its own records it refuses, whatever the token says.
func TestSignerWithBrokenRecordsRefuses(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	if err := joinAs(t, m, "beta"); err != nil {
		t.Fatal(err)
	}
	tok := tokenFor(t, m, time.Hour, 9)
	join := func(name string) error {
		_, err := Join(tok, name, func(r JoinRequest) (JoinResponse, error) { return m.HandleJoin(r) })
		return err
	}
	restore := damage(t, m.dir, "issued.json", []byte("{"))
	if err := join("gamma"); !errors.Is(err, ErrJoinRejected) {
		t.Errorf("with a broken issued.json: %v", err)
	}
	if err := m.recordIssued("gamma", "1"); err == nil {
		t.Error("a broken issued.json is written over")
	}
	restore()
	restore = damage(t, m.dir, "tokens.json", []byte("{"))
	if err := join("gamma"); !errors.Is(err, ErrJoinRejected) {
		t.Errorf("with a broken tokens.json: %v", err)
	}
	if _, err := m.NewToken(time.Hour, 1, nil); err == nil || !strings.Contains(err.Error(), "bad tokens.json") {
		t.Errorf("a new token with a broken tokens.json: %v", err)
	}
	restore()
	if err := join("gamma"); err != nil {
		t.Errorf("with the records back: %v", err)
	}
	if _, err := m.NewToken(0, 1, nil); err == nil {
		t.Error("a token that never was valid")
	}
	if _, err := m.NewToken(time.Hour, 0, nil); err == nil {
		t.Error("a token for no joins")
	}
	if _, err := m.Revoke("not a name"); !errors.Is(err, ErrBadMachine) {
		t.Errorf("revoking a bad name: %v", err)
	}
	if l, err := m.Unrevoke("gamma"); err != nil || l.Has("gamma") {
		t.Errorf("lifting what is not revoked: %+v %v", l, err)
	}
}

func TestRenewRefusesNonsense(t *testing.T) {
	m, c := newMesh(t, "alpha")
	beta := joinedIdentity(t, m, c, "beta")
	c.t = c.t.Add(80 * day)
	good, err := beta.RenewRequest()
	if err != nil {
		t.Fatal(err)
	}
	var q renewRequest
	if err := json.Unmarshal(good, &q); err != nil {
		t.Fatal(err)
	}
	for want, body := range map[string]renewRequest{"malformed certificate": {CSR: q.CSR, Cert: []byte("x")}, "malformed CSR": {CSR: []byte("x"), Cert: q.Cert}} {
		b, _ := json.Marshal(body)
		if _, err := m.HandleRenew(b); !errors.Is(err, ErrRenewRejected) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	junk, _ := json.Marshal(renewResponse{Cert: []byte("x")})
	before := beta.Serial()
	for want, body := range map[string]string{"malformed renewal answer": "{", "malformed renewed certificate": string(junk)} {
		if err := beta.InstallRenewed([]byte(body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	if beta.Serial().Cmp(before) != 0 {
		t.Error("a bad answer changed the certificate")
	}
	if err := renew(t, m, beta); err != nil || beta.Serial().Cmp(before) == 0 {
		t.Errorf("a good answer afterwards: %v", err)
	}
	// revoked: the certificate is still valid, a new one is refused
	c.t = c.t.Add(80 * day)
	if _, err := m.Revoke("beta"); err != nil {
		t.Fatal(err)
	}
	if err := renew(t, m, beta); !errors.Is(err, ErrRenewRejected) || !strings.Contains(err.Error(), "revoked") {
		t.Errorf("a revoked machine: %v", err)
	}
}

func TestPeerNameNeedsAHandshake(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	done := tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{m.Self.cert()}}
	if n, err := m.Self.PeerName(done); err != nil || n != "alpha" {
		t.Errorf("%q %v", n, err)
	}
	half := done
	half.HandshakeComplete = false
	for name, cs := range map[string]tls.ConnectionState{"unfinished": half, "no certificate": {HandshakeComplete: true}} {
		if _, err := PeerName(cs); err == nil {
			t.Errorf("%s: a name", name)
		}
		if _, err := m.Self.PeerName(cs); err == nil {
			t.Errorf("%s: a name in the mesh", name)
		}
	}
	noName := done
	noName.PeerCertificates = []*x509.Certificate{m.Self.ca}
	if _, err := PeerName(noName); err == nil {
		t.Error("a certificate without a machine has a name")
	}
	if _, err := verifyMeshPeer(nil, m.Self.pool(), m.meshID, "", x509.ExtKeyUsageAny, t0); err == nil {
		t.Error("no certificate at all is accepted")
	}
	mesh := "rsap://" + m.meshID
	for _, u := range []string{mesh, mesh + "/", mesh + "/a/b", mesh + "/UP", "http://" + m.meshID + "/a", "rsap://other/a"} {
		x, err := url.Parse(u)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := parseMachineURI(x, m.meshID); err == nil {
			t.Errorf("%s names %q", u, n)
		}
	}
}

func TestWriteFileAtomic(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "x")
	for _, s := range []string{"one", "two"} {
		if err := writeFileAtomic(p, []byte(s), 0o640); err != nil {
			t.Fatal(err)
		}
		if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o640 || string(fileOf(t, p)) != s {
			t.Errorf("%q: %v %v", s, st, err)
		}
	}
	if err := writeFileAtomic(filepath.Join(d, "no", "x"), nil, 0o600); err == nil {
		t.Error("a missing directory is no error")
	}
	if err := os.Mkdir(filepath.Join(d, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(filepath.Join(d, "dir"), []byte("x"), 0o600); err == nil {
		t.Error("a directory was replaced by a file")
	}
	if l, _ := os.ReadDir(d); len(l) != 2 {
		t.Errorf("a failed write leaves its temporary file: %v", l)
	}
}
