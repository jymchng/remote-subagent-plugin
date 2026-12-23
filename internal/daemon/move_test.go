package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// mover is an idle session of the fake claude on alpha, in a directory with one file.
func mover(t *testing.T, a, b *Daemon, notify string, parent entity.ID) entity.Entity {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "job")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	<-a.settled
	<-b.settled
	res, err := spawnerAdapter{a}.Spawn(context.Background(), hook.SpawnRequest{Kind: hook.KindLocal, Alias: "nomad", Mode: "plan", Task: "first", Cwd: dir, Wait: 10 * time.Second, Parent: parent, Notify: notify})
	if err != nil {
		t.Fatal(err)
	}
	until(t, 10*time.Second, "beta knows the session, idle", func() bool {
		e, ok := b.Registry.ByAlias("nomad")
		return ok && e.ID == res.ID && e.Status == entity.StatusIdle
	})
	e, _ := a.Registry.Get(res.ID)
	return *e
}

func transcriptOf(d *Daemon, session string) string {
	b, _ := os.ReadFile(d.Spawner.Transcript(session))
	return string(b)
}

// Messages sent from both machines while the session moves all reach it, once.
func TestMoveLosesNoMessage(t *testing.T) {
	t.Setenv("FAKE_LISTEN", "1")
	a, b := twoDaemons(t)
	e := mover(t, a, b, hook.NotifyOff, "")
	srcs := map[string]*Daemon{"aaaaaaaa": a, "bbbbbbbb": b}
	from := map[string]entity.Entity{}
	for s, d := range srcs {
		from[s], _ = liveBG(t, d, s, "src-"+s[:1])
	}
	stop, sent := make(chan struct{}), make(chan int, 2)
	for s, d := range srcs {
		go func() {
			n := 0
			for {
				select {
				case <-stop:
					sent <- n
					return
				case <-time.After(60 * time.Millisecond):
				}
				// Only from the moment it is stopped: before that, a message makes it busy, and it would not move.
				if cur, ok := a.Registry.Get(e.ID); ok && cur.Status != entity.StatusStopped {
					continue
				}
				id := fmt.Sprintf("%s-%03d", s, n)
				r := string(d.Router.Handle(context.Background(), string(e.ID), idLine(from[s].Socket, id, "body-"+id+".")))
				if !strings.Contains(r, "queued") && !strings.Contains(r, "delivered") {
					t.Errorf("message %s: %s", id, r)
				}
				n++
			}
		}()
	}
	r := b.moveOp(context.Background(), "nomad", "beta", "")
	time.Sleep(500 * time.Millisecond)
	close(stop)
	n := <-sent + <-sent
	if r.Code != "" || !strings.HasPrefix(r.ID, "beta/") || n < 4 {
		t.Fatalf("%+v, %d messages", r, n)
	}
	count := func() (got int) {
		log := transcriptOf(b, e.SessionID)
		for s := range srcs {
			for i := 0; i < n; i++ {
				switch c := strings.Count(log, fmt.Sprintf("body-%s-%03d.", s, i)); {
				case c > 2: // the fake repeats the prompt in its answer
					t.Fatalf("message %s-%03d arrived more than once:\n%s", s, i, log)
				case c > 0:
					got++
				}
			}
		}
		return got
	}
	until(t, 40*time.Second, "all messages arrive", func() bool { return count() == n })
	until(t, 5*time.Second, "both machines agree", func() bool {
		x, okx := a.Registry.ByAlias("nomad")
		y, oky := b.Registry.ByAlias("nomad")
		return okx && oky && string(x.ID) == r.ID && string(y.ID) == r.ID
	})
	if strings.Contains(transcriptOf(a, e.SessionID), "body-") {
		t.Fatal("the old machine started the session again")
	}
	if e, _ := b.Registry.Get(entity.ID(r.ID)); e.Label != entity.LabelLocal { // beta asked, and nobody else started it
		t.Fatalf("label %s", e.Label)
	}
	if o := b.Spawner.OptionsOf(entity.Entity{ID: entity.ID(r.ID), SessionID: e.SessionID}); o.Mode != "plan" {
		t.Fatalf("it runs with permission mode %q now", o.Mode)
	}
}

