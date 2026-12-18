package pki

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
)

// RevocationList is the CA-signed list of revoked machine names AND certificate serials (PRD-04
// P04-R7). Version only grows; a daemon keeps the list with the highest valid version. A name
// blocks the machine from joining or being dialled until unrevoke; a serial blocks one certificate
// for good, so after `--replace` (P04-R8) the OLD certificate stays rejected even though the name
// is in use again. Serials are lowercase hex.
type RevocationList struct {
	Version  int64    `json:"version"` // unix nanoseconds when signed
	Machines []string `json:"machines"`
	Serials  []string `json:"serials,omitempty"`
	Sig      []byte   `json:"sig,omitempty"`
}

var (
	ErrBadRevocation = errors.New("pki: revocation list signature does not verify")
	ErrNoSigner      = errors.New("pki: only the founder (holder of the CA key) can change the revocation list")
)

func (l RevocationList) digest(meshID string) [32]byte {
	ms := append([]string(nil), l.Machines...)
	sort.Strings(ms)
	if len(l.Serials) == 0 { // a list without serials keeps its v1 digest
		b, _ := json.Marshal(struct {
			Mesh     string   `json:"mesh"`
			Version  int64    `json:"version"`
			Machines []string `json:"machines"`
		}{meshID, l.Version, ms})
		return sha256.Sum256(append([]byte("rsap-revoke/1\n"), b...))
	}
	ss := append([]string(nil), l.Serials...)
	sort.Strings(ss)
	b, _ := json.Marshal(struct {
		Mesh     string   `json:"mesh"`
		Version  int64    `json:"version"`
		Machines []string `json:"machines"`
		Serials  []string `json:"serials"`
	}{meshID, l.Version, ms, ss})
	return sha256.Sum256(append([]byte("rsap-revoke/2\n"), b...))
}

// Has reports whether machine is on the list.
func (l RevocationList) Has(machine string) bool {
	for _, m := range l.Machines {
		if m == machine {
			return true
		}
	}
	return false
}

// HasSerial reports whether the certificate serial (lowercase hex) is on the list.
func (l RevocationList) HasSerial(serial string) bool {
	for _, x := range l.Serials {
		if x == serial {
			return true
		}
	}
	return false
}

// SerialHex is the lowercase hex form of a certificate serial, as listed.
func SerialHex(n *big.Int) string { return n.Text(16) }

// VerifyRevocations checks l against the mesh CA of this identity.
func (i *Identity) VerifyRevocations(l RevocationList) error {
	pub, ok := i.ca.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return ErrBadRevocation
	}
	d := l.digest(i.MeshID)
	if !ecdsa.VerifyASN1(pub, d[:], l.Sig) {
		return ErrBadRevocation
	}
	return nil
}

// revokedPath is "" for an identity that was never saved (a joiner before Save): it has no
// directory, and a relative "pki/revoked.json" would name a file in whatever the working directory is.
func (i *Identity) revokedPath() string {
	if i.dir == "" {
		return ""
	}
	return filepath.Join(pkiDir(i.dir), "revoked.json")
}

// errNoDir refuses to store a list for an identity without a directory.
var errNoDir = errors.New("pki: identity has no directory (not saved yet)")

// LoadRevocations reads the stored list; a missing file is an empty list. A list that does not
// verify is ignored (treated as empty) rather than trusted.
func (i *Identity) LoadRevocations() RevocationList {
	p := i.revokedPath()
	if p == "" {
		return RevocationList{}
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return RevocationList{}
	}
	var l RevocationList
	if json.Unmarshal(b, &l) != nil || i.VerifyRevocations(l) != nil {
		return RevocationList{}
	}
	return l
}

// StoreRevocations verifies l and writes it if it is newer than the stored one. It reports
// whether the stored list changed.
func (i *Identity) StoreRevocations(l RevocationList) (bool, error) {
	return i.storeRevocations(l, true)
}

// storeRevocations is StoreRevocations; record says whether to write an audit record (the founder's
// own changes are recorded as revoke/unrevoke instead).
func (i *Identity) storeRevocations(l RevocationList, record bool) (bool, error) {
	if err := i.VerifyRevocations(l); err != nil {
		return false, err
	}
	if i.revokedPath() == "" {
		return false, errNoDir
	}
	if cur := i.LoadRevocations(); cur.Version >= l.Version {
		return false, nil
	}
	b, _ := json.Marshal(l)
	if err := writeFileAtomic(i.revokedPath(), b, 0o644); err != nil {
		return false, err
	}
	if !record {
		return true, nil
	}
	_ = audit.For(i.dir).Record(audit.Event{Op: audit.OpRevocations, Machine: i.Machine, Version: l.Version,
		Count: len(l.Machines), Detail: "revoked: " + strings.Join(l.Machines, ",")})
	return true, nil
}

