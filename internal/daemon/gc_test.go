package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// gone starts a session in cwd, or with cwd "" in a directory that RSAP makes for it, and stops it.
func (r *rig) gone(alias, cwd string) entity.Entity {
	r.t.Helper()
	own := cwd == ""
	if own {
		cwd = filepath.Join(r.d.cfg.WorkDir, alias)
		if !exists(cwd) {
			if err := os.MkdirAll(cwd, 0o755); err != nil {
				r.t.Fatal(err)
			}
			r.d.life.madeDir(cwd, false)
		}
	}
	res, err := r.d.Spawner.Spawn(context.Background(), spawn.Request{Label: entity.LabelRemote, Alias: alias, Prompt: "go", Cwd: cwd, OwnDir: own, Wait: long})
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.d.Spawner.Stop(context.Background(), res.ID); err != nil {
		r.t.Fatal(err)
	}
	e, _ := r.d.Registry.Get(res.ID)
	return *e
}

func names(l []GCItem) string {
	var out []string
	for _, x := range l {
		out = append(out, x.Alias)
	}
	return strings.Join(out, " ")
}

func has(l []GCItem, alias, why string) bool {
	for _, x := range l {
		if x.Alias == alias {
			return why == "" && x.Why == "" || why != "" && strings.Contains(x.Why, why)
		}
	}
	return false
}

