package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

var fakeBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("/tmp", "rpc-fake-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fakeBin = filepath.Join(dir, "claude")
	b := exec.Command("go", "build", "-o", fakeBin, "../spawn/testdata/fakeclaude")
	b.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := b.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building the fake claude: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type rig struct {
	t       *testing.T
	root    string
	work    string
	state   string
	reg     *registry.Registry
	sp      *spawn.Spawner
	srv     *Server
	trusted []string
	starts  []spawn.Request
	mu      sync.Mutex
}

func newRig(t *testing.T, env map[string]string) *rig {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "rpc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	r := &rig{t: t, root: root, work: filepath.Join(root, "w"), state: filepath.Join(root, "st"),
		reg: registry.New("gpu1")}
	chome := filepath.Join(root, "ch")
	for _, d := range []string{r.state, chome} {
		os.MkdirAll(d, 0o755)
	}
	cfg := spawn.Config{
		Machine: "gpu1", Registry: r.reg, ClaudeBin: fakeBin, ClaudeHome: chome, Cwd: root,
		Env:   []string{"FAKE_STATE=" + r.state, "FAKE_CLAUDE_HOME=" + chome},
		Guard: func() error { return nil }, PollInterval: 20 * time.Millisecond,
		StopTimeout: 5 * time.Second, FileGrace: 400 * time.Millisecond, StopSettle: 100 * time.Millisecond,
	}
	cfg.OnStart = func(_ entity.ID, req spawn.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.starts = append(r.starts, req)
	}
	for k, v := range env {
		cfg.Env = append(cfg.Env, k+"="+v)
	}
	sp, err := spawn.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.sp = sp
	r.srv = NewServer(ServerConfig{
		Machine: "gpu1", Spawner: sp, Registry: r.reg, WorkRoot: r.work,
		Inventory: func() (string, []byte) { return "gpu1 up cpu 2%", []byte(`{"name":"gpu1"}`) },
		Trust: func(dir string) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.trusted = append(r.trusted, dir)
			return nil
		},
	})
	t.Cleanup(func() {
		sp.Close()
		ms, _ := filepath.Glob(filepath.Join(r.state, "db", "*.json"))
		for _, p := range ms {
			b, _ := os.ReadFile(p)
			var rec struct{ PID int }
			if json.Unmarshal(b, &rec) == nil && rec.PID > 0 {
				_ = syscall.Kill(rec.PID, syscall.SIGKILL)
			}
		}
	})
	return r
}

func ctx5(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return c
}

func (r *rig) spawn(req meshproto.SpawnRequest) (meshproto.SpawnResponse, error) {
	r.t.Helper()
	body, _ := json.Marshal(req)
	out, err := r.srv.HandleSpawn(ctx5(r.t), body)
	if err != nil {
		return meshproto.SpawnResponse{}, err
	}
	var resp meshproto.SpawnResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		r.t.Fatalf("reply is not a SpawnResponse: %v: %s", err, out)
	}
	return resp, nil
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want error %s, got nil", code)
	}
	if got := code2(err); got != code {
		t.Fatalf("code = %q (%v), want %s", got, err, code)
	}
}

func code2(err error) string {
	var c interface{ ErrorCode() string }
	if errors.As(err, &c) {
		return c.ErrorCode()
	}
	return ""
}

func (r *rig) noSessions() {
	r.t.Helper()
	if n := r.reg.Snapshot().Len(); n != 0 {
		r.t.Fatalf("registry has %d entities after a refused request", n)
	}
}

