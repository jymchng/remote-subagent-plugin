package link

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"net"
	"sync"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// rawPeerBuf is the raw peer socket buffer (small, so a peer that stops reading backs up fast).
var rawPeerBuf = 4096

// rawPeer is a TLS server that speaks the Hello exchange by hand and then lets a test script
// write or withhold arbitrary bytes. Each accepted connection runs script once.
type rawPeer struct {
	ln   net.Listener
	wg   sync.WaitGroup
	quit chan struct{}
}

type rawConn struct {
	*tls.Conn
	R *bufio.Reader
}

func (rc *rawConn) writeFrame(t testing.TB, class meshproto.Class, flags uint8, corr uint64, kind string, body []byte) {
	bp, err := encodeFrame(class, flags, corr, kind, body)
	if err != nil {
		t.Error(err)
		return
	}
	rc.Write(*bp)
	putBuf(bp)
}

func startRawPeer(t testing.TB, cfg *tls.Config, addr string, script func(n int, rc *rawConn)) *rawPeer {
	t.Helper()
	ln, err := tls.Listen("tcp", addr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	p := &rawPeer{ln: ln, quit: make(chan struct{})}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for n := 0; ; n++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.wg.Add(1)
			go func(n int) {
				defer p.wg.Done()
				defer c.Close()
				tc := c.(*tls.Conn)
				if tc.Handshake() != nil {
					return
				}
				if tcp, ok := tc.NetConn().(*net.TCPConn); ok && rawPeerBuf > 0 {
					tcp.SetReadBuffer(rawPeerBuf)
					tcp.SetWriteBuffer(rawPeerBuf)
				}
				rc := &rawConn{Conn: tc, R: bufio.NewReader(tc)}
				hb, _ := json.Marshal(meshproto.Hello{Machine: "bravo", MeshID: testMesh, ProtoMin: meshproto.ProtoMin, ProtoMax: meshproto.ProtoMax})
				rc.writeFrame(t, meshproto.ClassCtrl, 0, 0, meshproto.KindHello, hb)
				if _, err := decodeFrame(rc.R); err != nil {
					return
				}
				script(n, rc)
			}(n)
		}
	}()
	t.Cleanup(p.close)
	return p
}

func (p *rawPeer) addr() string { return p.ln.Addr().String() }

func (p *rawPeer) close() {
	select {
	case <-p.quit:
	default:
		close(p.quit)
	}
	p.ln.Close()
	p.wg.Wait()
}
