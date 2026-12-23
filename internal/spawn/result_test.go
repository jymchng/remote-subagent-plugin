package spawn

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func said(text string) string {
	return `{"type":"assistant","message":{"content":[{"type":"text","text":"` + text + `"}]}}`
}

const (
	asked    = `{"type":"user","message":{"content":"go"}}`
	turnOver = `{"type":"system","subtype":"turn_duration"}`
	refused  = `{"type":"assistant","isApiErrorMessage":true,"message":{"content":[{"type":"text","text":"no such model"}]}}`
)

// resultWorld is a world with a background session that exists only as a transcript.
func resultWorld(t *testing.T, lines ...string) (*world, entity.ID) {
	w := newWorld(t, nil)
	e := entity.Entity{ID: "mach1/aaaaaaaa", Machine: "mach1", Alias: "x", Role: entity.RoleBG, Label: entity.LabelLocal,
		Status: entity.StatusBusy, SessionID: "aaaaaaaa-0000-4000-8000-000000000000"}
	if err := w.reg.Put(e); err != nil {
		t.Fatal(err)
	}
	writeTranscript(t, w.home, e.SessionID, lines...)
	return w, e.ID
}

func TestResultStates(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		lines []string
		stop  bool
		turn  int
		want  TurnResult
		err   string
	}{
		"nothing yet":           {want: TurnResult{State: TurnWorking}},
		"in the first turn":     {lines: []string{asked, said("thinking")}, want: TurnResult{State: TurnWorking}},
		"done":                  {lines: []string{asked, said("hm"), said("42"), turnOver}, want: TurnResult{State: TurnDone, Turn: 1, Turns: 1, Text: "42"}},
		"in the second turn":    {lines: []string{asked, said("42"), turnOver, asked, said("hm")}, want: TurnResult{State: TurnWorking, Turn: 1, Turns: 1, Text: "42"}},
		"an earlier turn":       {lines: []string{asked, said("1"), turnOver, asked, said("2"), turnOver}, turn: 1, want: TurnResult{State: TurnDone, Turn: 1, Turns: 2, Text: "1"}},
		"no such turn":          {lines: []string{asked, said("1"), turnOver}, turn: 2, err: "no turn 2"},
		"the turn it is in":     {lines: []string{asked, said("1"), turnOver, asked}, turn: 2, want: TurnResult{State: TurnWorking, Turns: 1}},
		"an API error":          {lines: []string{asked, refused}, want: TurnResult{State: TurnFailed, Turn: 1, Turns: 1, Text: "no such model"}},
		"stopped in the middle": {lines: []string{asked, said("hm")}, stop: true, want: TurnResult{State: TurnEnded}},
		"stopped when done":     {lines: []string{asked, said("42"), turnOver}, stop: true, want: TurnResult{State: TurnDone, Turn: 1, Turns: 1, Text: "42"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, id := resultWorld(t, tc.lines...)
			if tc.stop {
				_ = w.reg.Update(id, func(e *entity.Entity) { e.Status = entity.StatusStopped })
			}
			got, err := w.sp.Result(tctx(t), id, tc.turn, 0, 0)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("error %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

// A message from another session is a meta record in Claude Code 2.1.356, and starts a turn all the same.
func TestResultOfAPeerMessage(t *testing.T) {
	t.Parallel()
	peer := `{"type":"user","isMeta":true,"origin":{"kind":"peer","from":"uds:/x"},"message":{"content":"Another Claude session sent a message"}}`
	w, id := resultWorld(t, asked, said("1"), turnOver, peer)
	if r, err := w.sp.Result(tctx(t), id, 0, 0, 0); err != nil || r.State != TurnWorking || r.Turns != 1 {
		t.Fatalf("%+v, %v", r, err)
	}
	writeTranscript(t, w.home, "aaaaaaaa-0000-4000-8000-000000000000", refused)
	if r, err := w.sp.Result(tctx(t), id, 0, 0, 0); err != nil || r.State != TurnFailed || r.Turns != 2 {
		t.Fatalf("%+v, %v", r, err)
	}
}

// The wait ends with the turn after `after`, not with one that had finished before.
func TestResultWaitsForTheNextTurn(t *testing.T) {
	t.Parallel()
	w, id := resultWorld(t, asked, said("1"), turnOver)
	go func() {
		time.Sleep(200 * time.Millisecond)
		writeTranscript(t, w.home, "aaaaaaaa-0000-4000-8000-000000000000", asked, said("2"), turnOver)
	}()
	r, err := w.sp.Result(tctx(t), id, 0, 1, 20*time.Second)
	if err != nil || r.State != TurnDone || r.Text != "2" {
		t.Fatalf("%+v, %v", r, err)
	}
}

// A session that has stopped to ask for a permission is reported, although its turn is not over.
func TestResultSeesADialog(t *testing.T) {
	t.Parallel()
	w, id := resultWorld(t, asked, said("may I?"))
	dir := filepath.Join(w.home, "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "1.json"), []byte(`{"pid":1,"sessionId":"aaaaaaaa-0000-4000-8000-000000000000","kind":"bg","status":"waiting","waitingFor":"permission prompt"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if r, err := w.sp.Result(tctx(t), id, 0, 0, 20*time.Second); err != nil || r.State != TurnNeedsInput || r.Dialog != "permission prompt" {
		t.Fatalf("%+v, %v", r, err)
	}
}

func gitRepo(t *testing.T) string {
	t.Helper()
	dir := mustEval(t, t.TempDir())
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "f"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "-q", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", a, out)
		}
	}
	return dir
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func TestWorktree(t *testing.T) {
	t.Parallel()
	repo := gitRepo(t)
	w := newWorld(t, nil)
	res := mustSpawn(t, w, Request{Alias: "fix", Prompt: "x", Cwd: filepath.Join(repo, "sub"), Worktree: "main"})
	want := filepath.Join(repo, ".claude", "worktrees", "fix", "sub")
	if res.Cwd != want || res.Branch != "rsap/fix" {
		t.Fatalf("cwd %s branch %s", res.Cwd, res.Branch)
	}
	if got := gitOut(t, want, "branch", "--show-current"); got != "rsap/fix" {
		t.Fatalf("on branch %q", got)
	}
	if got := gitOut(t, repo, "status", "--porcelain"); got != "" {
		t.Fatalf("the repository shows %q", got)
	}
	// From inside that worktree, and with a name whose branch is still there.
	if err := w.sp.Stop(tctx(t), res.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.reg.Remove(res.ID); err != nil {
		t.Fatal(err)
	}
	again := mustSpawn(t, w, Request{Alias: "fix", Prompt: "x", Cwd: want, Worktree: "HEAD"})
	if !strings.HasPrefix(again.Branch, "rsap/fix-") || filepath.Dir(filepath.Dir(again.Cwd)) != filepath.Join(repo, ".claude", "worktrees") {
		t.Fatalf("cwd %s branch %s", again.Cwd, again.Branch)
	}
}

func TestWorktreeRefusals(t *testing.T) {
	t.Parallel()
	repo := gitRepo(t)
	w := newWorld(t, nil)
	for _, tc := range []struct{ cwd, base, want string }{
		{repo, "nope", "no branch or commit"},
		{repo, "--force", "not a branch or commit"},
		{t.TempDir(), "main", "needs a Git repository"},
	} {
		if _, err := w.sp.Spawn(tctx(t), Request{Alias: "a", Prompt: "x", Cwd: tc.cwd, Worktree: tc.base}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.base, err)
		}
	}
	if n := len(w.argvOf("spawn")); n != 0 {
		t.Errorf("%d sessions were started", n)
	}
}

// A spawn that fails leaves neither the worktree nor the branch behind.
func TestWorktreeIsRemovedWhenTheSpawnFails(t *testing.T) {
	t.Parallel()
	repo := gitRepo(t)
	w := newWorld(t, nil)
	bad := writeScript(t, "case \"$1\" in --version) echo 2.1.352 ;; *) echo broken >&2; exit 1 ;; esac\n")
	w.sp.cfg.ClaudeBin = bad
	if _, err := w.sp.Spawn(tctx(t), Request{Alias: "a", Prompt: "x", Cwd: repo, Worktree: "main"}); err == nil {
		t.Fatal("the spawn succeeded")
	}
	if got := gitOut(t, repo, "branch", "--list", "rsap/*"); got != "" {
		t.Errorf("left branch %s", got)
	}
	if exists(filepath.Join(repo, ".claude", "worktrees", "a")) {
		t.Error("left the worktree")
	}
}

// Right after a resume the transcript still ends with a finished turn, but the session is not done.
func TestResultAfterAResume(t *testing.T) {
	t.Parallel()
	w, id := resultWorld(t, asked, said("1"), turnOver)
	const session = "aaaaaaaa-0000-4000-8000-000000000000"
	w.sp.track(id, session, 2)
	if r, err := w.sp.Result(tctx(t), id, 0, 0, 0); err != nil || r.State != TurnWorking {
		t.Fatalf("%+v, %v", r, err)
	}
	writeTranscript(t, w.home, session, asked, said("2"), turnOver)
	if r, err := w.sp.Result(tctx(t), id, 0, 0, 5*time.Second); err != nil || r.State != TurnDone || r.Text != "2" {
		t.Fatalf("%+v, %v", r, err)
	}
}
