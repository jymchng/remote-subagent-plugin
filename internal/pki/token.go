package pki

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
)

// ErrBadToken is returned by ParseToken for malformed tokens.
var ErrBadToken = errors.New("pki: malformed join token")

var b64 = base64.RawURLEncoding

// Token is a parsed join token. Its formatting never prints the secret.
type Token struct {
	MeshID        string
	Seeds         []string
	Secret        []byte // bearer secret, 32 bytes
	CAFingerprint string // hex SHA-256 of the CA certificate DER
}

// Format redacts the secret for every verb.
func (t Token) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "pki.Token{mesh_id=%s seeds=%v ca=%s secret=<redacted>}", t.MeshID, t.Seeds, t.CAFingerprint)
}

// String implements fmt.Stringer without the secret.
func (t Token) String() string { return fmt.Sprint(t) }

// Encode renders the wire form
// rsap1.<mesh_id>.<b64url(json seeds)>.<b64url secret>.<ca fingerprint>.
// The result contains the secret by design: hand it only to the joining operator.
func (t Token) Encode() string {
	seeds, _ := json.Marshal(append([]string{}, t.Seeds...))
	return "rsap1." + t.MeshID + "." + b64.EncodeToString(seeds) + "." + b64.EncodeToString(t.Secret) + "." + t.CAFingerprint
}

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

// ParseToken parses and validates the syntax of a join token. Errors never echo the input.
func ParseToken(s string) (Token, error) {
	parts := strings.Split(strings.TrimSpace(s), ".")
	if len(parts) != 5 || parts[0] != "rsap1" || !isHex(parts[1], 32) || !isHex(parts[4], 64) {
		return Token{}, ErrBadToken
	}
	seedsJSON, err := b64.DecodeString(parts[2])
	if err != nil {
		return Token{}, ErrBadToken
	}
	var seeds []string
	if err := json.Unmarshal(seedsJSON, &seeds); err != nil {
		return Token{}, ErrBadToken
	}
	secret, err := b64.DecodeString(parts[3])
	if err != nil || len(secret) != 32 {
		return Token{}, ErrBadToken
	}
	return Token{MeshID: parts[1], Seeds: seeds, Secret: secret, CAFingerprint: parts[4]}, nil
}

type tokenRecord struct {
	Hash    string    `json:"hash"` // hex sha256(secret): the only thing the signer keeps
	Expires time.Time `json:"expires"`
	Uses    int       `json:"uses"`
}

type tokenFile struct {
	Tokens []tokenRecord `json:"tokens"`
}

func (m *Mesh) tokensPath() string { return filepath.Join(pkiDir(m.dir), "tokens.json") }

func (m *Mesh) readTokens() (tokenFile, error) {
	var tf tokenFile
	b, err := readKeyFile(m.tokensPath())
	if errors.Is(err, os.ErrNotExist) {
		return tf, nil
	}
	if err != nil {
		return tf, err
	}
	if err := json.Unmarshal(b, &tf); err != nil {
		return tf, errors.New("pki: bad tokens.json")
	}
	return tf, nil
}

func (m *Mesh) writeTokens(tf tokenFile) error {
	b, err := json.Marshal(tf)
	if err != nil {
		return err
	}
	return writeFileAtomic(m.tokensPath(), b, 0o600)
}

// NewToken mints a join token valid for ttl and uses successful joins (P04-R3).
// Only sha256(secret), the expiry and the remaining uses are stored.
func (m *Mesh) NewToken(ttl time.Duration, uses int, seeds []string) (string, error) {
	if ttl <= 0 || uses < 1 {
		return "", errors.New("pki: token ttl and uses must be positive")
	}
	secret := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, secret); err != nil {
		return "", err
	}
	h := sha256.Sum256(secret)
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	tf, err := m.readTokens()
	if err != nil {
		return "", err
	}
	kept := tf.Tokens[:0]
	for _, r := range tf.Tokens { // drop spent and expired records
		if r.Uses > 0 && now.Before(r.Expires) {
			kept = append(kept, r)
		}
	}
	tf.Tokens = append(kept, tokenRecord{Hash: hex.EncodeToString(h[:]), Expires: now.Add(ttl), Uses: uses})
	if err := m.writeTokens(tf); err != nil {
		return "", err
	}
	// never the secret, nor its hash: only how many joins it allows and until when
	_ = audit.For(m.dir).Record(audit.Event{Op: audit.OpToken, Machine: m.Self.Machine, ActorMachine: m.Self.Machine,
		Count: uses, Detail: "valid until " + now.Add(ttl).UTC().Format(time.RFC3339)})
	tok := Token{MeshID: m.meshID, Seeds: seeds, Secret: secret, CAFingerprint: m.CAFingerprint()}
	enc := tok.Encode()
	clear(secret) // P22-R4: the encoded string is what the operator gets; no other copy is kept
	return enc, nil
}

// consumeToken checks secret against every stored record without early exit and,
// when one is valid (match, unexpired, uses left) and commit is true, spends a use.
// The same work is done for wrong, expired and used tokens. Caller holds m.mu.
func (m *Mesh) consumeToken(secret []byte, commit bool) (bool, error) {
	tf, err := m.readTokens()
	if err != nil {
		return false, err
	}
	h := sha256.Sum256(secret)
	hh := []byte(hex.EncodeToString(h[:]))
	now := m.now()
	hit := -1
	for i, r := range tf.Tokens {
		match := subtle.ConstantTimeCompare(hh, []byte(r.Hash)) == 1
		live := r.Uses > 0 && now.Before(r.Expires)
		if match && live && hit < 0 {
			hit = i
		}
	}
	if hit >= 0 && commit {
		tf.Tokens[hit].Uses--
		if err := m.writeTokens(tf); err != nil {
			return false, err
		}
	}
	return hit >= 0, nil
}

// issued.json maps machine name -> serials (lowercase hex), oldest first, of the certificates the
// founder signed for it, so `revoke` can list them as well as the name (P04-R7). All of them are
// kept, not only the newest: after a renewal the previous certificate is still valid for a while.

// serialList reads a single serial too, which is what issued.json held before renewal existed.
type serialList []string

func (l *serialList) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*l = serialList{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(l))
}

func (m *Mesh) issuedPath() string { return filepath.Join(pkiDir(m.dir), "issued.json") }

func (m *Mesh) readIssued() (map[string]serialList, error) {
	out := map[string]serialList{}
	b, err := os.ReadFile(m.issuedPath())
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, errors.New("pki: bad issued.json")
	}
	return out, nil
}

// recordIssued is called with m.mu held (HandleJoin, HandleRenew).
func (m *Mesh) recordIssued(machine, serial string) error {
	cur, err := m.readIssued()
	if err != nil {
		return err
	}
	if !slices.Contains(cur[machine], serial) {
		cur[machine] = append(cur[machine], serial)
	}
	b, _ := json.Marshal(cur)
	return writeFileAtomic(m.issuedPath(), b, 0o600)
}