// When the new machine cannot start it, the session is where it was, with its alias, and nothing stays behind.
func TestMoveThatFails(t *testing.T) {
	var calls atomic.Int32
	a, b := twoDaemons(t)
	e := mover(t, a, b, hook.NotifyOff, "")
	guard := func(machine string) error {
		if machine == "beta" && calls.Add(1) > 1 { // the first is asked before anything is sent
			return errors.New("no room")
		}
		return nil
	}
	testGuard.Store(&guard)
	defer testGuard.Store(nil)
	r := a.moveOp(context.Background(), "nomad", "beta", "")
	if r.Code != string(spawn.CodeResourceExhausted) {
		t.Fatalf("%+v", r)
	}
	if x, ok := b.Registry.ByAlias("nomad"); !ok || x.ID != e.ID || x.MovedTo() != "" {
		t.Fatalf("%+v", x)
	}
	if left, _ := filepath.Glob(filepath.Join(b.cfg.WorkDir, "nomad", "*")); len(left) > 0 {
		t.Fatalf("left behind: %v", left)
	}
	if s := a.send(context.Background(), "nomad", "still there?"); s.Error != "" {
		t.Fatalf("%+v", s)
	}
	until(t, 10*time.Second, "it runs again where it was", func() bool { return strings.Contains(transcriptOf(a, e.SessionID), "still there?") })
}

// A repeated request to take a session over changes nothing: neither with the same key, nor from a sender that has
// lost the answer to a daemon that has forgotten the key.
func TestAdoptTwice(t *testing.T) {
	a, b := twoDaemons(t)
	e := mover(t, a, b, hook.NotifyOff, "")
	if r := a.moveOp(context.Background(), "nomad", "beta", ""); r.Code != "" {
		t.Fatalf("%+v", r)
	}
	before := transcriptOf(b, e.SessionID)
	r, err := b.adopt(context.Background(), adoptOrder{Session: e.SessionID, Old: e.ID, Alias: "nomad"})
	if err != nil || r.Entity == nil || r.Entity.Machine != "beta" {
		t.Fatalf("%+v %v", r, err)
	}
	time.Sleep(300 * time.Millisecond)
	if n := strings.Count(transcriptOf(b, e.SessionID), "You have been moved"); n > 2 || !strings.HasPrefix(transcriptOf(b, e.SessionID), before) {
		t.Fatalf("resumed again (%d)", n)
	}
}

// Whoever waits to hear of every turn still does, from the new machine, but not of the turn that the move itself takes.
func TestMoveTakesTheNotice(t *testing.T) {
	a, b := twoDaemons(t)
	parent, ps := liveBG(t, a, "aaaaaaaa", "boss")
	parent.Label = entity.LabelNone
	if err := a.Registry.Put(parent); err != nil {
		t.Fatal(err)
	}
	e := mover(t, a, b, hook.NotifyEvery, parent.ID)
	r := a.moveOp(context.Background(), "nomad", "beta", "")
	if r.Code != "" {
		t.Fatalf("%+v", r)
	}
	if x, _ := b.Registry.Get(entity.ID(r.ID)); x.Parent != parent.ID || x.Label != entity.LabelRemote {
		t.Fatalf("%+v", x)
	}
	until(t, 10*time.Second, "the turn of the move is over", func() bool { n, _ := b.Spawner.Turns(e.SessionID); return n == 2 })
	silent(t, ps, 500*time.Millisecond)
	a.send(context.Background(), string(e.ID), "next task")
	if got := bodyOf(t, ps.next(t)); !strings.Contains(got, "beta/") || !strings.Contains(got, "next task") {
		t.Fatalf("told: %s", got)
	}
}