func (m *Mesh) sign(machines, serials []string) (RevocationList, error) {
	cur := m.Self.LoadRevocations()
	l := RevocationList{Version: m.now().UnixNano(), Machines: machines, Serials: serials}
	if l.Version <= cur.Version {
		l.Version = cur.Version + 1
	}
	d := l.digest(m.meshID)
	sig, err := ecdsa.SignASN1(rand.Reader, m.caKey, d[:])
	if err != nil {
		return l, err
	}
	l.Sig = sig
	return l, nil
}

// Revoke adds machine to the signed list and stores it. The founder itself cannot be revoked.
func (m *Mesh) Revoke(machine string) (RevocationList, error) {
	l, err := m.revoke(machine)
	m.auditList(audit.OpRevoke, machine, l, err)
	return l, err
}

// auditList records a change of the revocation list made on the founder. The actor is the founder
// machine: these run from `rsap mesh revoke|unrevoke|token --replace` there.
func (m *Mesh) auditList(op, machine string, l RevocationList, err error) {
	ev := audit.Event{Op: op, Machine: m.Self.Machine, ActorMachine: m.Self.Machine, Target: clip(machine), Version: l.Version}
	if op == audit.OpRevoke {
		ev.Serials = m.issuedSerials(machine)
	}
	if err != nil {
		ev.Result, ev.Detail = audit.ResultRefused, err.Error()
	}
	_ = audit.For(m.dir).Record(ev)
}

func (m *Mesh) revoke(machine string) (RevocationList, error) {
	if !entityValid(machine) {
		return RevocationList{}, ErrBadMachine
	}
	if machine == m.Self.Machine {
		return RevocationList{}, fmt.Errorf("pki: %q is the founder and cannot be revoked", machine)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Repeat until a pass finds nothing to add: the daemon may sign a renewal for this machine while
	// this runs (`rsap mesh revoke` is another process), and that certificate must be listed too.
	for try := 0; ; try++ {
		if try == 10 { // the stored list does not read back: do not spin
			return RevocationList{}, errors.New("pki: the revocation list could not be stored")
		}
		cur := m.Self.LoadRevocations()
		machines, serials := cur.Machines, append([]string(nil), cur.Serials...)
		changed := false
		if !cur.Has(machine) {
			machines = append(append([]string(nil), machines...), machine)
			changed = true
		}
		for _, s := range m.issuedSerials(machine) {
			if !cur.HasSerial(s) {
				serials = append(serials, s)
				changed = true
			}
		}
		if !changed {
			return cur, nil
		}
		l, err := m.sign(machines, serials)
		if err != nil {
			return l, err
		}
		if _, err := m.Self.storeRevocations(l, false); err != nil {
			return l, err
		}
	}
}

// Unrevoke removes machine from the list so it may join (or be dialled) again.
func (m *Mesh) Unrevoke(machine string) (RevocationList, error) {
	l, err := m.unrevoke(machine)
	m.auditList(audit.OpUnrevoke, machine, l, err)
	return l, err
}

func (m *Mesh) unrevoke(machine string) (RevocationList, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.Self.LoadRevocations()
	if !cur.Has(machine) {
		return cur, nil
	}
	var rest []string
	for _, n := range cur.Machines {
		if n != machine {
			rest = append(rest, n)
		}
	}
	l, err := m.sign(rest, cur.Serials) // serials stay: the old certificate is dead for good
	if err != nil {
		return l, err
	}
	_, err = m.Self.storeRevocations(l, false)
	return l, err
}

// Replace lifts the name block for `machine` so it can be joined again with a new certificate
// (P04-R8). Its old certificate serial is on the list already (Revoke recorded it), so the old
// certificate stays rejected. It is Unrevoke by another name that refuses a machine that was not
// revoked, so `--replace` cannot be used to take over a live machine's name.
func (m *Mesh) Replace(machine string) (RevocationList, error) {
	m.mu.Lock()
	cur := m.Self.LoadRevocations()
	m.mu.Unlock()
	if !cur.Has(machine) {
		err := fmt.Errorf("pki: %q is not revoked; revoke it first (`rsap mesh revoke %s`)", machine, machine)
		m.auditList(audit.OpReplace, machine, cur, err)
		return cur, err
	}
	l, err := m.unrevoke(machine)
	m.auditList(audit.OpReplace, machine, l, err)
	return l, err
}

// issuedSerials are the serials (lowercase hex) of the certificates issued for machine.
func (m *Mesh) issuedSerials(machine string) []string {
	all, err := m.readIssued()
	if err != nil {
		return nil
	}
	return all[machine]
}
