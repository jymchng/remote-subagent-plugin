package mesh

import (
	"context"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

func (n *node) conn(peer string) *link.Conn {
	n.m.mu.RLock()
	defer n.m.mu.RUnlock()
	if ps := n.m.peers[peer]; ps != nil {
		return ps.conn
	}
	return nil
}

// When both machines dial each other, the link that loses the tie-break must still answer the
// calls already sent on it: before, it was closed at once, and a spawn in flight on it came back
// "ambiguous" (seen in the release run of v2.5.0, TestRemoteSpawnIsAuditedWithTheCallingMachine).
func TestDuplicateLinkKeepsCallsInFlight(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a := w.start("alpha", nil, true, nil)
	b := w.start("beta", []Peer{{Machine: "alpha", Addr: a.listenOn}}, true, nil) // beta initiates
	t.Cleanup(func() { a.stop(); b.stop() })
	eventually(t, 10*time.Second, "link up", func() bool { return a.conn("beta") != nil && b.conn("alpha") != nil })
	first := b.conn("alpha")
	if !first.Initiator() {
		t.Fatal("beta should have initiated the first link")
	}
	const slow = "test.slow"
	a.conn("beta").Handle(slow, func(context.Context, []byte) ([]byte, error) {
		time.Sleep(700 * time.Millisecond)
		return []byte("done"), nil
	})
	type res struct {
		body string
		err  error
	}
	got := make(chan res, 1)
	go func() {
		_, body, err := first.Call(context.Background(), meshproto.ClassCtrl, slow, nil)
		got <- res{string(body), err}
	}()
	time.Sleep(100 * time.Millisecond) // the call is in flight on beta's link
	// alpha dials beta: alpha < beta, so this link wins on both sides and beta's is retired
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, err := link.Dial(ctx, b.listenOn, a.m.cfg.ClientTLS("beta"), a.m.linkOptions())
	if err != nil {
		t.Fatal(err)
	}
	a.m.linkUp(ctx, c, false)
	eventually(t, 5*time.Second, "both sides switched to alpha's link", func() bool {
		ac, bc := a.conn("beta"), b.conn("alpha")
		return ac == c && bc != nil && bc != first
	})
	select {
	case r := <-got:
		if r.err != nil || r.body != "done" {
			t.Fatalf("the call in flight on the retired link was lost: %q %v", r.body, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no answer")
	}
	select {
	case <-first.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the retired link was never closed")
	}
	if len(a.m.Peers()) != 1 || len(b.m.Peers()) != 1 {
		t.Fatalf("peers after retirement: %v %v", a.m.Peers(), b.m.Peers())
	}
}
