package pki

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
)

// Signed frames (PRD-07, W3). A machine that forwards another machine's registry frame (relay) can
// be lied to or can lie; the origin therefore signs each frame with its own mesh leaf key and
// carries its certificate. A receiver verifies, WITHOUT trusting whoever relayed the frame:
//
//   - the certificate chains to the mesh CA (so it is a mesh member's),
//   - it names the machine the frame claims to be from,
//   - neither the machine nor the certificate serial is on the signed revocation list,
//   - the signature over the frame's canonical bytes verifies with the certificate's key.
//
// Direct frames do not need this (the mTLS link already proves the sender); it is for frames that
// arrive through a third machine. Any mesh member that holds a key for the claimed machine could
// sign, which is exactly the set the CA vouches for (D15).

// ErrBadFrame is returned for every verification failure of a signed frame.
var ErrBadFrame = errors.New("pki: signed frame does not verify")

// frameDigest binds the signature to this mesh, the claimed machine and the exact payload.
func frameDigest(meshID, machine string, payload []byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("rsap-frame/1\n"))
	h.Write([]byte(meshID))
	h.Write([]byte{0})
	h.Write([]byte(machine))
	h.Write([]byte{0})
	h.Write(payload)
	var d [32]byte
	copy(d[:], h.Sum(nil))
	return d
}

// SignFrame signs payload as this machine. It returns the signature and this machine's
// certificate (DER) for the receiver to verify against.
func (i *Identity) SignFrame(payload []byte) (sig, certDER []byte, err error) {
	d := frameDigest(i.MeshID, i.Machine, payload)
	sig, err = ecdsa.SignASN1(rand.Reader, i.key, d[:])
	if err != nil {
		return nil, nil, err
	}
	return sig, i.cert().Raw, nil
}

// VerifyFrame checks that payload was signed by `machine`, a member of this mesh that is not
// revoked (by name or by certificate serial).
func (i *Identity) VerifyFrame(machine string, payload, sig, certDER []byte) error {
	if machine == "" || len(sig) == 0 || len(certDER) == 0 {
		return fmt.Errorf("%w: unsigned", ErrBadFrame)
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBadFrame, err)
	}
	if _, err := verifyMeshPeer([]*x509.Certificate{cert}, i.pool(), i.MeshID, machine, x509.ExtKeyUsageClientAuth, i.now()); err != nil {
		return fmt.Errorf("%w: %v", ErrBadFrame, err)
	}
	if l := i.LoadRevocations(); l.Has(machine) || l.HasSerial(SerialHex(cert.SerialNumber)) {
		return fmt.Errorf("%w: %s's certificate is revoked", ErrBadFrame, machine)
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return fmt.Errorf("%w: unsupported key", ErrBadFrame)
	}
	d := frameDigest(i.MeshID, machine, payload)
	if !ecdsa.VerifyASN1(pub, d[:], sig) {
		return fmt.Errorf("%w: bad signature", ErrBadFrame)
	}
	return nil
}
