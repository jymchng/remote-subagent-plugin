package spawn

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// otherWorld is a world with fakes of the other coding agents (internal/agent/testdata/fakeagent).
type otherWorld struct {
	*world
	bin string
	cfg Config
}

func newOtherWorld(t *testing.T, names ...string) *otherWorld {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "oth") // short: sockets
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command("pkill", "-KILL", "-f", dir+"/bin/").Run()
		os.RemoveAll(dir)
	})
	w := &otherWorld{bin: filepath.Join(dir, "bin")}
	if err := os.Mkdir(w.bin, 0o700); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(w.bin, "fakeagent")
	if out, err := exec.Command("go", "build", "-o", fake, "../agent/testdata/fakeagent").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	w.world = newWorld(t, nil, func(c *Config) {
		c.AgentDir, c.Agents = filepath.Join(dir, "a"), map[string]string{"codex": "off", "fdx": "off", "onlybash": "off", "opencode": "off"}
		c.AgentEnv = []string{"HOME=" + dir, "ONLYBASH_SOCKET_DIR=" + dir + "/o", "XDG_RUNTIME_DIR=", "OPENCODE_CONFIG_CONTENT="}
		c.AgentIntro = func(Request) string { return "" }
		c.Logf = t.Logf
		for _, n := range names {
			c.Agents[n] = filepath.Join(w.bin, n)
			if err := os.Symlink("fakeagent", c.Agents[n]); err != nil {
				t.Fatal(err)
			}
		}
		w.cfg = *c
	})
	return w
}

