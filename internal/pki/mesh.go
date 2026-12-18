package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

const (
	// CertLifetime is the machine certificate validity (P04-R5).
	CertLifetime = 90 * 24 * time.Hour
	// notBeforeSlack backdates NotBefore so a peer with a slightly slow clock
	// accepts a freshly issued certificate (P04 clock skew note).
	notBeforeSlack = 5 * time.Minute
	// ALPN is the application protocol of mesh links.
	ALPN = "rsap/2"
	// JoinALPN is the application protocol of the one-shot join listener.
	JoinALPN = "rsap-join/1"
	// URIScheme is the scheme of the SAN URI: rsap://<mesh_id>/<machine>.
	URIScheme = "rsap"
)

var (
	// ErrMeshExists is returned by Init when a mesh already exists under the directory.
	ErrMeshExists = errors.New("pki: a mesh already exists in this directory; refusing to overwrite")
	// ErrKeyPerm is returned when a key file is readable by group or others (P04-R9).
	ErrKeyPerm = errors.New("pki: key file must not be accessible by group or others (want mode 0600)")
	// ErrBadMachine is returned for names that fail entity.ValidMachine.
	ErrBadMachine = errors.New("pki: invalid machine name")
)

// Mesh is the signer's view of a mesh: the CA key plus the signer's own Identity.
// Its formatting never prints key material.
type Mesh struct {
	// Self is the signer's own machine identity.
	Self *Identity
	// Now is the clock; nil means time.Now. Tests inject a fake.
	Now func() time.Time

	dir    string
	meshID string
	caKey  *ecdsa.PrivateKey
	mu     *sync.Mutex // serialises token file updates
}

// Identity is one machine's credentials: its key, certificate and the mesh CA
// certificate. It holds no CA key. Its formatting never prints key material.
type Identity struct {
	MeshID  string
	Machine string
	// Now is the clock; nil means time.Now. Tests inject a fake.
	Now func() time.Time

	dir  string
	key  *ecdsa.PrivateKey
	leaf *leaf // the current certificate; renewal replaces it (renew.go)
	ca   *x509.Certificate
}

type meshFile struct {
	MeshID  string `json:"mesh_id"`
	Founder string `json:"founder,omitempty"`
}

func (m Mesh) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (i *Identity) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now()
}

// Format prints only non-secret fields for every verb (%v %+v %#v %s).
func (m Mesh) Format(f fmt.State, _ rune) {
	name := ""
	if m.Self != nil {
		name = m.Self.Machine
	}
	fmt.Fprintf(f, "pki.Mesh{mesh_id=%s signer=%s}", m.meshID, name)
}

// String implements fmt.Stringer without key material.
func (m Mesh) String() string { return fmt.Sprint(m) }

// Format prints only non-secret fields for every verb.
func (i Identity) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "pki.Identity{mesh_id=%s machine=%s}", i.MeshID, i.Machine)
}

// String implements fmt.Stringer without key material.
func (i Identity) String() string { return fmt.Sprint(i) }

// ID returns the mesh id (32 hex characters).
func (m *Mesh) ID() string { return m.meshID }

// CAFingerprint is the hex SHA-256 of the CA certificate DER.
func (m *Mesh) CAFingerprint() string { return fingerprint(m.Self.ca) }

func fingerprint(c *x509.Certificate) string {
	s := sha256.Sum256(c.Raw)
	return hex.EncodeToString(s[:])
}

func pkiDir(dir string) string { return filepath.Join(dir, "pki") }

func randSerial() (*big.Int, error) {
	b := make([]byte, 16)
	for {
		if _, err := io.ReadFull(rand.Reader, b); err != nil {
			return nil, err
		}
		n := new(big.Int).SetBytes(b)
		if n.Sign() > 0 {
			return n, nil
		}
	}
}

func machineURI(meshID, machine string) *url.URL {
	return &url.URL{Scheme: URIScheme, Host: meshID, Path: "/" + machine}
}

