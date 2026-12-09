// Package link is the RSAP mesh transport (PRD-06, W2 subset): one TLS/TCP
// connection between two machines carrying length-prefixed binary frames in
// several priority classes, with request/response correlation, a single
// priority-aware writer, pings and dead-peer detection.
//
// The package does not import internal/pki: callers supply *tls.Config values
// and a PeerName function that extracts the verified machine name.
package link
