package pki

import (
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func entityValid(s string) bool { return entity.ValidMachine(s) }

func (i *Identity) pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(i.ca)
	return p
}

// verifyMeshPeer checks that certs (leaf first) chain to the mesh CA only, carry the
// wanted EKU and a single URI SAN rsap://<meshID>/<name>, and (if expect != "") that
// name == expect. It returns the machine name.
func verifyMeshPeer(certs []*x509.Certificate, roots *x509.CertPool, meshID, expect string, eku x509.ExtKeyUsage, now time.Time) (string, error) {
	if len(certs) == 0 {
		return "", errors.New("pki: peer presented no certificate")
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	if _, err := certs[0].Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: inter, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{eku},
	}); err != nil {
		return "", fmt.Errorf("pki: peer certificate rejected: %w", err)
	}
	name, err := certMachine(certs[0], meshID)
	if err != nil {
		return "", err
	}
	if expect != "" && name != expect {
		return "", fmt.Errorf("pki: peer is %q, expected %q", name, expect)
	}
	return name, nil
}

func (i *Identity) base() *tls.Config {
	// The certificate is looked up per handshake, so a renewed one is used without a restart.
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		NextProtos: []string{ALPN},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			c := i.tlsCert()
			return &c, nil
		},
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			c := i.tlsCert()
			return &c, nil
		},
		Time: i.now,
	}
}

// ServerTLS is the config for accepting mesh links. Client certificates are required
// and verified against the mesh CA only. VerifyConnection (not VerifyPeerCertificate)
// runs the mesh checks because it also runs on resumed sessions.
func (i *Identity) ServerTLS() *tls.Config {
	c := i.base()
	c.ClientAuth = tls.RequireAndVerifyClientCert
	c.ClientCAs = i.pool()
	roots := i.pool()
	c.VerifyConnection = func(cs tls.ConnectionState) error {
		_, err := verifyMeshPeer(cs.PeerCertificates, roots, i.MeshID, "", x509.ExtKeyUsageClientAuth, i.now())
		if err != nil {
			return err
		}
		return i.refuseRevokedSerial(cs)
	}
	return c
}

// ClientTLS is the config for dialing a mesh peer. If expectPeer != "" the peer's
// machine name must equal it. Go's hostname verification is replaced by the mesh
// verifier below, which is why InsecureSkipVerify is set: VerifyConnection performs
// the complete chain (mesh CA only, never system roots), EKU, expiry, SAN mesh_id
// and name checks, and is invoked on resumed sessions too.
func (i *Identity) ClientTLS(expectPeer string) *tls.Config {
	c := i.base()
	c.ClientSessionCache = tls.NewLRUClientSessionCache(64)
	c.InsecureSkipVerify = true // custom full verification in VerifyConnection, see above
	c.RootCAs = i.pool()
	roots := i.pool()
	c.VerifyConnection = func(cs tls.ConnectionState) error {
		_, err := verifyMeshPeer(cs.PeerCertificates, roots, i.MeshID, expectPeer, x509.ExtKeyUsageServerAuth, i.now())
		if err != nil {
			return err
		}
		return i.refuseRevokedSerial(cs)
	}
	return c
}

// PeerName returns the machine name in the peer's leaf certificate of a completed
// handshake. It only parses the SAN: the trust decision was already made by the
// config from ServerTLS or ClientTLS, so call it only on connections made with those.
// Use (*Identity).PeerName to also pin the mesh id.
func PeerName(state tls.ConnectionState) (string, error) {
	if !state.HandshakeComplete || len(state.PeerCertificates) == 0 {
		return "", errors.New("pki: no completed handshake with a peer certificate")
	}
	c := state.PeerCertificates[0]
	if len(c.URIs) != 1 || c.URIs[0].Scheme != URIScheme {
		return "", errors.New("pki: peer certificate has no rsap URI SAN")
	}
	return parseMachineURI(c.URIs[0], c.URIs[0].Host)
}

// PeerName is PeerName restricted to this identity's mesh.
func (i *Identity) PeerName(state tls.ConnectionState) (string, error) {
	if !state.HandshakeComplete || len(state.PeerCertificates) == 0 {
		return "", errors.New("pki: no completed handshake with a peer certificate")
	}
	return certMachine(state.PeerCertificates[0], i.MeshID)
}

// JoinServerTLS is the one-shot join listener config: server authentication only
// (the joiner has no certificate yet). The CA certificate is sent in the chain so the
// joiner can pin it by fingerprint.
func (m *Mesh) JoinServerTLS() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		NextProtos: []string{JoinALPN},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			c := m.Self.tlsCert()
			c.Certificate = append(c.Certificate, m.Self.ca.Raw)
			return &c, nil
		},
		ClientAuth: tls.NoClientCert,
		Time:       m.now,
	}
}

// JoinClientTLS pins the CA fingerprint from the token (no TOFU). The server's chain
// must contain a certificate whose SHA-256 equals the token fingerprint; the leaf must
// verify against that certificate alone and carry the token's mesh_id in its SAN.
// InsecureSkipVerify is set only because Go's default verification would use system
// roots and a hostname; VerifyConnection below does the full chain and pin check.
func JoinClientTLS(token Token) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		MaxVersion:         tls.VersionTLS13,
		NextProtos:         []string{JoinALPN},
		InsecureSkipVerify: true, // replaced by the pinned verifier in VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			var root *x509.Certificate
			for _, c := range cs.PeerCertificates {
				if subtle.ConstantTimeCompare([]byte(fingerprint(c)), []byte(token.CAFingerprint)) == 1 {
					root = c
				}
			}
			if root == nil {
				return errors.New("pki: join server CA does not match the token fingerprint")
			}
			pool := x509.NewCertPool()
			pool.AddCert(root)
			_, err := verifyMeshPeer(cs.PeerCertificates, pool, token.MeshID, "", x509.ExtKeyUsageServerAuth, time.Now())
			return err
		},
	}
}

// ErrCertRevoked is returned when a peer presents a certificate whose serial is on the signed
// revocation list (P04-R7). It is checked on every handshake, so a replaced machine's OLD
// certificate stays rejected after its name was joined again (P04-R8).
var ErrCertRevoked = errors.New("pki: peer certificate is revoked")

func (i *Identity) refuseRevokedSerial(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return nil
	}
	l := i.LoadRevocations()
	if len(l.Serials) > 0 && l.HasSerial(SerialHex(cs.PeerCertificates[0].SerialNumber)) {
		return ErrCertRevoked
	}
	return nil
}