func TestSpawnCreatesRemoteSession(t *testing.T) {
	r := newRig(t, map[string]string{"FAKE_REPLY": "hello from gpu1"})
	parent, _ := entity.MakeID("laptop", "0badcafe")
	resp, err := r.spawn(meshproto.SpawnRequest{Alias: "[LOCAL] builder", Prompt: "do X", Model: "gpt-6-luna",
		Agent: "Explore", Parent: parent, Caller: "laptop", WaitMS: 5000})
	if err != nil {
		t.Fatal(err)
	}
	e := resp.Entity
	if e.Machine != "gpu1" || e.Alias != "builder" || e.Role != entity.RoleBG || e.Label != entity.LabelRemote ||
		e.Name != "[REMOTE] builder" || e.Parent != parent {
		t.Fatalf("entity = %+v", e)
	}
	if !strings.HasPrefix(string(e.ID), "gpu1/") {
		t.Fatalf("id %q is not on the receiver", e.ID)
	}
	if resp.Model != "gpt-6-luna" || resp.Agent != "Explore" || !resp.Verified {
		t.Fatalf("model/agent/verified = %q %q %v", resp.Model, resp.Agent, resp.Verified)
	}
	if resp.FirstReply != "hello from gpu1" || resp.ReplyError {
		t.Fatalf("first reply = %q (error %v)", resp.FirstReply, resp.ReplyError)
	}
	got, ok := r.reg.Get(e.ID)
	if !ok || got.Machine != "gpu1" || got.Name != "[REMOTE] builder" {
		t.Fatalf("registry entity = %+v", got)
	}
	want := filepath.Join(r.work, "builder")
	if e.Cwd != want {
		t.Fatalf("cwd = %q, want default %q", e.Cwd, want)
	}
	if fi, err := os.Stat(want); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o755&^umask() {
		t.Fatalf("default cwd not created 0755: %v %v", fi, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.trusted) != 1 || r.trusted[0] != want {
		t.Fatalf("trusted = %v, want [%s]", r.trusted, want)
	}
}

func umask() os.FileMode {
	old := syscall.Umask(0)
	syscall.Umask(old)
	return os.FileMode(old)
}

func TestSpawnAbsoluteCwd(t *testing.T) {
	r := newRig(t, nil)
	existing := filepath.Join(r.root, "proj")
	os.MkdirAll(existing, 0o755)
	resp, err := r.spawn(meshproto.SpawnRequest{Alias: "inplace", Prompt: "x", Cwd: existing})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Entity.Cwd != existing {
		t.Fatalf("cwd = %q", resp.Entity.Cwd)
	}
	r.mu.Lock()
	n := len(r.trusted)
	r.mu.Unlock()
	if n != 0 {
		t.Fatalf("Trust called for a caller-named directory: %v", r.trusted)
	}
	if _, err := os.Stat(filepath.Join(r.work, "inplace")); err == nil {
		t.Fatal("default work dir created although a cwd was supplied")
	}
}

func TestSpawnRefusals(t *testing.T) {
	r := newRig(t, nil)
	file := filepath.Join(r.root, "afile")
	os.WriteFile(file, nil, 0o644)
	missing := filepath.Join(r.root, "does", "not", "exist")
	tests := []struct {
		name string
		req  meshproto.SpawnRequest
		msg  string
	}{
		{"cwd missing", meshproto.SpawnRequest{Alias: "a1", Prompt: "x", Cwd: missing}, "cannot make this machine create paths"},
		{"cwd is a file", meshproto.SpawnRequest{Alias: "a2", Prompt: "x", Cwd: file}, "does not exist as a directory"},
		{"cwd relative", meshproto.SpawnRequest{Alias: "a3", Prompt: "x", Cwd: "relative/dir"}, "must be absolute"},
		{"cwd traversal", meshproto.SpawnRequest{Alias: "a4", Prompt: "x", Cwd: r.root + "/../../etc"}, "\"..\""},
		{"alias traversal", meshproto.SpawnRequest{Alias: "../evil", Prompt: "x"}, "invalid alias"},
		{"alias slash", meshproto.SpawnRequest{Alias: "a/b", Prompt: "x"}, "invalid alias"},
		{"alias dotdot", meshproto.SpawnRequest{Alias: "..", Prompt: "x"}, "invalid alias"},
		{"alias empty", meshproto.SpawnRequest{Alias: "", Prompt: "x"}, "invalid alias"},
		{"alias absolute", meshproto.SpawnRequest{Alias: "/etc/passwd", Prompt: "x"}, "invalid alias"},
		{"empty prompt", meshproto.SpawnRequest{Alias: "a5", Prompt: "  "}, "empty prompt"},
		{"huge prompt", meshproto.SpawnRequest{Alias: "a6", Prompt: strings.Repeat("x", MaxPrompt+1)}, "over the"},
		{"negative wait", meshproto.SpawnRequest{Alias: "a7", Prompt: "x", WaitMS: -1}, "negative"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := r.spawn(tc.req)
			wantCode(t, err, CodeBadRequest)
			if !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("error %q lacks %q", err, tc.msg)
			}
		})
	}
	r.noSessions()
	if _, err := os.Stat(filepath.Join(r.root, "..", "evil")); err == nil {
		t.Fatal("traversal created a directory")
	}
	entries, _ := os.ReadDir(r.work)
	if len(entries) != 0 {
		t.Fatalf("refused requests created work dirs: %v", entries)
	}
}