// parseMachineURI extracts the machine name from rsap://<meshID>/<machine>.
func parseMachineURI(u *url.URL, meshID string) (string, error) {
	if u == nil || u.Scheme != URIScheme || u.Host != meshID || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", errors.New("pki: certificate URI SAN is not for this mesh")
	}
	if len(u.Path) < 2 || u.Path[0] != '/' {
		return "", errors.New("pki: certificate URI SAN has no machine name")
	}
	name := u.Path[1:]
	if !entity.ValidMachine(name) {
		return "", ErrBadMachine
	}
	return name, nil
}

// certMachine returns the machine name in c's single URI SAN for meshID.
func certMachine(c *x509.Certificate, meshID string) (string, error) {
	if len(c.URIs) != 1 {
		return "", errors.New("pki: certificate must carry exactly one URI SAN")
	}
	return parseMachineURI(c.URIs[0], meshID)
}

func newKey() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }

func encodeKey(k *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

func decodeKey(data []byte) (*ecdsa.PrivateKey, error) {
	blk, _ := pem.Decode(data)
	if blk == nil || blk.Type != "PRIVATE KEY" {
		return nil, errors.New("pki: key file is not PKCS8 PEM")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	clear(blk.Bytes) // the DER copy of the key
	if err != nil {
		return nil, errors.New("pki: cannot parse key file") // never wrap: avoid echoing key bytes
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok || ek.Curve != elliptic.P256() {
		return nil, errors.New("pki: key is not ECDSA P-256")
	}
	return ek, nil
}

func encodeCert(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func decodeCert(data []byte) (*x509.Certificate, error) {
	blk, _ := pem.Decode(data)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil, errors.New("pki: not a PEM certificate")
	}
	return x509.ParseCertificate(blk.Bytes)
}

// issue signs a machine certificate for pub with the CA.
func issueCert(ca *x509.Certificate, caKey *ecdsa.PrivateKey, pub *ecdsa.PublicKey, meshID, machine string, now time.Time) ([]byte, error) {
	serial, err := randSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: machine},
		NotBefore:    now.Add(-notBeforeSlack),
		NotAfter:     now.Add(CertLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		URIs:         []*url.URL{machineURI(meshID, machine)},
	}
	return x509.CreateCertificate(rand.Reader, tmpl, ca, pub, caKey)
}

// Init creates a new mesh under dir with machine as the founder (P04-R1).
// It refuses to overwrite an existing mesh.
func Init(dir, machine string, now time.Time) (*Mesh, error) {
	if !entity.ValidMachine(machine) {
		return nil, fmt.Errorf("%w: %q", ErrBadMachine, machine)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	pd := pkiDir(dir)
	if err := os.MkdirAll(pd, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(pd, 0o700); err != nil {
		return nil, err
	}
	for _, n := range []string{"mesh.json", "ca.key", "ca.crt", "machine.key", "machine.crt"} {
		if _, err := os.Lstat(filepath.Join(pd, n)); err == nil {
			return nil, ErrMeshExists
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}

	var created []string
	fail := func(err error) (*Mesh, error) {
		for _, p := range created {
			os.Remove(p)
		}
		return nil, err
	}
	put := func(name string, data []byte, perm os.FileMode, excl bool) error {
		p := filepath.Join(pd, name)
		if excl {
			f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
			if err != nil {
				if errors.Is(err, os.ErrExist) {
					return ErrMeshExists
				}
				return err
			}
			created = append(created, p)
			_, werr := f.Write(data)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			return werr
		}
		created = append(created, p)
		return writeFileAtomic(p, data, perm)
	}

	idb := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, idb); err != nil {
		return nil, err
	}
	meshID := hex.EncodeToString(idb)

	caKey, err := newKey()
	if err != nil {
		return nil, err
	}
	caKeyPEM, err := encodeKey(caKey)
	if err != nil {
		return nil, err
	}
	// ca.key is created O_EXCL first: it is the race guard against concurrent Init.
	if err := put("ca.key", caKeyPEM, 0o600, true); err != nil {
		return fail(err)
	}
	serial, err := randSerial()
	if err != nil {
		return fail(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "rsap mesh " + meshID},
		NotBefore:             now.Add(-notBeforeSlack),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return fail(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return fail(err)
	}
	mKey, err := newKey()
	if err != nil {
		return fail(err)
	}
	mDER, err := issueCert(caCert, caKey, &mKey.PublicKey, meshID, machine, now)
	if err != nil {
		return fail(err)
	}
	mCert, err := x509.ParseCertificate(mDER)
	if err != nil {
		return fail(err)
	}
	mKeyPEM, err := encodeKey(mKey)
	if err != nil {
		return fail(err)
	}
	meta, _ := json.Marshal(meshFile{MeshID: meshID, Founder: machine})
	for _, w := range []struct {
		name string
		data []byte
		perm os.FileMode
	}{
		{"ca.crt", encodeCert(caDER), 0o644},
		{"machine.key", mKeyPEM, 0o600},
		{"machine.crt", encodeCert(mDER), 0o644},
		{"mesh.json", meta, 0o644},
	} {
		if err := put(w.name, w.data, w.perm, false); err != nil {
			return fail(err)
		}
	}
	clear(caKeyPEM)
	clear(mKeyPEM)
	id := &Identity{MeshID: meshID, Machine: machine, dir: dir, key: mKey, leaf: newLeaf(mCert), ca: caCert}
	_ = audit.For(dir).Record(audit.Event{Op: audit.OpMeshInit, Machine: machine, ActorMachine: machine, Target: meshID,
		Serials: []string{SerialHex(mCert.SerialNumber)}})
	return &Mesh{Self: id, dir: dir, meshID: meshID, caKey: caKey, mu: new(sync.Mutex)}, nil
}

// writeFileAtomic writes data to path via a temporary file in the same directory
// (created 0600) and renames it into place.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(name)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// maxKeyFile bounds a secret file: a PEM key is a few hundred bytes, tokens.json a few KiB.
const maxKeyFile = 1 << 20

// readKeyFile reads a secret file, refusing group/world accessible modes (P04-R9). The mode is
// checked on the opened file (fstat), not on the path, so the file that is read is the file that
// was checked; a symlink in place of the file is refused (P22-R4).
func readKeyFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		if isSymlinkErr(path) {
			return nil, fmt.Errorf("pki: %s is a symlink; refusing to read a key through it", path)
		}
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("pki: %s is not a regular file", path)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w: %s has mode %04o", ErrKeyPerm, path, st.Mode().Perm())
	}
	if st.Size() > maxKeyFile {
		return nil, fmt.Errorf("pki: %s is larger than %d bytes", path, maxKeyFile)
	}
	return io.ReadAll(io.LimitReader(f, maxKeyFile))
}

func isSymlinkErr(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.Mode()&os.ModeSymlink != 0
}

// Load reads a machine Identity from dir. It refuses a key file that is group or
// world accessible (P04-R9).
func Load(dir string) (*Identity, error) {
	pd := pkiDir(dir)
	keyPEM, err := readKeyFile(filepath.Join(pd, "machine.key"))
	if err != nil {
		return nil, err
	}
	key, err := decodeKey(keyPEM)
	clear(keyPEM) // P22-R4: the parsed key is all that is kept
	if err != nil {
		return nil, err
	}
	certPEM, err := os.ReadFile(filepath.Join(pd, "machine.crt"))
	if err != nil {
		return nil, err
	}
	cert, err := decodeCert(certPEM)
	if err != nil {
		return nil, err
	}
	caPEM, err := os.ReadFile(filepath.Join(pd, "ca.crt"))
	if err != nil {
		return nil, err
	}
	ca, err := decodeCert(caPEM)
	if err != nil {
		return nil, err
	}
	metaB, err := os.ReadFile(filepath.Join(pd, "mesh.json"))
	if err != nil {
		return nil, err
	}
	var meta meshFile
	if err := json.Unmarshal(metaB, &meta); err != nil {
		return nil, errors.New("pki: bad mesh.json")
	}
	machine, err := certMachine(cert, meta.MeshID)
	if err != nil {
		return nil, err
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, errors.New("pki: machine.key does not match machine.crt")
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	// Load must work on an expired cert (so it can be renewed): verify as of NotBefore.
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: cert.NotBefore.Add(time.Second),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return nil, errors.New("pki: machine.crt does not chain to ca.crt")
	}
	return &Identity{MeshID: meta.MeshID, Machine: machine, dir: dir, key: key, leaf: newLeaf(cert), ca: ca}, nil
}

// LoadMesh loads the signer view: the Identity plus ca.key (same perm rule).
func LoadMesh(dir string) (*Mesh, error) {
	id, err := Load(dir)
	if err != nil {
		return nil, err
	}
	keyPEM, err := readKeyFile(filepath.Join(pkiDir(dir), "ca.key"))
	if err != nil {
		return nil, err
	}
	caKey, err := decodeKey(keyPEM)
	clear(keyPEM)
	if err != nil {
		return nil, err
	}
	if pub, ok := id.ca.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(&caKey.PublicKey) {
		return nil, errors.New("pki: ca.key does not match ca.crt")
	}
	return &Mesh{Self: id, dir: dir, meshID: id.MeshID, caKey: caKey, mu: new(sync.Mutex)}, nil
}

// Save writes pki/machine.key|crt, pki/ca.crt and pki/mesh.json under dir. It never
// writes a CA key and refuses to overwrite an existing machine key.
func (i *Identity) Save(dir string) error {
	pd := pkiDir(dir)
	if err := os.MkdirAll(pd, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(pd, 0o700); err != nil {
		return err
	}
	kp := filepath.Join(pd, "machine.key")
	if _, err := os.Lstat(kp); err == nil {
		return ErrMeshExists
	}
	keyPEM, err := encodeKey(i.key)
	if err != nil {
		return err
	}
	meta, _ := json.Marshal(meshFile{MeshID: i.MeshID})
	err = writeFileAtomic(kp, keyPEM, 0o600)
	clear(keyPEM)
	if err != nil {
		return err
	}
	for _, w := range []struct {
		name string
		data []byte
	}{
		{"machine.crt", encodeCert(i.cert().Raw)},
		{"ca.crt", encodeCert(i.ca.Raw)},
		{"mesh.json", meta},
	} {
		if err := writeFileAtomic(filepath.Join(pd, w.name), w.data, 0o644); err != nil {
			return err
		}
	}
	i.dir = dir
	_ = audit.For(dir).Record(audit.Event{Op: audit.OpJoin, Machine: i.Machine, ActorMachine: i.Machine, Target: i.MeshID,
		Serials: []string{SerialHex(i.cert().SerialNumber)}, Detail: "joined the mesh"})
	return nil
}

// NotAfter is the machine certificate expiry.
func (i *Identity) NotAfter() time.Time { return i.cert().NotAfter }

// Serial returns the machine certificate serial number.
func (i *Identity) Serial() *big.Int { return new(big.Int).Set(i.cert().SerialNumber) }

// CAPEM returns the mesh CA certificate in PEM form.
func (i *Identity) CAPEM() []byte { return encodeCert(i.ca.Raw) }

// NeedsRenewal reports whether 2/3 of the certificate lifetime has passed (P04-R5).
func (i *Identity) NeedsRenewal(now time.Time) bool { return renewalDue(i.cert(), now) }

// RenewalDue is NeedsRenewal by this identity's own clock.
func (i *Identity) RenewalDue() bool { return i.NeedsRenewal(i.now()) }

func (i *Identity) tlsCert() tls.Certificate {
	c := i.cert()
	return tls.Certificate{Certificate: [][]byte{c.Raw}, PrivateKey: i.key, Leaf: c}
}
