package link

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net/url"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

const testMesh = "testmesh"

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

var serial atomic.Int64

func newCA(t testing.TB) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial.Add(1)), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

// issue makes a leaf with URI SAN rsap://<mesh>/<machine>, usable as server and client.
func (ca *testCA) issue(t testing.TB, mesh, machine string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(fmt.Sprintf("rsap://%s/%s", mesh, machine))
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial.Add(1)), Subject: pkix.Name{CommonName: machine},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		URIs:        []*url.URL{u},
		IPAddresses: nil,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// tlsConfig is used for both roles. Server-name checking is replaced by the URI SAN check that
// PeerName also relies on, because the test certs have no DNS or IP SANs.
func (ca *testCA) tlsConfig(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		RootCAs:      ca.pool,
		ClientCAs:    ca.pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		// Verify the chain ourselves with VerifyPeerCertificate-equivalent logic below.
		InsecureSkipVerify:    true,
		VerifyPeerCertificate: verifyChain(ca.pool),
		NextProtos:            []string{"rsap/2"},
	}
}

// verifyChain checks the peer chain against pool without a host name.
func verifyChain(pool *x509.CertPool) func([][]byte, [][]*x509.Certificate) error {
	return func(raw [][]byte, _ [][]*x509.Certificate) error {
		if len(raw) == 0 {
			return fmt.Errorf("no peer certificate")
		}
		leaf, err := x509.ParseCertificate(raw[0])
		if err != nil {
			return err
		}
		inter := x509.NewCertPool()
		for _, r := range raw[1:] {
			if c, err := x509.ParseCertificate(r); err == nil {
				inter.AddCert(c)
			}
		}
		_, err = leaf.Verify(x509.VerifyOptions{
			Roots: pool, Intermediates: inter,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
		})
		return err
	}
}

func testPeerName(st tls.ConnectionState) (string, error) {
	if len(st.PeerCertificates) == 0 {
		return "", fmt.Errorf("no peer certificate")
	}
	for _, u := range st.PeerCertificates[0].URIs {
		if u.Scheme == "rsap" && u.Host == testMesh && len(u.Path) > 1 {
			return u.Path[1:], nil
		}
	}
	return "", fmt.Errorf("no rsap:// URI SAN")
}

// pair is two machines on one throwaway CA.
type pair struct {
	ca         *testCA
	cfgA, cfgB *tls.Config
}

func newPair(t testing.TB) *pair {
	ca := newCA(t)
	return &pair{ca: ca, cfgA: ca.tlsConfig(ca.issue(t, testMesh, "alpha")), cfgB: ca.tlsConfig(ca.issue(t, testMesh, "bravo"))}
}

func optsFor(machine string) Options {
	return Options{Machine: machine, MeshID: testMesh, Build: "test", PeerName: testPeerName}
}

// connect returns (alpha dialled, bravo accepted) over loopback.
func (p *pair) connect(t testing.TB, oa, ob Options) (a, b *Conn) {
	t.Helper()
	ln, err := Listen("127.0.0.1:0", p.cfgB, ob)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ctx, cancel := ctxTimeout(10 * time.Second)
	defer cancel()
	a, err = Dial(ctx, ln.Addr().String(), p.cfgA, oa)
	if err != nil {
		t.Fatal(err)
	}
	b, err = ln.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b
}

// goroutines waits for the goroutine count to fall back to at most base and returns the final count.
func settleGoroutines(base int) int {
	var n int
	for i := 0; i < 200; i++ {
		n = runtime.NumGoroutine()
		if n <= base {
			return n
		}
		time.Sleep(20 * time.Millisecond)
	}
	return n
}