// MaxPrompt matches the kernel's single-argument limit (the spawner passes the prompt as one
// argv element): the largest accepted prompt must really start a session, and one byte over is
// refused up front with a clear error instead of failing in exec.
func TestLargestPromptStartsASession(t *testing.T) {
	r := newRig(t, nil)
	if _, err := r.spawn(meshproto.SpawnRequest{Alias: "big", Prompt: strings.Repeat("x", MaxPrompt)}); err != nil {
		t.Fatalf("a %d byte prompt (MaxPrompt) must start a session: %v", MaxPrompt, err)
	}
	_, err := r.spawn(meshproto.SpawnRequest{Alias: "bigger", Prompt: strings.Repeat("x", MaxPrompt+1)})
	if err == nil || !strings.Contains(err.Error(), "over the") {
		t.Fatalf("one byte over MaxPrompt must be refused up front, got %v", err)
	}
}

func TestMalformedJSON(t *testing.T) {
	r := newRig(t, nil)
	for _, b := range []string{"", "{", "not json", `{"alias": 5}`, "[]"} {
		_, err := r.srv.HandleSpawn(ctx5(t), []byte(b))
		wantCode(t, err, CodeBadRequest)
		_, err = r.srv.HandleStop(ctx5(t), []byte(b))
		wantCode(t, err, CodeBadRequest)
	}
}

func TestAliasCollision(t *testing.T) {
	r := newRig(t, nil)
	if _, err := r.spawn(meshproto.SpawnRequest{Alias: "dup", Prompt: "x"}); err != nil {
		t.Fatal(err)
	}
	_, err := r.spawn(meshproto.SpawnRequest{Alias: "[REMOTE] dup", Prompt: "y"})
	wantCode(t, err, "alias_taken")
	if r.reg.Snapshot().Len() != 1 {
		t.Fatalf("registry has %d entities, want 1", r.reg.Snapshot().Len())
	}
}

func TestSpawnErrorCodesPropagate(t *testing.T) {
	r := newRig(t, map[string]string{"FAKE_BAD_MODEL": "bogus"})
	_, err := r.spawn(meshproto.SpawnRequest{Alias: "m", Prompt: "x", Model: "bogus"})
	wantCode(t, err, "model_rejected")
}

func TestWaitCappedAt120s(t *testing.T) {
	// A WaitMS of a day must not block for a day: the fake finishes in ~120 ms, so this only
	// proves the value is accepted and capped without error.
	r := newRig(t, nil)
	if _, err := r.spawn(meshproto.SpawnRequest{Alias: "cap", Prompt: "x", WaitMS: 86_400_000}); err != nil {
		t.Fatal(err)
	}
}