func TestGC(t *testing.T) {
	r := policyRig(t)
	ctx := context.Background()
	work := r.d.cfg.WorkDir
	git := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@localhost"}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	put := func(p string) {
		t.Helper()
		if err := os.WriteFile(p, []byte("work"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	empty := r.gone("empty", "")
	files := r.gone("files", "")
	put(filepath.Join(files.Cwd, "result"))
	repo := r.gone("commits", "")
	git(repo.Cwd, "init", "-q")
	git(repo.Cwd, "commit", "-q", "--allow-empty", "-m", "only here")
	keep := r.gone("keep", "")
	if p := r.d.policyOp(ctx, "keep", &policyOrder{Keep: true}); p.Code != "" || !p.KeepWorkdir {
		t.Fatalf("%+v", p)
	}
	mine := filepath.Join(r.root, "mine")   // --cwd, elsewhere
	inside := filepath.Join(work, "inside") // --cwd, below the work root
	for _, d := range []string{mine, inside} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r.gone("mine", mine)
	r.gone("inside", inside)
	taken := r.gone("taken", "") // RSAP made it, and later somebody names it
	r.gone("taker", taken.Cwd)
	linked := r.gone("linked", "")
	if err := os.Remove(linked.Cwd); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(mine, linked.Cwd); err != nil {
		t.Fatal(err)
	}
	shared := r.gone("shared", "")
	live := r.mustSpawn(hook.SpawnRequest{Alias: "live", Wait: long})
	if err := r.d.Registry.Update(live.ID, func(e *entity.Entity) { e.Cwd = filepath.Join(shared.Cwd, "sub") }); err != nil {
		t.Fatal(err)
	}
	user := r.gone("users", mine)
	if err := r.d.Registry.Update(user.ID, func(e *entity.Entity) { e.Label = "" }); err != nil {
		t.Fatal(err)
	}

	if g := r.d.gcOp(ctx, "", true); g.Code != "" || len(g.Removed)+len(g.Kept) != 0 {
		t.Fatalf("they have only just stopped: %+v", g)
	}
	if g := r.d.gcOp(ctx, "soon", true); g.Code != "bad_request" {
		t.Fatalf("%+v", g)
	}
	dry := r.d.gcOp(ctx, "0", true)
	if !exists(empty.Cwd) || r.status(empty.ID) == "" {
		t.Fatal("a dry run removed something")
	}
	g := r.d.gcOp(ctx, "0", false)
	if names(dry.Removed) != names(g.Removed) || names(dry.Kept) != names(g.Kept) {
		t.Errorf("the dry run said %v, kept %v; it was %v, kept %v", names(dry.Removed), names(dry.Kept), names(g.Removed), names(g.Kept))
	}
	for _, a := range []string{"empty", "keep", "mine", "inside", "taken", "taker", "shared"} {
		if !has(g.Removed, a, "") {
			t.Errorf("%s is not removed: %+v", a, g)
		}
		if _, ok := r.d.Registry.ByAlias(a); ok {
			t.Errorf("the alias %s is still taken", a)
		}
	}
	if len(g.Removed) != 7 || !has(g.Kept, "files", "") && !has(g.Kept, "files", "result") || !has(g.Kept, "commits", "commit") || !has(g.Kept, "linked", "not a directory") || len(g.Kept) != 3 {
		t.Errorf("%+v", g)
	}
	if exists(empty.Cwd) {
		t.Error("the work dir is still there")
	}
	for _, d := range []string{files.Cwd, repo.Cwd, keep.Cwd, mine, inside, taken.Cwd, linked.Cwd, shared.Cwd, work} {
		if !exists(d) {
			t.Errorf("%s was deleted", d)
		}
	}
	if r.status(live.ID) == "" || r.status(user.ID) == "" || r.status(files.ID) == "" {
		t.Error("a session was removed that should stay")
	}
	if b, err := os.ReadFile(r.d.Spawner.Transcript(empty.SessionID)); err != nil || len(b) == 0 {
		t.Error("the transcript is gone")
	}
	b, _ := os.ReadFile(filepath.Join(r.d.cfg.Home, "audit.log"))
	if n := strings.Count(string(b), `"op":"gc"`); n != 10 {
		t.Errorf("%d audit records", n)
	}
	if _, err := r.d.Spawner.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if r.status(empty.ID) != "" {
		t.Error("the list of Claude Code brought it back")
	}
	if x := r.rec(empty.ID); x.From != 0 {
		t.Error("its policy is still kept")
	}
}

// The work dir and what is above it are never deleted, whatever the records say.
func TestOwnPath(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(filepath.Join(work, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "other", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "other"), filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r, rel, err := ownPath(work, filepath.Join(work, "a", "b"))
	if err != nil || rel != "a/b" {
		t.Fatal(rel, err)
	}
	r.Close()
	for _, d := range []string{work, root, filepath.Join(work, "..", "other"), "/", "", "a", filepath.Join(work, "link"), filepath.Join(work, "link", "b"), filepath.Join(work, "file"), filepath.Join(work, "none")} {
		if _, _, err := ownPath(work, d); err == nil {
			t.Errorf("%q is accepted", d)
		}
	}
	if _, _, err := ownPath(filepath.Join(root, "none"), filepath.Join(root, "none", "x")); err == nil {
		t.Error("no work root")
	}
}

func TestDailyGC(t *testing.T) {
	r := policyRig(t)
	e := r.gone("old", "")
	l := r.d.life
	last := func() int64 { l.mu.Lock(); defer l.mu.Unlock(); return l.lastGC }
	r.session("gc_after = \"2d\"")
	l.wakeUp()
	until(t, long, "it ran", func() bool { return last() != 0 })
	first := last()
	r.session("gc_after = \"1s\"")
	for range 5 {
		l.tick()
	}
	if last() != first || r.status(e.ID) == "" {
		t.Fatal("it ran twice in a day, or removed a session too early")
	}
	until(t, long, "removed on another day", func() bool {
		l.mu.Lock()
		l.lastGC = first - gcEvery.Milliseconds()
		l.mu.Unlock()
		l.wakeUp()
		return r.status(e.ID) == "" && !exists(e.Cwd)
	})
}

// Which directories count as made for a session.
func TestClaim(t *testing.T) {
	r := newRig(t, nil)
	l := r.d.life
	l.madeDir("/w/a", false)
	l.madeDir("/w/b/repo", true)
	l.madeDir("/w/c/repo", true)
	l.discarded("/w/c/repo")
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range []struct {
		cwd  string
		own  bool
		want string
	}{
		{"", true, ""},
		{"/w/b/repo/sub", false, "/w/b/repo"}, // the session starts in a directory of the repository it was given
		{"/w/c/repo", false, ""},
		{"/w/x", true, ""}, // it was there before RSAP wrote down what it makes
		{"/w/a", true, "/w/a"},
		{"/w/a", true, "/w/a"}, // the same name again
		{"/w/a/deeper", false, ""},
		{"/w/a", true, ""}, // somebody has named it since
	} {
		if got := l.claim(c.cwd, c.own); got != c.want {
			t.Errorf("claim(%q, %v) = %q, want %q", c.cwd, c.own, got, c.want)
		}
	}
}
