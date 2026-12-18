package pki

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
)

// Certificate renewal (PRD-04 P04-R5). Once 2/3 of its certificate's lifetime has passed, a machine
// asks the signer for a new certificate for the SAME key. Keeping the key means a renewal replaces
// exactly one file (machine.crt), so a crash at any point leaves a matching key and certificate.
//
// The request proves itself: it carries the current certificate, and a CSR signed with that
// certificate's key. Whoever carries it to the signer therefore needs no trust, and a replayed copy
// yields only a certificate for a key its holder already has.

// ErrRenewRejected is returned by HandleRenew for every request it refuses.
var ErrRenewRejected = errors.New("pki: certificate renewal rejected")

// renewEarly is how long before its renewal is due the signer already accepts a certificate, so a
// machine whose clock runs ahead of the signer's is not refused.
const renewEarly = 24 * time.Hour

// leaf holds an identity's current certificate. Renewal swaps it while links, TLS configurations and
// frame signing keep reading it.
type leaf struct {
	p atomic.Pointer[x509.Certificate]
}

func newLeaf(c *x509.Certificate) *leaf {
	l := &leaf{}
	l.p.Store(c)
	return l
}

// cert is the machine's current certificate.
func (i *Identity) cert() *x509.Certificate { return i.leaf.p.Load() }

type renewRequest struct {
	CSR  []byte `json:"csr"`  // DER, signed with the machine's key
	Cert []byte `json:"cert"` // DER, the certificate being replaced
}

type renewResponse struct {
	Cert []byte `json:"cert"` // DER
}

// RenewRequest builds the request that asks the signer for a new certificate.
func (i *Identity) RenewRequest() ([]byte, error) {
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: i.Machine},
	}, i.key)
	if err != nil {
		return nil, err
	}
	return json.Marshal(renewRequest{CSR: csr, Cert: i.cert().Raw})
}

// HandleRenew runs on the signer. The presented certificate must be a valid, unrevoked certificate
// of this mesh that is due for renewal, and the CSR must be signed with its key.
func (m *Mesh) HandleRenew(body []byte) ([]byte, error) {
	machine := ""
	no := func(why string) ([]byte, error) {
		_ = audit.For(m.dir).Record(audit.Event{Op: audit.OpRenew, Result: audit.ResultRefused, Machine: m.Self.Machine,
			ActorMachine: machine, Target: machine, Detail: why})
		return nil, fmt.Errorf("%w: %s", ErrRenewRejected, why)
	}
	var req renewRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return no("malformed request")
	}
	old, err := x509.ParseCertificate(req.Cert)
	if err != nil {
		return no("malformed certificate")
	}
	now := m.now()
	machine, err = verifyMeshPeer([]*x509.Certificate{old}, m.Self.pool(), m.meshID, "", x509.ExtKeyUsageClientAuth, now)
	if err != nil {
		return no(err.Error())
	}
	csr, err := x509.ParseCertificateRequest(req.CSR)
	if err != nil || csr.CheckSignature() != nil {
		return no("malformed CSR")
	}
	pub, ok := old.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(csr.PublicKey) {
		return no("the CSR is not signed with the certificate's key")
	}
	if !renewalDue(old, now.Add(renewEarly)) {
		return no("not due yet")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	revoked := func() bool {
		l := m.Self.LoadRevocations()
		return l.Has(machine) || l.HasSerial(SerialHex(old.SerialNumber))
	}
	if revoked() {
		return no("revoked")
	}
	der, err := issueCert(m.Self.ca, m.caKey, pub, m.meshID, machine, now)
	if err != nil {
		return nil, err
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	// The old serial too: version 2.0.0 issued certificates without recording them.
	for _, n := range []*x509.Certificate{old, c} {
		if err := m.recordIssued(machine, SerialHex(n.SerialNumber)); err != nil {
			return nil, err
		}
	}
	// `rsap mesh revoke` is another process. It stores its list and then re-reads the issued serials;
	// this records the serial and then re-reads the list. One of the two always sees the other.
	if revoked() {
		return no("revoked")
	}
	_ = audit.For(m.dir).Record(audit.Event{Op: audit.OpRenew, Machine: m.Self.Machine, ActorMachine: machine, Target: machine,
		Serials: []string{SerialHex(old.SerialNumber), SerialHex(c.SerialNumber)}})
	return json.Marshal(renewResponse{Cert: der})
}

// InstallRenewed checks the signer's answer, stores the new certificate and starts using it.
func (i *Identity) InstallRenewed(body []byte) error {
	var resp renewResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return errors.New("pki: malformed renewal answer")
	}
	return i.install(resp.Cert)
}

func (i *Identity) install(der []byte) error {
	c, err := x509.ParseCertificate(der)
	if err != nil {
		return errors.New("pki: malformed renewed certificate")
	}
	for _, eku := range []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth} {
		if _, err := verifyMeshPeer([]*x509.Certificate{c}, i.pool(), i.MeshID, i.Machine, eku, i.now()); err != nil {
			return err
		}
	}
	if pub, ok := c.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(&i.key.PublicKey) {
		return errors.New("pki: the renewed certificate is for another key")
	}
	if !c.NotAfter.After(i.cert().NotAfter) {
		return errors.New("pki: the renewed certificate does not last longer than the current one")
	}
	if i.dir != "" {
		if err := writeFileAtomic(filepath.Join(pkiDir(i.dir), "machine.crt"), encodeCert(c.Raw), 0o644); err != nil {
			return err
		}
	}
	i.leaf.p.Store(c)
	return nil
}

// RenewSelf gives the signer itself a new certificate. It needs no link and works on an expired one.
func (m *Mesh) RenewSelf() error {
	der, err := issueCert(m.Self.ca, m.caKey, &m.Self.key.PublicKey, m.meshID, m.Self.Machine, m.now())
	if err != nil {
		return err
	}
	return m.Self.install(der)
}

func renewalDue(c *x509.Certificate, now time.Time) bool {
	life := c.NotAfter.Sub(c.NotBefore)
	return !now.Before(c.NotBefore.Add(life * 2 / 3))
}