func TestStop(t *testing.T) {
	r := newRig(t, nil)
	resp, err := r.spawn(meshproto.SpawnRequest{Alias: "victim", Prompt: "x", WaitMS: 5000})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(meshproto.StopRequest{ID: resp.Entity.ID})
	if _, err := r.srv.HandleStop(ctx5(t), body); err != nil {
		t.Fatal(err)
	}
	if e, _ := r.reg.Get(resp.Entity.ID); e.Status != entity.StatusStopped {
		t.Fatalf("status = %q, want stopped", e.Status)
	}

	// A foreground session is never touched.
	fg := entity.Entity{ID: "gpu1/aaaaaaaa", Machine: "gpu1", Alias: "me", Role: entity.RoleFG, Status: entity.StatusBusy}
	if err := r.reg.Put(fg); err != nil {
		t.Fatal(err)
	}
	body, _ = json.Marshal(meshproto.StopRequest{ID: fg.ID})
	_, err = r.srv.HandleStop(ctx5(t), body)
	wantCode(t, err, CodeForbiddenRole)
	if e, _ := r.reg.Get(fg.ID); e.Status != entity.StatusBusy {
		t.Fatalf("fg entity changed: %+v", e)
	}

	// An entity another machine owns, even a bg one, is refused.
	other := entity.Entity{ID: "laptop/bbbbbbbb", Machine: "laptop", Alias: "far", Role: entity.RoleBG, Status: entity.StatusIdle}
	if err := r.reg.Put(other); err != nil {
		t.Fatal(err)
	}
	body, _ = json.Marshal(meshproto.StopRequest{ID: other.ID})
	_, err = r.srv.HandleStop(ctx5(t), body)
	wantCode(t, err, CodeForbiddenRole)

	body, _ = json.Marshal(meshproto.StopRequest{ID: "gpu1/cccccccc"})
	_, err = r.srv.HandleStop(ctx5(t), body)
	wantCode(t, err, "unknown_session")

	_, err = r.srv.HandleStop(ctx5(t), []byte(`{}`))
	wantCode(t, err, CodeBadRequest)
}

