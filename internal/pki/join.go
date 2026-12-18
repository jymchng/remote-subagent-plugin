package pki

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
)

// ErrJoinRejected is the single error for a wrong, expired or already-used token
// (and for any other refusal by the signer). Its text never says which.
var ErrJoinRejected = errors.New("pki: join rejected")

// JoinRequest is sent by the joiner to the signer over a TLS connection made with
// JoinClientTLS. Secret is the bearer token secret: it must never travel except
// inside that pinned TLS connection. The joiner's private key is never in it.
type JoinRequest struct {
	Machine string `json:"machine"`
	CSR     []byte `json:"csr"` // DER
	Secret  []byte `json:"secret"`
}

// Format redacts the secret for every verb.
func (r JoinRequest) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "pki.JoinRequest{machine=%s csr=%d bytes secret=<redacted>}", r.Machine, len(r.CSR))
}

// String implements fmt.Stringer without the secret.
func (r JoinRequest) String() string { return fmt.Sprint(r) }

// JoinResponse is the signer's answer. Rejected carries a refusal across a wire
// transport without saying why.
type JoinResponse struct {
	Rejected bool   `json:"rejected,omitempty"`
	MeshID   string `json:"mesh_id,omitempty"`
	CertPEM  []byte `json:"cert,omitempty"`
	CAPEM    []byte `json:"ca,omitempty"`
}

// HandleJoin runs on the signer. Every refusal (bad CSR, bad name, wrong, expired or
// used token) returns ErrJoinRejected; the token lookup and hash comparison happen
// for all of them, before anything is signed.
func (m *Mesh) HandleJoin(req JoinRequest) (JoinResponse, error) {
	reject := JoinResponse{Rejected: true}

	// Parse the CSR first, but do not branch on the outcome until after the token check.
	var pub *ecdsa.PublicKey
	csrOK := entityValid(req.Machine)
	if csr, err := x509.ParseCertificateRequest(req.CSR); err != nil || csr.CheckSignature() != nil {
		csrOK = false
	} else if p, ok := csr.PublicKey.(*ecdsa.PublicKey); !ok || p.Curve.Params().Name != "P-256" {
		csrOK = false
	} else {
		pub = p
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// The name must be free: not revoked (P04-R7: a revoked name cannot rejoin until unrevoke or
	// --replace), not the founder's, and not held by a machine whose certificate is still valid.
	// Without the last two checks any token holder could obtain a certificate that names an existing
	// member and act as it on the mesh (threat review S-1). A refusal for the name does not spend
	// the token.
	revs := m.Self.LoadRevocations()
	nameOK := csrOK && !revs.Has(req.Machine) && !m.nameInUse(req.Machine, revs)
	tokenOK, err := m.consumeToken(req.Secret, nameOK)
	if err != nil {
		m.auditJoin(req.Machine, "", audit.ResultError, "token store")
		return reject, ErrJoinRejected // storage trouble must not distinguish either
	}
	if !tokenOK || !nameOK {
		why := "token"
		if tokenOK {
			why = "name revoked, in use or invalid, or a bad CSR"
		}
		m.auditJoin(req.Machine, "", audit.ResultRefused, why)
		return reject, ErrJoinRejected
	}
	der, err := issueCert(m.Self.ca, m.caKey, pub, m.meshID, req.Machine, m.now())
	if err != nil {
		return reject, ErrJoinRejected
	}
	serial := ""
	if leaf, perr := x509.ParseCertificate(der); perr == nil {
		serial = SerialHex(leaf.SerialNumber)
		if err := m.recordIssued(req.Machine, serial); err != nil {
			return reject, ErrJoinRejected // without the record a later revoke could not name the serial
		}
	}
	m.auditJoin(req.Machine, serial, audit.ResultOK, "")
	return JoinResponse{MeshID: m.meshID, CertPEM: encodeCert(der), CAPEM: encodeCert(m.Self.ca.Raw)}, nil
}

// nameInUse reports whether machine names a live member: the founder itself, or a machine the
// founder issued a certificate for whose serial is not revoked. After `rsap mesh revoke` every
// serial of the name is on the list, so `--replace` (which lifts only the name block) frees it.
// Caller holds m.mu.
func (m *Mesh) nameInUse(machine string, revs RevocationList) bool {
	if machine == m.Self.Machine {
		return true
	}
	issued, err := m.readIssued()
	if err != nil {
		return true // cannot tell: refuse rather than hand out a second identity
	}
	for _, s := range issued[machine] {
		if !revs.HasSerial(s) {
			return true
		}
	}
	return false
}

// auditJoin records a join decision on the signer. The actor is the machine the joiner claims to
// be: nothing else is known about it yet.
func (m *Mesh) auditJoin(machine, serial, result, detail string) {
	ev := audit.Event{Op: audit.OpJoin, Result: result, Machine: m.Self.Machine, ActorMachine: clip(machine), Target: clip(machine), Detail: detail}
	if serial != "" {
		ev.Serials = []string{serial}
	}
	_ = audit.For(m.dir).Record(ev)
}

// clip keeps an unauthenticated name short in the audit trail (a valid name is at most 32 bytes).
func clip(s string) string {
	if len(s) > 64 {
		return s[:64]
	}
	return s
}

// Join runs on the joiner. It generates the key locally, calls send (which must
// carry the request to the signer over a JoinClientTLS connection), verifies the
// answer against the token and returns the new Identity. Call Save to persist it.
func Join(token Token, machine string, send func(JoinRequest) (JoinResponse, error)) (*Identity, error) {
	if !entityValid(machine) {
		return nil, fmt.Errorf("%w: %q", ErrBadMachine, machine)
	}
	key, err := newKey()
	if err != nil {
		return nil, err
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: machine},
	}, key)
	if err != nil {
		return nil, err
	}
	resp, err := send(JoinRequest{Machine: machine, CSR: csrDER, Secret: token.Secret})
	if err != nil {
		return nil, err
	}
	if resp.Rejected {
		return nil, ErrJoinRejected
	}
	bad := errors.New("pki: join response failed verification")
	ca, err := decodeCert(resp.CAPEM)
	if err != nil {
		return nil, bad
	}
	want := []byte(token.CAFingerprint)
	if subtle.ConstantTimeCompare([]byte(fingerprint(ca)), want) != 1 || resp.MeshID != token.MeshID {
		return nil, bad
	}
	cert, err := decodeCert(resp.CertPEM)
	if err != nil {
		return nil, bad
	}
	if name, err := certMachine(cert, token.MeshID); err != nil || name != machine {
		return nil, bad
	}
	if p, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || !p.Equal(&key.PublicKey) {
		return nil, bad
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}}); err != nil {
		return nil, bad
	}
	return &Identity{MeshID: token.MeshID, Machine: machine, key: key, leaf: newLeaf(cert), ca: ca}, nil
}