func TestMoveRefusals(t *testing.T) {
	a, b := twoDaemons(t)
	e := mover(t, a, b, hook.NotifyOff, "")
	fg := entity.Entity{ID: "alpha/ffffffff", Machine: "alpha", Alias: "term", Role: entity.RoleFG, Status: entity.StatusIdle}
	if err := a.Registry.Put(fg); err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	for _, c := range []struct{ addr, to, cwd, code string }{
		{"term", "beta", "", "foreground_session"},
		{"nobody", "beta", "", "not_found"},
		{"nomad", "gamma", "", "unknown_machine"},
		{"nomad", "alpha", "", "bad_request"},
		{"nomad", "beta", "/no/such/dir", "bad_path"},
	} {
		if r := a.moveOp(context.Background(), c.addr, c.to, c.cwd); r.Code != c.code {
			t.Errorf("%+v: %+v", c, r)
		}
	}
	for dir, want := range map[string]bool{"/": true, home: true, filepath.Dir(home): true, filepath.Join(home, "x"): false, "/usr/lib": false} {
		if homeOrAbove(dir) != want {
			t.Errorf("homeOrAbove(%s) is %v", dir, !want)
		}
	}
	if x, _ := a.Registry.Get(e.ID); x.Status != entity.StatusIdle {
		t.Fatalf("a refusal left it %s", x.Status)
	}
}

// A session with a repository of its own works in place; and what Claude Code calls its worktree is where its work is.
func TestWhereASessionWorks(t *testing.T) {
	r := newRig(t, nil)
	<-r.d.settled
	repo, copied := filepath.Join(r.root, "repo"), filepath.Join(r.root, "copy")
	for _, d := range []string{filepath.Join(repo, ".git"), filepath.Join(copied, ".git"), filepath.Join(copied, "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(copied, ".git", "rsap-workspace"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{repo: false, r.root: false, copied: true, filepath.Join(copied, "sub"): true} {
		b, err := os.ReadFile(r.d.grantSettings(0, dir))
		if err != nil || strings.Contains(string(b), `"bgIsolation":"none"`) != want {
			t.Errorf("%s: %s %v", dir, b, err)
		}
	}
	e, _ := liveBG(t, r.d, "abababab", "w")
	e.Cwd = repo
	if got := r.d.Spawner.Dir(e); got != repo {
		t.Fatal(got)
	}
	job := filepath.Join(r.cfg.ClaudeHome, "jobs", "abababab")
	if err := os.MkdirAll(job, 0o755); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{copied: copied, "/gone": repo} {
		if err := os.WriteFile(filepath.Join(job, "state.json"), []byte(`{"worktreePath":"`+path+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := r.d.Spawner.Dir(e); got != want {
			t.Errorf("%s: %s", path, got)
		}
	}
}

// What a session left behind and Claude Code will not give up is not overwritten: the way back is refused, with the reason.
func TestMoveBackToWhatWasLeft(t *testing.T) {
	a, b := twoDaemons(t)
	e := mover(t, a, b, hook.NotifyOff, "")
	_, short, _ := e.ID.Split()
	job := filepath.Join(a.cfg.ClaudeHome, "jobs", short)
	if err := os.WriteFile(filepath.Join(job, "dirty"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := a.moveOp(context.Background(), "nomad", "beta", "")
	if r.Code != "" || !strings.Contains(r.Note, "was kept") {
		t.Fatalf("%+v", r)
	}
	until(t, 10*time.Second, "idle on beta", func() bool { return b.resultOp(context.Background(), "nomad", 0, 1, 0).State == spawn.TurnDone })
	if r := a.moveOp(context.Background(), "nomad", "alpha", ""); r.Code != "stale_session" || !strings.Contains(r.Error, "claude rm "+short) {
		t.Fatalf("%+v", r)
	}
	if err := os.Remove(filepath.Join(job, "dirty")); err != nil {
		t.Fatal(err)
	}
	if r := a.moveOp(context.Background(), "nomad", "alpha", ""); r.Code != "" || r.ID != string(e.ID) {
		t.Fatalf("%+v", r)
	}
}
