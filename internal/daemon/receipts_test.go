package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/router"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// liveBG is a background session of d that listens on its own messaging socket.
func liveBG(t *testing.T, d *Daemon, short, alias string) (entity.Entity, *session) {
	t.Helper()
	id, _ := entity.MakeID(d.cfg.Machine, short)
	e := entity.Entity{ID: id, Machine: d.cfg.Machine, Alias: alias, Role: entity.RoleBG, Label: entity.LabelRemote,
		Status: entity.StatusIdle, SessionID: short + "-0000-4000-8000-000000000000", Socket: filepath.Join(d.cfg.Home, short+".sock")}
	if err := d.Registry.Put(e); err != nil {
		t.Fatal(err)
	}
	return e, listenSession(t, e)
}

func until(t *testing.T, d time.Duration, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(d); !f(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

func idLine(from, id, body string) []byte {
	b, _ := json.Marshal(map[string]any{"msgV": 1, "msg_id": id, "type": "user", "from": "uds:" + from,
		"message": map[string]any{"role": "user", "content": `<cross-session-message from="uds:` + from + `">` + body + `</cross-session-message>`}})
	return b
}

// A burst across the mesh with pacing on: every message arrives once, in order, in a few merged lines; the
// origin learns "written" from the acknowledgement, and "seen" from the owner's transcript when asked.
func TestPacedDeliveryAndReceiptsAcrossTheMesh(t *testing.T) {
	a, b := twoDaemons(t)
	b.Router.SetPacing(router.Pacing{Interval: 300 * time.Millisecond})
	src, _ := liveBG(t, a, "aaaaaaaa", "src")
	dst, sock := liveBG(t, b, "dddddddd", "dst")
	until(t, 10*time.Second, "alpha knows the destination", func() bool { _, ok := a.Registry.ByAlias("dst"); return ok })
	const n = 40
	for i := 0; i < n; i++ {
		if r := a.Router.Handle(context.Background(), string(dst.ID), idLine(src.Socket, fmt.Sprintf("id-%03d", i), fmt.Sprintf("body-%03d.", i))); !strings.Contains(string(r), `"queued"`) {
			t.Fatalf("%s", r)
		}
	}
	state := func(id string) string {
		r := a.msgOp(context.Background(), id, "", 0)
		if len(r.Messages) != 1 {
			return r.Code
		}
		return r.Messages[0].State
	}
	until(t, 20*time.Second, "the last message is written", func() bool { return state(fmt.Sprintf("id-%03d", n-1)) == MsgWritten })
	time.Sleep(50 * time.Millisecond)
	text, lines := "", 0
	for len(sock.lines) > 0 {
		m, err := wire.Parse([]byte(<-sock.lines))
		if err != nil {
			t.Fatal(err)
		}
		text += m.Body
		lines++
	}
	if lines > 10 {
		t.Errorf("%d messages arrived in %d lines: not merged", n, lines)
	}
	at := -1
	for i := 0; i < n; i++ {
		tok := fmt.Sprintf("body-%03d.", i)
		if strings.Count(text, tok) != 1 || strings.Index(text, tok) < at {
			t.Fatalf("%s: %d times, or out of order", tok, strings.Count(text, tok))
		}
		at = strings.Index(text, tok)
	}

	// the model quoting the marker is not the session having been given the message
	dir := filepath.Join(b.cfg.ClaudeHome, "projects", "p")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tr := `{"type":"user","message":{"content":"x <!-- rsap:msg id-000 -->"}}` + "\n" +
		`{"type":"assistant","message":{"content":"x <!-- rsap:msg id-001 -->"}}` + "\n" +
		`{"type":"queue-operation","operation":"enqueue","content":"x <!-- rsap:msg id-002 -->"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, dst.SessionID+".jsonl"), []byte(tr), 0o600); err != nil {
		t.Fatal(err)
	}
	if s := state("id-000"); s != MsgSeen {
		t.Errorf("id-000 is %s, want seen", s)
	}
	if s := state("id-001"); s != MsgWritten {
		t.Errorf("id-001 is %s, want written", s)
	}
	if s := state("id-002"); s != MsgWritten {
		t.Errorf("id-002 is %s, want written: it only waits in Claude Code's queue", s)
	}
	l := a.msgOp(context.Background(), "", "src", 5)
	if len(l.Messages) != 5 || l.Messages[0].MsgID != "id-039" || l.Messages[0].ToAlias != "dst" {
		t.Errorf("--from src -n 5: %+v", l)
	}
	if r := a.msgOp(context.Background(), "nope", "", 0); r.Code != "not_found" {
		t.Errorf("unknown id: %+v", r)
	}
}

// A spooled message whose session turns out to be gone is dropped, and its sender is told.
func TestDroppedMessageIsReportedToItsSender(t *testing.T) {
	a, _ := twoDaemons(t)
	src, sock := liveBG(t, a, "aaaaaaaa", "src")
	// alpha still lists a session that beta does not have: its next registry sync would remove it
	if err := a.Registry.Put(entity.Entity{ID: "beta/dddddddd", Machine: "beta", Alias: "dst", Role: entity.RoleBG, Status: entity.StatusIdle}); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("é", 300)
	a.Router.Handle(context.Background(), "beta/dddddddd", idLine(src.Socket, "id-gone", "<b>"+long))
	m, err := wire.Parse([]byte(sock.next(t)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(m.From, "/@rsap.sock") || m.FromName != "rsap" || !strings.Contains(m.Body, "id-gone") || !strings.Contains(m.Body, "unknown_destination") ||
		!strings.Contains(m.Body, "beta/dddddddd") /* the alias is gone once the sync has run */ || !strings.Contains(m.Body, "&lt;b&gt;é") || strings.Contains(m.Body, long) {
		t.Fatalf("notice: %+v", m)
	}
	r := a.msgOp(context.Background(), "id-gone", "", 0)
	if len(r.Messages) != 1 || r.Messages[0].State != MsgDropped || r.Messages[0].Reason != "unknown_destination" {
		t.Fatalf("%+v", r)
	}
}

func TestNoticesAreBoundedAndNeverWakeASession(t *testing.T) {
	r := newRig(t, nil)
	src, sock := liveBG(t, r.d, "aaaaaaaa", "src")
	for i := 0; i < noticesPerMax+15; i++ {
		r.d.Router.Handle(context.Background(), "mach1/99999999", idLine(src.Socket, fmt.Sprintf("id-%d", i), "x"))
	}
	until(t, 5*time.Second, "the notices", func() bool { return len(sock.lines) >= noticesPerMax })
	time.Sleep(200 * time.Millisecond)
	if n := len(sock.lines); n != noticesPerMax {
		t.Errorf("%d notices, want %d", n, noticesPerMax)
	}
	stopped, _ := liveBG(t, r.d, "bbbbbbbb", "stopped")
	_ = r.d.Registry.SetStatus(stopped.ID, entity.StatusStopped)
	before := r.d.Router.Stats().Wakes
	r.d.Router.Handle(context.Background(), "mach1/99999999", idLine(stopped.Socket, "id-s", "x"))
	time.Sleep(200 * time.Millisecond)
	if n := r.d.Router.Stats().Wakes; n != before {
		t.Error("a stopped session was woken to hear that its message was dropped")
	}
}

func TestReceiptsStore(t *testing.T) {
	now := time.Unix(1000, 0)
	s := newReceipts()
	s.now = func() time.Time { return now }
	s.set("1", "m/a", "m/x", MsgWritten, "")
	s.set("1", "m/a", "m/x", MsgQueued, "") // the acknowledgement overtook the report
	if got := s.find("1"); len(got) != 1 || got[0].State != MsgWritten {
		t.Fatalf("a final state was replaced: %+v", got)
	}
	s.set("1", "m/a", "m/y", MsgQueued, "") // a broadcast: one id, two recipients
	s.drop("m/y", "purged")
	if got := s.find("1"); len(got) != 2 || got[1].State != MsgDropped {
		t.Fatalf("%+v", got)
	}
	now = now.Add(25 * time.Hour)
	s.set("2", "m/a", "m/x", MsgQueued, "")
	if s.find("1") != nil || len(s.order) != 1 || len(s.byID) != 1 {
		t.Fatalf("old receipts kept: %d, %d", len(s.order), len(s.byID))
	}
	for i := 0; i < maxReceipts+10; i++ {
		s.set(fmt.Sprint("n", i), "m/a", "m/x", MsgQueued, "")
	}
	if len(s.order) != maxReceipts {
		t.Fatalf("%d receipts kept, want %d", len(s.order), maxReceipts)
	}
}

// With pacing on, a session's connection is not held open while its message waits for a slot.
func TestPeerSocketDoesNotWaitForTheSlot(t *testing.T) {
	r := newRig(t, nil)
	r.d.Router.SetPacing(router.Pacing{Interval: 2 * time.Second})
	src, _ := liveBG(t, r.d, "aaaaaaaa", "src")
	dst, sock := liveBG(t, r.d, "dddddddd", "dst")
	if !r.d.Peers.Ensure(dst) {
		t.Fatal("no peer socket")
	}
	t0 := time.Now()
	for i := 0; i < 5; i++ {
		if res := sendTo(t, r.d.Peers.SocketFor(dst), string(idLine(src.Socket, fmt.Sprint("id-", i), "x"))); res != "" {
			t.Fatalf("a peer socket answered: %s", res)
		}
	}
	if took := time.Since(t0); took > 1900*time.Millisecond { // sendTo itself reads for 300 ms
		t.Fatalf("five sends took %v", took)
	}
	if got := r.d.receipts.find("id-4"); len(got) != 1 || got[0].State != MsgAccepted {
		t.Fatalf("%+v", got)
	}
	sock.next(t)
	if l := sock.next(t); !strings.Contains(l, "4 messages") {
		t.Fatalf("not merged: %s", l)
	}
}
