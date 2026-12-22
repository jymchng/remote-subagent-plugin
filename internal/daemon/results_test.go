package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// transcript appends to what a session of d has said.
func transcript(t *testing.T, chome string, e entity.Entity, lines ...string) {
	t.Helper()
	dir := filepath.Join(chome, "projects", "-p")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, e.SessionID+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
}

func turn(answer string) []string {
	return []string{`{"type":"user","message":{"content":"go"}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"` + answer + `"}]}}`, `{"type":"system","subtype":"turn_duration"}`}
}

func bodyOf(t *testing.T, line string) string {
	t.Helper()
	m, err := wire.Parse([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	return m.Body
}

func silent(t *testing.T, s *session, d time.Duration) {
	t.Helper()
	select {
	case l := <-s.lines:
		t.Fatalf("unexpected message: %s", l)
	case <-time.After(d):
	}
}

// The parent hears of the first turn once; with "every", of each.
func TestParentIsTold(t *testing.T) {
	r := newRig(t, nil)
	<-r.d.settled // the first reconcile marks sessions the fake claude does not list as gone
	parent, ps := liveBG(t, r.d, "aaaaaaaa", "boss")
	child, _ := liveBG(t, r.d, "bbbbbbbb", "worker")
	if r.d.watchSpawn(child.ID, "", "", false) || r.d.watchSpawn(child.ID, parent.ID, hook.NotifyOff, false) || r.d.watchSpawn(child.ID, parent.ID, hook.NotifyAuto, true) {
		t.Fatal("somebody will be told who should not")
	}
	if !r.d.watchSpawn(child.ID, parent.ID, hook.NotifyAuto, false) {
		t.Fatal("the parent will not be told")
	}
	silent(t, ps, 200*time.Millisecond)
	transcript(t, r.cfg.ClaudeHome, child, turn("forty-two")...)
	if got := bodyOf(t, ps.next(t)); !strings.Contains(got, "[RSAP] worker (mach1/bbbbbbbb), a session you started, has finished its turn. It said:\nforty-two") {
		t.Fatalf("told: %s", got)
	}
	transcript(t, r.cfg.ClaudeHome, child, turn("more")...)
	silent(t, ps, 300*time.Millisecond)

	r.d.watchSpawn(child.ID, parent.ID, hook.NotifyEvery, true) // turn 1 was in the reply
	if got := bodyOf(t, ps.next(t)); !strings.Contains(got, "more") {
		t.Fatalf("told: %s", got)
	}
	transcript(t, r.cfg.ClaudeHome, child, turn(strings.Repeat("y", 3*maxNoticeText))...)
	if got := bodyOf(t, ps.next(t)); !strings.Contains(got, "rsap result worker") || len(got) > maxNoticeText+400 {
		t.Fatalf("a long answer: %d bytes", len(got))
	}
}

// A permission prompt is told once, with what to do, and the answer still follows.
func TestParentIsToldOfADialog(t *testing.T) {
	old := dialogPoll
	dialogPoll = 20 * time.Millisecond
	t.Cleanup(func() { dialogPoll = old })
	r := newRig(t, nil)
	<-r.d.settled // the first reconcile marks sessions the fake claude does not list as gone
	parent, ps := liveBG(t, r.d, "aaaaaaaa", "boss")
	child, _ := liveBG(t, r.d, "bbbbbbbb", "worker")
	lines := turn("allowed")
	transcript(t, r.cfg.ClaudeHome, child, lines[0])
	file := filepath.Join(r.cfg.ClaudeHome, "sessions", "1.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"pid":1,"kind":"bg","status":"waiting","waitingFor":"permission prompt","sessionId":"`+child.SessionID+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	r.d.watchSpawn(child.ID, parent.ID, "", false)
	if got := bodyOf(t, ps.next(t)); !strings.Contains(got, "permission prompt") || !strings.Contains(got, "claude attach bbbbbbbb") {
		t.Fatalf("told: %s", got)
	}
	silent(t, ps, 300*time.Millisecond)
	transcript(t, r.cfg.ClaudeHome, child, lines[1:]...)
	if got := bodyOf(t, ps.next(t)); !strings.Contains(got, "allowed") {
		t.Fatalf("told: %s", got)
	}
}

// What is still to be told survives a restart of the daemon, and a stop of either session ends it.
func TestToldAfterARestart(t *testing.T) {
	r := newRig(t, nil)
	<-r.d.settled // the first reconcile marks sessions the fake claude does not list as gone
	parent, _ := liveBG(t, r.d, "aaaaaaaa", "boss")
	child, _ := liveBG(t, r.d, "bbbbbbbb", "worker")
	other, _ := liveBG(t, r.d, "cccccccc", "other")
	r.d.watchSpawn(child.ID, parent.ID, "", false)
	r.d.watchSpawn(other.ID, parent.ID, "", false)
	r.d.notify.stopped(other.ID)
	r.d.Close()

	d, err := New(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	<-d.settled
	for _, e := range []entity.Entity{parent, child} { // `claude agents` of the fake does not list them
		_ = d.Registry.Update(e.ID, func(x *entity.Entity) { x.Status, x.Socket = entity.StatusIdle, e.Socket })
	}
	ps := listenSession(t, parent)
	d.notify.mu.Lock()
	n := len(d.notify.todo)
	d.notify.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d to tell after the restart, want 1", n)
	}
	transcript(t, r.cfg.ClaudeHome, child, turn("still here")...)
	if got := bodyOf(t, ps.next(t)); !strings.Contains(got, "still here") {
		t.Fatalf("told: %s", got)
	}
	until(t, 5*time.Second, "nothing is left to tell", func() bool {
		b, _ := os.ReadFile(d.notify.path)
		return string(b) == "{}"
	})
	d.notify.add(child.ID, watch{Parent: parent.ID, After: 1})
	d.notify.stopped(parent.ID)
	d.notify.mu.Lock()
	defer d.notify.mu.Unlock()
	if len(d.notify.todo) != 0 {
		t.Fatal("a stopped parent would be woken")
	}
}

// Results and waiting work the same for a session of another machine.
func TestResultAcrossTheMesh(t *testing.T) {
	a, b := twoDaemons(t)
	<-a.settled
	<-b.settled
	far, _ := liveBG(t, b, "dddddddd", "far")
	near, ns := liveBG(t, a, "aaaaaaaa", "near")
	until(t, 10*time.Second, "alpha knows the session", func() bool { _, ok := a.Registry.ByAlias("far"); return ok })
	ctx := context.Background()
	if r := a.resultOp(ctx, "far", 0, 0, 0); r.Code != "" || r.State != spawn.TurnWorking || r.Finished() {
		t.Fatalf("%+v", r)
	}
	go func() { time.Sleep(300 * time.Millisecond); transcript(t, b.cfg.ClaudeHome, far, turn("from afar")...) }()
	t0 := time.Now()
	w := a.waitOp(ctx, []string{"near", "@far"}, true, 30*time.Second)
	if len(w.Results) != 2 || w.Results[1].Text != "from afar" || w.Results[1].State != spawn.TurnDone || w.Results[0].State != spawn.TurnWorking || w.Results[0].Code != "" {
		t.Fatalf("%+v", w)
	}
	if time.Since(t0) > 15*time.Second {
		t.Fatal("waiting for any one waited for all")
	}
	w = a.waitOp(ctx, []string{"near", "far", "nobody"}, false, 500*time.Millisecond)
	if w.Results[0].Finished() || w.Results[1].Text != "from afar" || w.Results[2].Code != "not_found" {
		t.Fatalf("%+v", w)
	}

	// The machine of the session tells a parent on the other one, in the session's name and without a receipt.
	until(t, 10*time.Second, "beta knows the parent", func() bool { _, ok := b.Registry.ByAlias("near"); return ok })
	if !b.watchSpawn(far.ID, near.ID, "", false) {
		t.Fatal("the parent will not be told")
	}
	l := ns.next(t)
	if got := bodyOf(t, l); !strings.Contains(got, "far (beta/dddddddd), a session you started, has finished its turn. It said:\nfrom afar") || !strings.Contains(l, `from-name=\"far\"`) {
		t.Fatalf("told: %s", l)
	}
	time.Sleep(300 * time.Millisecond) // the acknowledgement
	if r := b.msgOp(ctx, "", "far", 5); len(r.Messages) != 0 {
		t.Fatalf("the session has a receipt for a message it did not send: %+v", r.Messages)
	}
}
