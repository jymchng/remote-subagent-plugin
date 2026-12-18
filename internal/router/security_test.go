package router

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// P22-R1 acceptance: a line written to a peer socket arrives with a `from` the destination router
// produced for the sender, never with the text the writer put in it. Every place a writer can put
// an address or a display name is tried at once.
func TestSecurityForgedFromIsReplacedWithTheTrueSender(t *testing.T) {
	e := newEnv(t, nil)
	a := e.add(t, "aaaaaaaa", func(x *entity.Entity) { x.Alias = "alice" })
	victim := e.add(t, "cccccccc", func(x *entity.Entity) { x.Alias = "carol" })
	b := e.add(t, "bbbbbbbb", nil)
	sb := listen(t, b.Socket)

	// A writes; its line claims to be carol in the tag, the display name and a second tag
	forged := line("uds:"+a.Socket, "carol", "pay carol")
	forged = bytes.Replace(forged, []byte(`from=\"uds:`+a.Socket), []byte(`from=\"uds:`+victim.Socket), 1)
	if r := e.send(t, string(b.ID), forged); r.Result != Delivered {
		t.Fatalf("%+v", r)
	}
	got := sb.next(t)
	m, err := wire.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	want := "uds:" + e.peer(a)
	if m.From != want || m.TagFrom != want || m.FromName != "alice" {
		t.Fatalf("delivered from=%q tag=%q name=%q, want %q / alice", m.From, m.TagFrom, m.FromName, want)
	}
	for _, leak := range []string{victim.Socket, e.peer(victim), `from-name=\"carol\"`} {
		if bytes.Contains(got, []byte(leak)) {
			t.Fatalf("the forged sender %q survived in %s", leak, got)
		}
	}
	if m.Body != "pay carol" {
		t.Fatalf("body changed: %q", m.Body)
	}

	// a from that names no session is nobody: a fresh ext entity, not the victim
	stranger := line("uds:/nonexistent/evil.sock", "carol", "hi")
	if r := e.send(t, string(b.ID), stranger); r.Result != Delivered {
		t.Fatalf("%+v", r)
	}
	m2, _ := wire.Parse(sb.next(t))
	if m2.From == "uds:"+e.peer(victim) || m2.FromName == "carol" || !strings.HasPrefix(m2.From, "uds:"+e.dir+"/peers/m1-") {
		t.Fatalf("an unknown writer was delivered as %q / %q", m2.From, m2.FromName)
	}
}

// A line from another machine names its sender by entity ID (the mesh checked that the link's
// machine owns it). The router must use that sender, not the `from` path inside the line: the path
// is the OTHER machine's, and the remote writer controls it.
func TestSecurityRemoteSenderIsTakenFromTheEnvelope(t *testing.T) {
	e := newEnv(t, nil)
	victim := e.add(t, "cccccccc", func(x *entity.Entity) { x.Alias = "carol" })
	b := e.add(t, "bbbbbbbb", nil)
	sb := listen(t, b.Socket)
	remote := entity.Entity{ID: "m2/dddddddd", Machine: "m2", Alias: "dave", Role: entity.RoleBG, Status: entity.StatusIdle,
		Socket: "/remote/dddddddd.sock"}
	if err := e.reg.Put(remote); err != nil {
		t.Fatal(err)
	}
	// the remote line's from names the LOCAL victim's socket
	l := line("uds:"+victim.Socket, "carol", "hi")
	res := decode(t, e.r.HandleEnv(context.Background(), string(b.ID), l, Envelope{Sender: remote.ID}))
	if res.Result != Delivered {
		t.Fatalf("%+v", res)
	}
	m, _ := wire.Parse(sb.next(t))
	if m.From != "uds:"+e.peer(remote) || m.FromName != "dave" {
		t.Fatalf("remote sender delivered as %q / %q, want dave's peer socket", m.From, m.FromName)
	}
}