func (w *otherWorld) start(t *testing.T, with, alias, prompt string) Result {
	t.Helper()
	r, err := w.sp.Spawn(context.Background(), Request{With: with, Alias: alias, Label: entity.LabelLocal, Prompt: prompt, Cwd: w.work, Wait: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestOtherAgentLifecycle(t *testing.T) {
	w := newOtherWorld(t, "codex")
	ctx := context.Background()
	r := w.start(t, "codex", "one", "SAY hi")
	if r.FirstReply != "hi" || r.With != "codex" {
		t.Fatalf("%+v", r)
	}
	id := r.ID
	if e, _ := w.reg.Get(id); e.With() != "codex" || e.Status != entity.StatusIdle || e.Alias != "one" {
		t.Fatalf("%+v", e)
	}
	if err := w.sp.Stop(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := w.sp.Deliver(ctx, id, []byte("x")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a stopped session takes a message: %v", err)
	}
	// What it said can be read after a restart of the daemon, although it does not run.
	w.sp.Close()
	w.cfg.Registry = registry.New("mach1")
	sp, err := New(w.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	if _, err := sp.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := sp.Result(ctx, id, 0, 0, 0)
	if err != nil || res.Text != "hi" {
		t.Fatalf("%+v %v", res, err)
	}
	if e, ok := w.cfg.Registry.Get(id); !ok || e.Status != entity.StatusStopped || e.Alias != "one" {
		t.Fatalf("%+v", e)
	}
}

func TestOtherAgentRefusals(t *testing.T) {
	w := newOtherWorld(t, "onlybash", "fdx")
	for name, c := range map[string]struct {
		req  Request
		code Code
	}{
		"unknown":          {Request{With: "aider"}, CodeBadRequest},
		"switched off":     {Request{With: "codex"}, CodeAgentMissing},
		"no approvals":     {Request{With: "onlybash", Mode: "bypassPermissions"}, ""},
		"starting others":  {Request{With: "onlybash", Tree: entity.Tree{Grant: 1}}, CodeNotSupported},
		"a mode to come":   {Request{With: "fdx", Mode: "dontAsk"}, "unsupported_version"}, // the fake is 4.0.121
		"an agent of ours": {Request{With: "onlybash", Agent: "Explore"}, CodeNotSupported},
	} {
		c.req.Prompt, c.req.Cwd, c.req.Alias, c.req.Label = "SAY x", w.work, "x", entity.LabelLocal
		_, err := w.sp.Spawn(context.Background(), c.req)
		var e *Error
		if !errors.As(err, &e) || (c.code != "" && e.Code != c.code) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := w.reg.Snapshot().Len(); n != 0 {
		t.Errorf("%d sessions registered", n)
	}
}

// The server of OpenCode can hang (seen with 1.19.6: a full CPU and no answers). A session on it must still be stoppable.
func TestStopOnAHungServer(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for timeouts")
	}
	w := newOtherWorld(t, "opencode")
	r := w.start(t, "opencode", "one", "SAY hi")
	if err := w.sp.Deliver(context.Background(), r.ID, []byte("HANG")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	begun := time.Now()
	if err := w.sp.Stop(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(begun); d > 25*time.Second {
		t.Errorf("it took %v", d)
	}
	if out, _ := exec.Command("pgrep", "-f", w.bin+"/opencode").Output(); len(out) != 0 {
		t.Errorf("the server still runs: %s", out)
	}
	if err := w.sp.Wake(context.Background(), r.ID, [][]byte{[]byte("SAY again")}); err != nil {
		t.Fatal(err)
	}
	res, err := w.sp.Result(context.Background(), r.ID, 0, 1, 10*time.Second)
	if err != nil || res.Text != "again" {
		t.Errorf("%+v %v", res, err)
	}
}

// A session that its user opened can be written to, but RSAP does not end it.
func TestSessionOfTheUserIsFound(t *testing.T) {
	for name, args := range map[string][]string{
		"onlybash": {"--bg", "--name", "mine", "--json", "SAY hello"},
		"codex":    {"terminal"},
		"opencode": {"--port", "0"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newOtherWorld(t, name)
			cmd := exec.Command(filepath.Join(w.bin, name), args...)
			cmd.Dir, cmd.Env = w.work, append(os.Environ(), w.cfg.AgentEnv...)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			go func() { _ = cmd.Wait() }()
			ctx := context.Background()
			work, _ := filepath.EvalSymlinks(w.work)
			sessions := func() (l []*entity.Entity) {
				w.sp.ScanOthers(ctx)
				for _, e := range w.reg.Snapshot().All() {
					if d, _ := filepath.EvalSymlinks(e.Cwd); name == "onlybash" || d == work { // whoever runs this test may have an OpenCode open
						l = append(l, e)
					}
				}
				return l
			}
			var l []*entity.Entity
			for i := 0; len(l) == 0 && i < 100; i++ {
				time.Sleep(100 * time.Millisecond)
				l = sessions()
			}
			if len(l) != 1 || l[0].Role != entity.RoleFG || l[0].With() != name || l[0].Name != "mine" && name != "onlybash" {
				t.Fatalf("%+v", l)
			}
			id := l[0].ID
			if err := w.sp.Stop(ctx, id); err == nil {
				t.Error("the user's session was stopped")
			}
			for i := 0; ; i++ {
				if res, err := w.sp.Result(ctx, id, 0, 0, time.Second); err == nil && res.Text == "hello" {
					break
				} else if i > 50 {
					t.Fatalf("%+v %v", res, err)
				}
				time.Sleep(100 * time.Millisecond)
			}
			if err := w.sp.Deliver(ctx, id, []byte("SAY got it")); err != nil {
				t.Fatal(err)
			}
			if res, err := w.sp.Result(ctx, id, 0, 1, 10*time.Second); err != nil || res.Text != "got it" {
				t.Errorf("%+v %v", res, err)
			}
			if err := w.sp.Wake(ctx, id, [][]byte{[]byte("SAY awake")}); err != nil {
				t.Fatal(err)
			}
			if res, err := w.sp.Result(ctx, id, 0, 2, 10*time.Second); err != nil || res.Text != "awake" {
				t.Errorf("%+v %v", res, err)
			}
			_ = exec.Command("pkill", "-KILL", "-f", w.bin+"/").Run()
			for i := 0; len(sessions()) != 0; i++ {
				if i > 50 {
					t.Fatal("it stays in the list after its end")
				}
				time.Sleep(100 * time.Millisecond)
			}
		})
	}
}

// The registry outlives the daemon. A session that its user closed while no daemon ran must not stay in it.
func TestSessionClosedWhileTheDaemonWasDown(t *testing.T) {
	w := newOtherWorld(t, "onlybash")
	for _, a := range []string{"onlybash", "codex"} { // codex is switched off
		id, _ := entity.MakeID(w.cfg.Machine, agent.Short(a, "gone"))
		if err := w.reg.Put(entity.Entity{ID: id, Machine: w.cfg.Machine, Role: entity.RoleFG, SessionID: entity.OtherSession(a, "gone"), Status: entity.StatusIdle}); err != nil {
			t.Fatal(err)
		}
	}
	w.sp.ScanOthers(context.Background())
	if l := w.reg.Snapshot().All(); len(l) != 0 {
		t.Errorf("%+v", l)
	}
}

func TestCallerByKey(t *testing.T) {
	w := newOtherWorld(t, "codex")
	r := w.start(t, "codex", "one", "SAY hi")
	key := w.sp.other(r.ID).s.Key
	if id, err := w.sp.CallerByKey(context.Background(), key, "x", nil); err != nil || id != r.ID {
		t.Errorf("%v %v", id, err)
	}
	for _, k := range []string{"", key[:8], strings.Repeat("0", len(key)), w.sp.others.key} {
		if id, err := w.sp.CallerByKey(context.Background(), k, "x", nil); err == nil {
			t.Errorf("key %q is taken for %s", k, id)
		}
	}
}

// onlybash lists a turn as ended a moment before its socket says idle. `rsap send --wait` then waited for one more turn.
func TestTurnThatIsAboutToEnd(t *testing.T) {
	o := &other{turns: []agent.Turn{{Done: true, Text: "old"}, {Done: true, Text: "new"}}, st: agent.Status{Busy: true}}
	r, rest, err := o.result(0, 1)
	if err != nil || rest || r.State != TurnWorking || r.Turns != 1 {
		t.Fatalf("%+v %v %v", r, rest, err)
	}
	o.st.Busy = false
	if r, rest, _ = o.result(0, r.Turns); !rest || r.State != TurnDone || r.Text != "new" || r.Turns != 2 {
		t.Fatalf("%+v %v", r, rest)
	}
}

// rsap log and the stuck detection, for a session of another agent (PRD-27).
func TestOtherAgentLogAndPulse(t *testing.T) {
	w := newOtherWorld(t, "codex")
	ctx := context.Background()
	r := w.start(t, "codex", "one", "SAY token=abcdefgh1234")
	out, err := w.sp.Log(ctx, r.ID, meshproto.LogRequest{N: 5})
	if err != nil || !out.Done || !strings.Contains(string(out.Data), "== turn 1 assistant\n  token=[redacted]") {
		t.Errorf("%q %v", out.Data, err)
	}
	if out, err := w.sp.Log(ctx, r.ID, meshproto.LogRequest{Turn: 1}); err != nil || len(out.Data) == 0 {
		t.Errorf("turn 1: %q %v", out.Data, err)
	}
	if _, err := w.sp.Log(ctx, r.ID, meshproto.LogRequest{Turn: 2}); CodeOf(err) != CodeBadRequest {
		t.Errorf("turn 2: %v", err)
	}
	for _, q := range []meshproto.LogRequest{{Raw: true}, {Follow: true}} {
		if _, err := w.sp.Log(ctx, r.ID, q); CodeOf(err) != CodeNotSupported || !strings.Contains(err.Error(), "Codex") {
			t.Errorf("%+v: %v", q, err)
		}
	}
	p := w.sp.Pulse(r.ID)
	var was string
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		mark, working, ok := p.Look()
		if was = mark; ok && !working {
			break
		}
		if time.Now().After(end) {
			t.Fatal("it is at rest and counts as working")
		}
	}
	if err := w.sp.Deliver(ctx, r.ID, []byte("SAY more")); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if mark, _, ok := p.Look(); ok && mark != was {
			break
		}
		if time.Now().After(end) {
			t.Fatal("a turn leaves the mark as it is")
		}
	}
	if p.Turn() == 0 {
		t.Error("it has a process")
	}
}
