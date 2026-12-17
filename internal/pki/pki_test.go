package pki

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Now().Truncate(time.Second)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newMesh(t *testing.T, name string) (*Mesh, *clock) {
	t.Helper()
	dir := t.TempDir()
	m, err := Init(dir, name, t0)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: t0}
	m.Now = c.now
	m.Self.Now = c.now
	return m, c
}

func TestInitFilesAndCert(t *testing.T) {
	dir := t.TempDir()
	m, err := Init(dir, "alpha", t0)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(dir)
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", st.Mode().Perm())
	}
	for f, want := range map[string]os.FileMode{"ca.key": 0o600, "machine.key": 0o600} {
		st, err := os.Stat(filepath.Join(dir, "pki", f))
		if err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s: %v %v", f, st, err)
		}
	}
	if len(m.ID()) != 32 {
		t.Fatalf("mesh id %q", m.ID())
	}
	if _, err := hex.DecodeString(m.ID()); err != nil {
		t.Fatal(err)
	}
	c := m.Self.cert()
	if c.NotAfter.Sub(t0) != CertLifetime {
		t.Fatalf("machine validity %v", c.NotAfter.Sub(t0))
	}
	if len(c.URIs) != 1 || c.URIs[0].String() != "rsap://"+m.ID()+"/alpha" {
		t.Fatalf("SAN %v", c.URIs)
	}
	if len(c.ExtKeyUsage) != 2 {
		t.Fatalf("EKU %v", c.ExtKeyUsage)
	}
	if c.SerialNumber.BitLen() < 100 {
		t.Fatalf("serial too short %d", c.SerialNumber.BitLen())
	}
	ca := m.Self.ca
	if !ca.IsCA || ca.NotAfter.Year() != t0.Year()+10 {
		t.Fatalf("ca: %v %v", ca.IsCA, ca.NotAfter)
	}
	if c.PublicKeyAlgorithm != x509.ECDSA || ca.PublicKeyAlgorithm != x509.ECDSA {
		t.Fatal("not ECDSA")
	}
	// serial uniqueness
	m2, err := Init(t.TempDir(), "alpha", t0)
	if err != nil {
		t.Fatal(err)
	}
	if m2.Self.cert().SerialNumber.Cmp(c.SerialNumber) == 0 || m2.ID() == m.ID() {
		t.Fatal("serial or mesh id repeated")
	}
	// Load round trip
	id, err := Load(dir)
	if err != nil || id.Machine != "alpha" || id.MeshID != m.ID() {
		t.Fatalf("load: %v %v", id, err)
	}
	if _, err := LoadMesh(dir); err != nil {
		t.Fatal(err)
	}
}

func TestInitRefusesOverwriteAndBadName(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, "alpha", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(dir, "beta", t0); !errors.Is(err, ErrMeshExists) {
		t.Fatalf("got %v", err)
	}
	id, err := Load(dir)
	if err != nil || id.Machine != "alpha" {
		t.Fatalf("original damaged: %v %v", id, err)
	}
	for _, bad := range []string{"", "Alpha", "a/b", "-x", strings.Repeat("a", 33)} {
		if _, err := Init(t.TempDir(), bad, t0); !errors.Is(err, ErrBadMachine) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

func TestTokenRoundTripAndTamper(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	s, err := m.NewToken(time.Minute, 1, []string{"10.0.0.1:7000", "b:1"})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := ParseToken(s)
	if err != nil {
		t.Fatal(err)
	}
	if tok.MeshID != m.ID() || len(tok.Secret) != 32 || tok.CAFingerprint != m.CAFingerprint() ||
		len(tok.Seeds) != 2 || tok.Seeds[0] != "10.0.0.1:7000" {
		t.Fatalf("%+v", tok)
	}
	if tok.Encode() != s {
		t.Fatal("encode differs")
	}
	// only the hash is stored
	b, _ := os.ReadFile(m.tokensPath())
	if strings.Contains(string(b), base64.RawURLEncoding.EncodeToString(tok.Secret)) ||
		strings.Contains(string(b), hex.EncodeToString(tok.Secret)) {
		t.Fatal("secret stored in clear")
	}
	st, _ := os.Stat(m.tokensPath())
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("tokens.json mode %v", st.Mode().Perm())
	}
	parts := strings.Split(s, ".")
	for i := range parts {
		p := append([]string{}, parts...)
		p[i] = p[i][:len(p[i])-1] + "!"
		if _, err := ParseToken(strings.Join(p, ".")); err == nil {
			t.Fatalf("tamper of part %d accepted", i)
		}
	}
	for _, bad := range []string{"", "rsap1.x", "rsap2." + strings.Join(parts[1:], "."), strings.Join(parts[:4], ".")} {
		if _, err := ParseToken(bad); !errors.Is(err, ErrBadToken) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	// a changed byte in the secret parses but must not join
	tok.Secret[0] ^= 1
	if _, err := m.HandleJoin(JoinRequest{Machine: "beta", Secret: tok.Secret}); !errors.Is(err, ErrJoinRejected) {
		t.Fatal("tampered secret not rejected")
	}
}

// joinServer serves ServeJoin on a loopback TLS listener; returns its address.
func joinServer(t *testing.T, m *Mesh, conf *tls.Config) string {
	t.Helper()
	l, err := tls.Listen("tcp", "127.0.0.1:0", conf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				m.ServeJoin(c)
			}()
		}
	}()
	return l.Addr().String()
}