const maxJoinLine = 64 << 10

// ServeJoin answers one JSON-line join request on c (which should be a TLS
// connection from JoinServerTLS) and closes nothing.
func (m *Mesh) ServeJoin(c net.Conn) error {
	line, err := bufio.NewReaderSize(io.LimitReader(c, maxJoinLine), 4096).ReadBytes('\n')
	if err != nil {
		return err
	}
	var req JoinRequest
	if err := json.Unmarshal(line, &req); err != nil {
		req = JoinRequest{}
	}
	resp, _ := m.HandleJoin(req)
	clear(req.Secret) // P22-R4: the bearer secret is not kept in memory longer than the check
	clear(line)
	b, _ := json.Marshal(resp)
	_, err = c.Write(append(b, '\n'))
	return err
}

// JoinOverConn returns a send function that carries one request over c as JSON lines.
func JoinOverConn(c net.Conn) func(JoinRequest) (JoinResponse, error) {
	return func(req JoinRequest) (JoinResponse, error) {
		b, err := json.Marshal(req)
		if err != nil {
			return JoinResponse{}, err
		}
		_, err = c.Write(append(b, '\n'))
		clear(b) // the line carries the token secret
		if err != nil {
			return JoinResponse{}, err
		}
		line, err := bufio.NewReaderSize(io.LimitReader(c, maxJoinLine), 4096).ReadBytes('\n')
		if err != nil {
			return JoinResponse{}, err
		}
		var resp JoinResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			return JoinResponse{}, errors.New("pki: bad join response")
		}
		return resp, nil
	}
}
