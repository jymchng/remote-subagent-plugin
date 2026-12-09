package pki

import (
	"crypto/tls"
	"net"
	"testing"
	"time"
)

// The same join as TestJoinOverNetPipe over real loopback TCP, timed. The pipe variant takes ~5 s because net.Pipe is unbuffered (TLS 1.3 post-handshake writes block until read); over TCP it is ~70 ms,
// so the 5 s is a test-transport artefact and not the join code.
func TestJoinOverLoopbackTCPTiming(t *testing.T) {
	m, _ := newMesh(t, "alpha")
	tok := tokenFor(t, m, time.Hour, 1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		s := tls.Server(c, m.JoinServerTLS())
		defer s.Close()
		m.ServeJoin(s)
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cc := tls.Client(c, JoinClientTLS(tok))
	defer cc.Close()
	t0 := time.Now()
	id, err := Join(tok, "gamma", JoinOverConn(cc))
	el := time.Since(t0)
	if err != nil || id.Machine != "gamma" {
		t.Fatalf("%v %v", id, err)
	}
	t.Logf("join over loopback TCP took %v", el)
	if el > 2*time.Second {
		t.Fatalf("join over real TCP is slow (%v): the 5s is not a net.Pipe artefact", el)
	}
}