func joinOver(addr string, tok Token, machine string) (*Identity, error) {
	c, err := tls.Dial("tcp", addr, JoinClientTLS(tok))
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return Join(tok, machine, JoinOverConn(c))
}

func tokenFor(t *testing.T, m *Mesh, ttl time.Duration, uses int) Token {
	t.Helper()
	s, err := m.NewToken(ttl, uses, nil)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := ParseToken(s)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestJoinEndToEnd(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	addr := joinServer(t, m, m.JoinServerTLS())
	tok := tokenFor(t, m, time.Hour, 1)
	id, err := joinOver(addr, tok, "beta")
	if err != nil {
		t.Fatal(err)
	}
	if id.Machine != "beta" || id.MeshID != m.ID() {
		t.Fatalf("%v", id)
	}
	dir := t.TempDir()
	if err := id.Save(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pki", "ca.key")); err == nil {
		t.Fatal("ca.key saved on joiner")
	}
	if st, _ := os.Stat(filepath.Join(dir, "pki", "machine.key")); st.Mode().Perm() != 0o600 {
		t.Fatalf("machine.key mode %v", st.Mode().Perm())
	}
	for _, f := range []string{"machine.crt", "ca.crt", "mesh.json"} {
		if _, err := os.Stat(filepath.Join(dir, "pki", f)); err != nil {
			t.Fatal(err)
		}
	}
	id2, err := Load(dir)
	if err != nil || id2.Machine != "beta" {
		t.Fatalf("%v %v", id2, err)
	}
	if _, err := LoadMesh(dir); err == nil {
		t.Fatal("joiner loaded as signer")
	}
	// the new identity works against the founder
	pairHandshake(t, m.Self, id2, "", "")
}

func TestJoinOverNetPipe(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	tok := tokenFor(t, m, time.Hour, 1)
	a, b := net.Pipe()
	go func() {
		s := tls.Server(a, m.JoinServerTLS())
		defer s.Close()
		m.ServeJoin(s)
	}()
	c := tls.Client(b, JoinClientTLS(tok))
	defer c.Close()
	id, err := Join(tok, "gamma", JoinOverConn(c))
	if err != nil || id.Machine != "gamma" {
		t.Fatalf("%v %v", id, err)
	}
}

func TestJoinRejectionsIdentical(t *testing.T) {
	m, c := newMesh(t, "alpha")
	good := tokenFor(t, m, time.Hour, 1)
	expired := tokenFor(t, m, time.Minute, 1)
	used := tokenFor(t, m, time.Hour, 1)
	wrong := good
	wrong.Secret = append([]byte{}, good.Secret...)
	wrong.Secret[5] ^= 0xff

	send := func(tok Token, machine string) (*Identity, error) {
		return Join(tok, machine, func(r JoinRequest) (JoinResponse, error) { return m.HandleJoin(r) })
	}
	if _, err := send(used, "beta"); err != nil {
		t.Fatal(err)
	}
	c.t = t0.Add(2 * time.Minute) // expires "expired" (good and used have 1h)

	var msgs []string
	for name, tc := range map[string]Token{"wrong": wrong, "expired": expired, "used": used} {
		_, err := send(tc, "delta")
		if !errors.Is(err, ErrJoinRejected) {
			t.Fatalf("%s: %v", name, err)
		}
		msgs = append(msgs, err.Error())
	}
	_, err := send(good, "Bad Name")
	if err == nil {
		t.Fatal("bad name accepted")
	}
	for _, s := range msgs {
		if s != msgs[0] || s != ErrJoinRejected.Error() {
			t.Fatalf("messages differ: %q", msgs)
		}
	}
	// a rejected request (bad CSR) must not burn the good token
	if _, err := m.HandleJoin(JoinRequest{Machine: "x", CSR: []byte("junk"), Secret: good.Secret}); !errors.Is(err, ErrJoinRejected) {
		t.Fatal("junk CSR accepted")
	}
	if _, err := send(good, "epsilon"); err != nil {
		t.Fatalf("good token burned by junk: %v", err)
	}
	// replay of a captured request after use
	var captured JoinRequest
	tok := tokenFor(t, m, time.Hour, 1)
	if _, err := Join(tok, "zeta", func(r JoinRequest) (JoinResponse, error) { captured = r; return m.HandleJoin(r) }); err != nil {
		t.Fatal(err)
	}
	if _, err := m.HandleJoin(captured); !errors.Is(err, ErrJoinRejected) {
		t.Fatal("replay accepted")
	}
}

func TestJoinUsesTwo(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	tok := tokenFor(t, m, time.Hour, 2)
	send := func(name string) error {
		_, err := Join(tok, name, func(r JoinRequest) (JoinResponse, error) { return m.HandleJoin(r) })
		return err
	}
	if err := send("b1"); err != nil {
		t.Fatal(err)
	}
	if err := send("b2"); err != nil {
		t.Fatal(err)
	}
	if err := send("b3"); !errors.Is(err, ErrJoinRejected) {
		t.Fatalf("third use: %v", err)
	}
}

func TestJoinMITMDifferentCA(t *testing.T) {
	real, _ := newMesh(t, "alpha")
	evil, _ := newMesh(t, "alpha") // different mesh, different CA
	tok := tokenFor(t, real, time.Hour, 1)
	addr := joinServer(t, evil, evil.JoinServerTLS())
	if _, err := joinOver(addr, tok, "beta"); err == nil {
		t.Fatal("joiner trusted a server with another CA")
	}
	// Even if the transport were fooled, the joiner re-checks the CA in the response.
	_, err := Join(tok, "beta", func(r JoinRequest) (JoinResponse, error) {
		return JoinResponse{MeshID: evil.ID(), CertPEM: encodeCert(evil.Self.cert().Raw), CAPEM: evil.Self.CAPEM()}, nil
	})
	if err == nil {
		t.Fatal("joiner accepted foreign CA in response")
	}
	// Right CA but SAN for a different machine name.
	_, err = Join(tok, "beta", func(r JoinRequest) (JoinResponse, error) {
		return JoinResponse{MeshID: real.ID(), CertPEM: encodeCert(real.Self.cert().Raw), CAPEM: real.Self.CAPEM()}, nil
	})
	if err == nil {
		t.Fatal("joiner accepted a cert for another name / key")
	}
}

func TestJoinSecretNotOnWireBeforeTLSPin(t *testing.T) {
	// A server with the wrong CA never gets the request: the handshake fails first.
	real, _ := newMesh(t, "alpha")
	evil, _ := newMesh(t, "alpha")
	tok := tokenFor(t, real, time.Hour, 1)
	got := make(chan string, 1)
	l, err := tls.Listen("tcp", "127.0.0.1:0", evil.JoinServerTLS())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 4096)
		n, _ := c.Read(buf)
		got <- string(buf[:n])
	}()
	if _, err := joinOver(l.Addr().String(), tok, "beta"); err == nil {
		t.Fatal("expected failure")
	}
	select {
	case s := <-got:
		if strings.Contains(s, "secret") {
			t.Fatal("secret reached an unpinned server")
		}
	case <-time.After(200 * time.Millisecond):
	}
}

