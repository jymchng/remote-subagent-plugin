package link

import (
	"context"
	"net"
	"sync/atomic"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// Options.Dialer opens the TCP connection when set (the load test's network shaper rides on it).
func TestDialerOption(t *testing.T) {
	p := newPair(t)
	var used atomic.Int32
	oa := optsFor("alpha")
	oa.Dialer = func(ctx context.Context, addr string) (net.Conn, error) {
		used.Add(1)
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		return struct{ net.Conn }{c}, nil // not a *net.TCPConn: tuneTCP must cope
	}
	a, b := p.connect(t, oa, optsFor("bravo"))
	echoHandlers(b)
	if _, _, err := a.Call(ctxBG(t), meshproto.ClassRPC, "echo", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if used.Load() != 1 {
		t.Fatalf("dialer used %d times, want 1", used.Load())
	}
}
