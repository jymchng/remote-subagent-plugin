// Package pki implements the RSAP mesh certificate authority, join tokens, the
// join protocol and the mutual-TLS configurations used between machines.
//
// Join design decision: the token secret is a bearer secret. The signer stores
// only sha256(secret) (plus expiry and remaining uses) in pki/tokens.json. The
// joiner sends the secret inside a TLS connection whose server certificate
// chain is pinned by the CA fingerprint embedded in the token (JoinClientTLS),
// and the signer compares sha256(secret) against the stored hash in constant
// time. An HMAC proof is not used because it would require the signer to keep
// the secret itself. The join call therefore MUST run over JoinServerTLS /
// JoinClientTLS. Wrong, expired and already-used tokens all yield
// ErrJoinRejected with identical text, and the same work is done in each case.
//
// The joiner generates its private key locally; the key never leaves it.
//
// No function in this package puts key material or a token secret into an
// error string or a String/GoString/Format output.
package pki