// pairHandshake runs a mutual handshake a(server) <- b(client) on loopback.
func pairHandshake(t *testing.T, srv, cli *Identity, expectOfClient string, _ string) (string, string) {
	t.Helper()
	srvName, cliName, err := tryPair(srv, cli, cli.Machine, srv.ServerTLS(), cli.ClientTLS(srv.Machine))
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if srvName != cli.Machine || cliName != srv.Machine {
		t.Fatalf("peer names: server saw %q, client saw %q", srvName, cliName)
	}
	return srvName, cliName
}

func tryPair(srv, cli *Identity, _ string, sc, cc *tls.Config) (srvSaw, cliSaw string, err error) {
	l, e := tls.Listen("tcp", "127.0.0.1:0", sc)
	if e != nil {
		return "", "", e
	}
	defer l.Close()
	type res struct {
		name string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		c, e := l.Accept()
		if e != nil {
			ch <- res{"", e}
			return
		}
		defer c.Close()
		tc := c.(*tls.Conn)
		if e := tc.Handshake(); e != nil {
			ch <- res{"", e}
			return
		}
		n, e := PeerName(tc.ConnectionState())
		// the server reads one byte so the client's post-handshake auth errors surface
		tc.Write([]byte{1})
		ch <- res{n, e}
	}()
	c, e := tls.Dial("tcp", l.Addr().String(), cc)
	if e == nil {
		defer c.Close()
		// TLS 1.3 client handshake can finish before the server rejects the client cert;
		// a read surfaces the alert.
		b := make([]byte, 1)
		_, e = c.Read(b)
		if e == nil {
			cliSaw, e = PeerName(c.ConnectionState())
		}
	}
	r := <-ch
	if r.err != nil {
		return "", "", r.err
	}
	if e != nil {
		return "", "", e
	}
	return r.name, cliSaw, nil
}