func TestInventory(t *testing.T) {
	r := newRig(t, nil)
	out, err := r.srv.HandleInventory(ctx5(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	var rep meshproto.InventoryReply
	if err := json.Unmarshal(out, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Machine != "gpu1" || rep.Line != "gpu1 up cpu 2%" || string(rep.JSON) != `{"name":"gpu1"}` {
		t.Fatalf("reply = %+v", rep)
	}
	empty := NewServer(ServerConfig{Machine: "x"})
	if _, err := empty.HandleInventory(ctx5(t), nil); err != nil {
		t.Fatal(err)
	}
}

func TestTrustFailureRefusesSpawn(t *testing.T) {
	r := newRig(t, nil)
	r.srv.cfg.Trust = func(string) error { return errors.New("read-only") }
	_, err := r.spawn(meshproto.SpawnRequest{Alias: "untrusted", Prompt: "x"})
	wantCode(t, err, "not_trusted")
	r.noSessions()
}

func TestDefaultWorkRoot(t *testing.T) {
	t.Setenv("RSAP_HOME", "/tmp/some-rsap-home")
	if s := NewServer(ServerConfig{Machine: "x"}); s.cfg.WorkRoot != "/tmp/some-rsap-home/work" {
		t.Fatalf("WorkRoot = %q", s.cfg.WorkRoot)
	}
}

// --- client / server end to end -------------------------------------------------------

func (r *rig) client() *Client {
	return NewClient(func(ctx context.Context, machine, kind string, body []byte) (string, []byte, error) {
		if machine != "gpu1" {
			return "", nil, NotSent(fmt.Errorf("no link to %s", machine))
		}
		return r.srv.Dispatch(ctx, kind, body)
	})
}

func TestClientServerEndToEnd(t *testing.T) {
	r := newRig(t, map[string]string{"FAKE_REPLY": "pong"})
	c := r.client()
	resp, err := c.Spawn(ctx5(t), "gpu1", meshproto.SpawnRequest{Alias: "e2e", Prompt: "ping", WaitMS: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if resp.FirstReply != "pong" || resp.Entity.Machine != "gpu1" || resp.Entity.Name != "[REMOTE] e2e" {
		t.Fatalf("resp = %+v", resp)
	}
	inv, err := c.Inventory(ctx5(t), "gpu1")
	if err != nil || inv.Line != "gpu1 up cpu 2%" {
		t.Fatalf("inventory = %+v, %v", inv, err)
	}
	if err := c.Stop(ctx5(t), "gpu1", meshproto.StopRequest{ID: resp.Entity.ID}); err != nil {
		t.Fatal(err)
	}

	// RemoteError carries the code and works with errors.As.
	_, err = c.Spawn(ctx5(t), "gpu1", meshproto.SpawnRequest{Alias: "e2e", Prompt: "again"})
	var re *RemoteError
	if !errors.As(err, &re) || re.Code != "alias_taken" || re.Machine != "gpu1" {
		t.Fatalf("err = %#v", err)
	}
	if code2(err) != "alias_taken" || errors.Is(err, ErrAmbiguous) {
		t.Fatalf("code %q ambiguous=%v", code2(err), errors.Is(err, ErrAmbiguous))
	}
	err = c.Stop(ctx5(t), "gpu1", meshproto.StopRequest{ID: "gpu1/dddddddd"})
	if !errors.As(err, &re) || re.Code != "unknown_session" {
		t.Fatalf("stop err = %#v", err)
	}
	_, err = c.Spawn(ctx5(t), "gpu1", meshproto.SpawnRequest{Alias: "../x", Prompt: "p"})
	if !errors.As(err, &re) || re.Code != "bad_request" {
		t.Fatalf("bad alias err = %#v", err)
	}
}

func TestClientAmbiguityRules(t *testing.T) {
	boom := errors.New("link reset")
	req := meshproto.SpawnRequest{Alias: "amb", Prompt: "x"}

	// Failure after sending: ambiguous.
	c := NewClient(func(context.Context, string, string, []byte) (string, []byte, error) { return "", nil, boom })
	_, err := c.Spawn(context.Background(), "gpu1", req)
	var amb *AmbiguousError
	var te *TransportError
	if !errors.Is(err, ErrAmbiguous) || !errors.As(err, &amb) || !errors.As(err, &te) || !te.Sent || !errors.Is(err, boom) {
		t.Fatalf("err = %#v", err)
	}
	if amb.Alias != "amb" || amb.Machine != "gpu1" || !strings.Contains(err.Error(), "check the registry") {
		t.Fatalf("ambiguous error = %v", err)
	}

	// Failure to send: plain transport error, not ambiguous.
	c = NewClient(func(context.Context, string, string, []byte) (string, []byte, error) {
		return "", nil, NotSent(boom)
	})
	_, err = c.Spawn(context.Background(), "gpu1", req)
	if errors.Is(err, ErrAmbiguous) || !errors.As(err, &te) || te.Sent || !errors.Is(err, boom) {
		t.Fatalf("err = %#v", err)
	}

	// Stop and Inventory never report ambiguity.
	c = NewClient(func(context.Context, string, string, []byte) (string, []byte, error) { return "", nil, boom })
	if err := c.Stop(context.Background(), "gpu1", meshproto.StopRequest{ID: "gpu1/aaaaaaaa"}); errors.Is(err, ErrAmbiguous) || !errors.As(err, &te) {
		t.Fatalf("stop err = %#v", err)
	}
	if _, err := c.Inventory(context.Background(), "gpu1"); !errors.As(err, &te) {
		t.Fatalf("inventory err = %#v", err)
	}

	// An undecodable successful reply is ambiguous too: the session may exist.
	c = NewClient(func(context.Context, string, string, []byte) (string, []byte, error) {
		return meshproto.KindReply, []byte("garbage"), nil
	})
	if _, err := c.Spawn(context.Background(), "gpu1", req); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("err = %#v", err)
	}

	// An undecodable error reply and an unexpected kind surface as RemoteError internal.
	c = NewClient(func(context.Context, string, string, []byte) (string, []byte, error) {
		return meshproto.KindError, []byte("garbage"), nil
	})
	var re *RemoteError
	if _, err := c.Spawn(context.Background(), "gpu1", req); !errors.As(err, &re) || re.Code != "internal" {
		t.Fatalf("err = %#v", err)
	}
	c = NewClient(func(context.Context, string, string, []byte) (string, []byte, error) { return "weird", nil, nil })
	if _, err := c.Spawn(context.Background(), "gpu1", req); !errors.As(err, &re) || re.Code != "internal" {
		t.Fatalf("err = %#v", err)
	}
}

func TestClientTimeoutAndCancel(t *testing.T) {
	var deadline time.Duration
	c := NewClient(func(ctx context.Context, _, _ string, _ []byte) (string, []byte, error) {
		d, ok := ctx.Deadline()
		if !ok {
			t.Error("no deadline on the call context")
		}
		deadline = time.Until(d)
		return meshproto.KindReply, []byte(`{}`), nil
	})
	if _, err := c.Spawn(context.Background(), "m", meshproto.SpawnRequest{Alias: "a", Prompt: "x"}); err != nil {
		t.Fatal(err)
	}
	if deadline < 69*time.Second || deadline > 70*time.Second {
		t.Fatalf("default spawn deadline = %s, want ~70s (60 s + 10 s)", deadline)
	}
	c.SpawnTimeout = 5 * time.Second
	if _, err := c.Spawn(context.Background(), "m", meshproto.SpawnRequest{Alias: "a", Prompt: "x", WaitMS: 20_000}); err != nil {
		t.Fatal(err)
	}
	if deadline < 34*time.Second || deadline > 35*time.Second {
		t.Fatalf("deadline with wait = %s, want ~35s (5 + 20 + 10)", deadline)
	}

	// A caller context that is cancelled surfaces as an ambiguous spawn (the request was out).
	ctx, cancel := context.WithCancel(context.Background())
	c = NewClient(func(ctx context.Context, _, _ string, _ []byte) (string, []byte, error) {
		cancel()
		<-ctx.Done()
		return "", nil, ctx.Err()
	})
	_, err := c.Spawn(ctx, "m", meshproto.SpawnRequest{Alias: "a", Prompt: "x"})
	if !errors.Is(err, ErrAmbiguous) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %#v", err)
	}
}

func TestTwentyConcurrentSpawnsTwoAliases(t *testing.T) {
	r := newRig(t, nil)
	c := r.client()
	var wins, taken, other [2]atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			k := i % 2
			_, err := c.Spawn(ctx5(t), "gpu1", meshproto.SpawnRequest{Alias: fmt.Sprintf("race%d", k), Prompt: "x"})
			var re *RemoteError
			switch {
			case err == nil:
				wins[k].Add(1)
			case errors.As(err, &re) && re.Code == "alias_taken":
				taken[k].Add(1)
			default:
				other[k].Add(1)
				t.Errorf("spawn %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	for k := 0; k < 2; k++ {
		if wins[k].Load() != 1 || taken[k].Load() != 9 || other[k].Load() != 0 {
			t.Fatalf("alias race%d: %d wins, %d alias_taken, %d other; want 1, 9, 0",
				k, wins[k].Load(), taken[k].Load(), other[k].Load())
		}
	}
	if n := r.reg.Snapshot().Len(); n != 2 {
		t.Fatalf("registry has %d entities, want 2", n)
	}
}

func TestDispatchUnknownKind(t *testing.T) {
	r := newRig(t, nil)
	k, b, err := r.srv.Dispatch(ctx5(t), "nope", nil)
	var eb meshproto.ErrorBody
	if err != nil || k != meshproto.KindError || json.Unmarshal(b, &eb) != nil || eb.Code != "unknown_kind" {
		t.Fatalf("%q %s %v", k, b, err)
	}
}
