package pki

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// FuzzParseToken: the join-token parser (P20-R4) never panics, rejects with ErrBadToken only (so an
// error can never echo the secret), never prints the secret, and what it accepts encodes back to a
// token that parses to the same value.
func FuzzParseToken(f *testing.F) {
	secret := bytes.Repeat([]byte{0xab}, 32)
	good := Token{MeshID: strings.Repeat("0f", 16), Seeds: []string{"10.0.0.1:7443", "[::1]:7443"}, Secret: secret,
		CAFingerprint: strings.Repeat("9e", 32)}.Encode()
	for _, s := range []string{
		good, " " + good + "\n", strings.Replace(good, "rsap1", "rsap2", 1), good + ".x", good[:len(good)-1],
		strings.ToUpper(good), "rsap1....", "", ".", "rsap1." + strings.Repeat("0", 32) + ".bnVsbA." + base64.RawURLEncoding.EncodeToString(secret) + "." + strings.Repeat("0", 64),
		"rsap1." + strings.Repeat("0", 32) + ".W10." + base64.RawURLEncoding.EncodeToString(secret[:31]) + "." + strings.Repeat("0", 64),
		"rsap1." + strings.Repeat("0", 32) + ".WyJcdTAwMDAiLDEsInjvv70iXQ." + base64.RawURLEncoding.EncodeToString(secret) + "." + strings.Repeat("0", 64),
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		tok, err := ParseToken(s)
		if err != nil {
			if !errors.Is(err, ErrBadToken) || err.Error() != ErrBadToken.Error() {
				t.Fatalf("error %q is not the bare ErrBadToken", err)
			}
			return
		}
		if len(tok.Secret) != 32 || len(tok.MeshID) != 32 || len(tok.CAFingerprint) != 64 {
			t.Fatalf("accepted a token with wrong field sizes: %d %d %d", len(tok.Secret), len(tok.MeshID), len(tok.CAFingerprint))
		}
		// the secret in any encoding, unless that text is also in a public field (all-zero inputs)
		public := fmt.Sprint(tok.MeshID, tok.Seeds, tok.CAFingerprint)
		for _, enc := range []string{base64.RawURLEncoding.EncodeToString(tok.Secret), fmt.Sprintf("%x", tok.Secret), string(tok.Secret)} {
			if strings.Contains(public, enc) {
				continue
			}
			for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
				if out := fmt.Sprintf(verb, tok); strings.Contains(out, enc) {
					t.Fatalf("%s prints the secret: %s", verb, out)
				}
			}
		}
		back, err := ParseToken(tok.Encode())
		if err != nil {
			t.Fatalf("Encode of an accepted token does not parse: %v", err)
		}
		if back.MeshID != tok.MeshID || back.CAFingerprint != tok.CAFingerprint || !bytes.Equal(back.Secret, tok.Secret) || !slices.Equal(back.Seeds, tok.Seeds) {
			t.Fatalf("round trip changed the token: %v -> %v", tok, back)
		}
	})
}