func TestMutualTLSAndPeerName(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	addr := joinServer(t, m, m.JoinServerTLS())
	b, err := joinOver(addr, tokenFor(t, m, time.Hour, 2), "beta")
	if err != nil {
		t.Fatal(err)
	}
	pairHandshake(t, m.Self, b, "", "")
	pairHandshake(t, b, m.Self, "", "")

	cs := m.Self.ServerTLS()
	if cs.MinVersion != tls.VersionTLS13 || cs.ClientAuth != tls.RequireAndVerifyClientCert ||
		cs.NextProtos[0] != "rsap/2" || cs.SessionTicketsDisabled {
		t.Fatalf("server config: %+v", cs)
	}
	cc := m.Self.ClientTLS("")
	if cc.MinVersion != tls.VersionTLS13 || cc.NextProtos[0] != "rsap/2" || cc.ClientSessionCache == nil {
		t.Fatal("client config")
	}
}

func TestWrongExpectPeerRejected(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	b, err := joinOver(joinServer(t, m, m.JoinServerTLS()), tokenFor(t, m, time.Hour, 1), "beta")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tryPair(m.Self, b, "", m.Self.ServerTLS(), b.ClientTLS("gamma")); err == nil {
		t.Fatal("wrong expectPeer accepted")
	}
	if _, _, err := tryPair(m.Self, b, "", m.Self.ServerTLS(), b.ClientTLS("alpha")); err != nil {
		t.Fatalf("right expectPeer rejected: %v", err)
	}
}

func TestOtherMeshRejectedBothWays(t *testing.T) {
	a, _ := newMesh(t, "alpha")
	x, _ := newMesh(t, "alpha")
	if _, _, err := tryPair(a.Self, x.Self, "", a.Self.ServerTLS(), x.Self.ClientTLS("")); err == nil {
		t.Fatal("foreign client accepted by server")
	}
	if _, _, err := tryPair(x.Self, a.Self, "", x.Self.ServerTLS(), a.Self.ClientTLS("")); err == nil {
		t.Fatal("foreign server accepted by client")
	}
}

func TestWrongMeshIDSANRejected(t *testing.T) {
	// Same CA key and cert, but a leaf whose SAN names another mesh_id.
	a, _ := newMesh(t, "alpha")
	badKey, _ := newKey()
	der, err := issueCert(a.Self.ca, a.caKey, &badKey.PublicKey, strings.Repeat("0", 32), "mallory", t0)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	mal := &Identity{MeshID: a.ID(), Machine: "mallory", key: badKey, leaf: newLeaf(cert), ca: a.Self.ca, Now: a.Self.Now}
	if _, _, err := tryPair(a.Self, mal, "", a.Self.ServerTLS(), mal.ClientTLS("")); err == nil {
		t.Fatal("server accepted leaf with foreign mesh_id")
	}
	if _, _, err := tryPair(mal, a.Self, "", mal.ServerTLS(), a.Self.ClientTLS("")); err == nil {
		t.Fatal("client accepted leaf with foreign mesh_id")
	}
}

