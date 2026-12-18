package router

import (
	"context"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// Threat review S-2: a line from another machine whose sender this registry does not hold (not
// synced yet, or an ext sender, which is never replicated) must not be attributed to the local
// session its `from` path names. It is delivered from the peer socket of the sender ID the mesh
// vouched for. A sender ID that claims this machine, or does not parse, is refused.
func TestSecurityUnknownRemoteSenderIsNotGuessedFromThePath(t *testing.T) {
	e := newEnv(t, nil)
	victim := e.add(t, "cccccccc", func(x *entity.Entity) { x.Alias = "carol" })
	b := e.add(t, "bbbbbbbb", nil)
	sb := listen(t, b.Socket)
	l := line("uds:"+victim.Socket, "carol", "hi")
	res := decode(t, e.r.HandleEnv(context.Background(), string(b.ID), l, Envelope{Sender: "m2/eeeeeeee"}))
	if res.Result != Delivered {
		t.Fatalf("result %+v", res)
	}
	m, _ := wire.Parse(sb.next(t))
	remote := entity.Entity{ID: "m2/eeeeeeee", Machine: "m2"}
	if m.From != "uds:"+e.peer(remote) || m.TagFrom != m.From || m.FromName != "m2/eeeeeeee" {
		t.Fatalf("unknown remote sender delivered as from=%q tag=%q name=%q", m.From, m.TagFrom, m.FromName)
	}
	for _, bad := range []entity.ID{"m1/dddddddd", "garbage"} {
		res := decode(t, e.r.HandleEnv(context.Background(), string(b.ID), l, Envelope{Sender: bad}))
		if res.Result != Malformed {
			t.Fatalf("sender %q: %+v, want malformed", bad, res)
		}
	}
}
