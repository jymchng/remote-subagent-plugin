package pki

import (
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// SSH guests (PRD-35 P35-R12). A guest runs sessions for a member, its sponsor, without being a member: its
// certificate is self-signed and no mesh CA stands behind it. The sponsor learns the certificate's fingerprint over
// the SSH connection it started the guest with, and accepts only that certificate. The guest gets the mesh CA
// certificate the same way and accepts only its sponsor. Other members trust neither the certificate nor anything
// signed with it: the sponsor signs for the guest.

const guestLifetime = 10 * 365 * 24 * time.Hour // the pin ends its use, not a date

// NewGuest creates the identity of a guest called machine under dir, replacing any it holds. caPEM is the mesh CA's
// certificate (CACert).
func NewGuest(dir, meshID, machine string, caPEM []byte) (*Identity, error) {
	if !entityValid(machine) {
		return nil, fmt.Errorf("%w: %q", ErrBadMachine, machine)
	}
	if _, err := decodeCert(caPEM); err != nil {
		return nil, err
	}
	key, err := newKey()
	if err != nil {
		return nil, err
	}
	serial, err := randSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: machine + " (guest)"},
		NotBefore: now.Add(-notBeforeSlack), NotAfter: now.Add(guestLifetime),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		URIs:        []*url.URL{machineURI(meshID, machine)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	keyPEM, err := encodeKey(key)
	if err != nil {
		return nil, err
	}
	d := pkiDir(dir)
	if err := os.MkdirAll(d, 0o700); err != nil {
		return nil, err
	}
	for name, b := range map[string][]byte{"guest.key": keyPEM, "guest.crt": encodeCert(der), "ca.crt": caPEM} {
		if err := writeFileAtomic(filepath.Join(d, name), b, 0o600); err != nil {
			return nil, err
		}
	}
	return LoadGuest(dir, meshID, machine)
}

// LoadGuest reads the identity NewGuest wrote. It fails when that was made for another mesh or name.
func LoadGuest(dir, meshID, machine string) (*Identity, error) {
	read := func(name string) []byte {
		b, _ := os.ReadFile(filepath.Join(pkiDir(dir), name))
		return b
	}
	key, err := decodeKey(read("guest.key"))
	if err != nil {
		return nil, err
	}
	cert, err := decodeCert(read("guest.crt"))
	if err != nil {
		return nil, err
	}
	ca, err := decodeCert(read("ca.crt"))
	if err != nil {
		return nil, err
	}
	if name, err := certMachine(cert, meshID); err != nil || name != machine {
		return nil, errors.New("pki: the guest certificate is for another mesh or machine")
	}
	return &Identity{MeshID: meshID, Machine: machine, dir: dir, key: key, leaf: newLeaf(cert), ca: ca}, nil
}

// Fingerprint is the SHA-256 of this identity's certificate in hex: what a sponsor pins.
func (i *Identity) Fingerprint() string { return fingerprint(i.cert()) }

// CACert is the mesh CA's certificate (PEM), which is public.
func (i *Identity) CACert() []byte { return encodeCert(i.ca.Raw) }

// GuestServerTLS is the guest's end of the link: only the member that sponsor names may connect.
func (i *Identity) GuestServerTLS(sponsor func() string) *tls.Config {
	c := i.ServerTLS()
	member := c.VerifyConnection
	c.SessionTicketsDisabled = true
	c.VerifyConnection = func(cs tls.ConnectionState) error {
		if err := member(cs); err != nil {
			return err
		}
		name, err := certMachine(cs.PeerCertificates[0], i.MeshID)
		if want := sponsor(); err != nil || want == "" || name != want {
			return fmt.Errorf("pki: %q is not this guest's sponsor", name)
		}
		if i.LoadRevocations().Has(name) {
			return fmt.Errorf("pki: %s is revoked", name)
		}
		return nil
	}
	return c
}

// GuestClientTLS is the sponsor's end: it presents the mesh certificate and accepts the one certificate with the
// fingerprint pin, nothing else.
func (i *Identity) GuestClientTLS(guest, pin string) *tls.Config {
	c := i.base()
	c.InsecureSkipVerify = true // VerifyConnection compares the whole certificate with the pin
	c.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 || len(pin) != 64 ||
			subtle.ConstantTimeCompare([]byte(fingerprint(cs.PeerCertificates[0])), []byte(pin)) != 1 {
			return errors.New("pki: the guest's certificate is not the pinned one")
		}
		if name, err := certMachine(cs.PeerCertificates[0], i.MeshID); err != nil || name != guest {
			return fmt.Errorf("pki: the guest's certificate names %q, expected %q", name, guest)
		}
		return nil
	}
	return c
}