func TestExpiredCertRejected(t *testing.T) {
	a, c := newMesh(t, "alpha")
	b, err := joinOver(joinServer(t, a, a.JoinServerTLS()), tokenFor(t, a, time.Hour, 1), "beta")
	if err != nil {
		t.Fatal(err)
	}
	b.Now = c.now
	c.t = t0.Add(CertLifetime + time.Hour)
	if _, _, err := tryPair(a.Self, b, "", a.Self.ServerTLS(), b.ClientTLS("")); err == nil {
		t.Fatal("expired certs accepted")
	}
}

func TestLooseKeyPermsRefused(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, "alpha", t0); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"machine.key", "ca.key"} {
		p := filepath.Join(dir, "pki", f)
		for _, mode := range []os.FileMode{0o640, 0o604, 0o644, 0o660} {
			os.Chmod(p, mode)
			var err error
			if f == "ca.key" {
				_, err = LoadMesh(dir)
			} else {
				_, err = Load(dir)
			}
			if !errors.Is(err, ErrKeyPerm) {
				t.Fatalf("%s %o: %v", f, mode, err)
			}
		}
		os.Chmod(p, 0o600)
	}
	if _, err := LoadMesh(dir); err != nil {
		t.Fatal(err)
	}
}

func TestNeedsRenewal(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	id := m.Self
	if id.NeedsRenewal(t0) {
		t.Fatal("fresh cert needs renewal")
	}
	if id.NeedsRenewal(t0.Add(59 * 24 * time.Hour)) {
		t.Fatal("renewal too early (day 59)")
	}
	if !id.NeedsRenewal(t0.Add(61 * 24 * time.Hour)) {
		t.Fatal("renewal not due at day 61")
	}
	if !id.NeedsRenewal(t0.Add(91 * 24 * time.Hour)) {
		t.Fatal("expired cert does not need renewal")
	}
	if id.NotAfter().Sub(t0) != CertLifetime {
		t.Fatal("NotAfter")
	}
	// walk the clock through 90 days
	first := -1
	for d := 0; d <= 90; d++ {
		if id.NeedsRenewal(t0.Add(time.Duration(d)*24*time.Hour)) && first < 0 {
			first = d
		}
	}
	if first < 59 || first > 61 {
		t.Fatalf("first renewal day %d", first)
	}
}

func TestNoKeyMaterialInOutput(t *testing.T) {
	dir := t.TempDir()
	m, err := Init(dir, "alpha", t0)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := m.NewToken(time.Hour, 1, []string{"x:1"})
	tok, _ := ParseToken(s)
	secretB64 := base64.RawURLEncoding.EncodeToString(tok.Secret)
	secretHex := hex.EncodeToString(tok.Secret)
	req := JoinRequest{Machine: "b", CSR: []byte{1}, Secret: tok.Secret}

	var forbidden []string
	for _, f := range []string{"ca.key", "machine.key"} {
		b, _ := os.ReadFile(filepath.Join(dir, "pki", f))
		forbidden = append(forbidden, string(b), strings.Trim(strings.ReplaceAll(string(b), "\n", ""), "-"))
		if blkBody := strings.Split(string(b), "\n"); len(blkBody) > 1 {
			forbidden = append(forbidden, blkBody[1])
		}
	}
	forbidden = append(forbidden, secretB64, secretHex, fmt.Sprint(tok.Secret), "PRIVATE KEY")
	objs := []any{m, *m, m.Self, *m.Self, tok, &tok, req, &req}
	for _, o := range objs {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%d", "%x"} {
			out := fmt.Sprintf(verb, o)
			for _, f := range forbidden {
				if f != "" && strings.Contains(out, f) {
					t.Fatalf("%T %s leaked %.12q", o, verb, f)
				}
			}
		}
	}
	// error strings
	_, err = Init(dir, "alpha", t0)
	if err == nil || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatal(err)
	}
	_, err = ParseToken(s + "x")
	if err == nil || strings.Contains(err.Error(), secretB64) {
		t.Fatal("token echoed in error")
	}
	os.Chmod(filepath.Join(dir, "pki", "ca.key"), 0o644)
	_, err = LoadMesh(dir)
	if err == nil || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatal(err)
	}
}
