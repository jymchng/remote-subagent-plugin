package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// Threat review S-4 (P22-R1): a member that relays a message cannot make it look as if it came from
// another machine's session. Before the fix the owner checked only that the claimed origin was a
// known machine and owned the claimed sender, so alpha could deliver to gamma "from" beta's session.
func TestSecurityRelayCannotForgeTheOrigin(t *testing.T) {
	w := newWorld(t, "alpha", "beta", "gamma")
	g := w.start("gamma", nil, false, nil)
	defer g.stop()
	target := ent("gamma", "cccccccc", "carol")
	if err := g.reg.Put(target); err != nil {
		t.Fatal(err)
	}
	betaSess := ent("beta", "bbbbbbbb", "bob")
	if err := g.reg.Put(betaSess); err != nil { // gamma knows beta and its session
		t.Fatal(err)
	}
	alphaSess, _ := entity.MakeID("alpha", "aaaaaaaa")
	deliver := g.m.handleDeliver("alpha") // every frame below arrives on the link from alpha
	send := func(d meshproto.Deliver) error {
		body, _ := json.Marshal(d)
		_, err := deliver(context.Background(), body)
		return err
	}
	forged := meshproto.Deliver{MsgID: "m-1", Seq: 1, From: betaSess.ID, To: target.ID, Line: line("m-1", "from bob?"), Origin: "beta"}

	if err := send(forged); !forbidden(err) {
		t.Fatalf("unsigned relayed frame for origin beta: %v", err)
	}
	signedByAlpha := forged
	signedByAlpha.Sig, signedByAlpha.Cert, _ = w.ids["alpha"].SignFrame(forged.SignedBytes())
	if err := send(signedByAlpha); !forbidden(err) {
		t.Fatalf("frame signed by alpha claiming origin beta: %v", err)
	}
	tampered := forged
	tampered.Sig, tampered.Cert, _ = w.ids["beta"].SignFrame(forged.SignedBytes())
	tampered.Line = line("m-1", "changed by the relay")
	if err := send(tampered); !forbidden(err) {
		t.Fatalf("frame changed after beta signed it: %v", err)
	}
	if n := len(g.lines()); n != 0 {
		t.Fatalf("a forged frame was delivered: %v", g.lines())
	}
	// beta's own signature, relayed unchanged (Hops may grow on the way): delivered
	genuine := forged
	genuine.Sig, genuine.Cert, _ = w.ids["beta"].SignFrame(forged.SignedBytes())
	genuine.Hops = 3
	if err := send(genuine); err != nil {
		t.Fatalf("a genuine relayed frame was refused: %v", err)
	}
	// alpha speaking for itself on its own link needs no signature
	if err := send(meshproto.Deliver{MsgID: "m-2", Seq: 1, From: alphaSess, To: target.ID, Line: line("m-2", "hi"), Origin: "alpha"}); err != nil {
		t.Fatalf("a direct frame was refused: %v", err)
	}
	if n := len(g.lines()); n != 2 {
		t.Fatalf("delivered %d lines, want 2", n)
	}
}

func forbidden(err error) bool {
	var re *link.RemoteError
	if errors.As(err, &re) {
		return re.Code == "forbidden"
	}
	type coder interface{ ErrorCode() string }
	var c coder
	return errors.As(err, &c) && c.ErrorCode() == "forbidden"
}
