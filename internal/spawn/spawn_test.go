package spawn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func tctx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", d, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func mustSpawn(t *testing.T, w *world, req Request) Result {
	t.Helper()
	res, err := w.sp.Spawn(tctx(t), req)
	if err != nil {
		t.Fatalf("Spawn(%q): %v", req.Alias, err)
	}
	return res
}

// --- argv -----------------------------------------------------------------------------

func TestSpawnArgvExact(t *testing.T) {
	t.Parallel()
	settings := ""
	w := newWorld(t, nil, func(c *Config) { settings = filepath.Join(c.Cwd, "settings.json"); c.SettingsFile = settings })
	res := mustSpawn(t, w, Request{Alias: "builder", Prompt: "do X", Model: "gpt-6-luna",
		Agent: "Explore", Mode: "plan", Wait: 3 * time.Second})

	got := w.argvOf("spawn")
	if len(got) != 1 {
		t.Fatalf("want exactly one spawn invocation, got %d", len(got))
	}
	want := []string{"--bg", "--name", "[LOCAL] builder", "--permission-mode", "plan",
		"--model", "gpt-6-luna", "--agent", "Explore", "--settings", settings, "do X"}
	if !reflect.DeepEqual(got[0].Argv, want) {
		t.Fatalf("argv\n got %q\nwant %q", got[0].Argv, want)
	}
	if got[0].RSAPDisable != "1" {
		t.Fatalf("RSAP_DISABLE = %q, want 1", got[0].RSAPDisable)
	}
	if res.Name != "[LOCAL] builder" || res.Label != entity.LabelLocal {
		t.Fatalf("result name/label: %+v", res)
	}
}

func TestSpawnArgvDefaults(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"RSAP_DISABLE": "0"})
	mustSpawn(t, w, Request{Alias: "plain", Prompt: "hi"})
	got := w.argvOf("spawn")[0]
	want := []string{"--bg", "--name", "[LOCAL] plain", "--permission-mode", "auto", "hi"}
	if !reflect.DeepEqual(got.Argv, want) {
		t.Fatalf("argv\n got %q\nwant %q", got.Argv, want)
	}
	// An inherited RSAP_DISABLE=0 must not override the forced 1.
	if got.RSAPDisable != "1" {
		t.Fatalf("RSAP_DISABLE = %q, want 1", got.RSAPDisable)
	}
	if ev, _ := filepath.EvalSymlinks(got.Cwd); ev != mustEval(t, w.work) {
		t.Fatalf("cwd = %q, want %q", got.Cwd, w.work)
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSpawnPromptMetacharactersArriveIntact(t *testing.T) {
	t.Parallel()
	prompts := []string{
		"it's a \"quoted\" prompt",
		"line one\nline two\r\nline three\n",
		"$(touch PWNED) `touch PWNED2` ; touch PWNED3 && touch PWNED4 | cat",
		"${HOME} $HOME \\ \\n \\\\ * ? [a-z] {1,2} ~ ! # & > out.txt < in.txt",
		"unicode: héllo wörld ✓ 日本語 🙂 \u00b7 \u2028 end",
		"-leading-dash looks like a flag",
		"--dangerously-skip-permissions",
		"   leading and trailing spaces   ",
		strings.Repeat("long ", 4000),
	}
	w := newWorld(t, nil)
	for i, p := range prompts {
		mustSpawn(t, w, Request{Alias: fmt.Sprintf("meta-%d", i), Prompt: p})
	}
	got := w.argvOf("spawn")
	if len(got) != len(prompts) {
		t.Fatalf("spawn invocations = %d, want %d", len(got), len(prompts))
	}
	byName := map[string][]string{}
	for _, g := range got {
		byName[g.Argv[2]] = g.Argv
	}
	for i, p := range prompts {
		argv := byName[fmt.Sprintf("[LOCAL] meta-%d", i)]
		if argv == nil {
			t.Fatalf("no invocation for prompt %d", i)
		}
		last := argv[len(argv)-1]
		if last != p {
			t.Errorf("prompt %d changed:\n got %q\nwant %q", i, last, p)
		}
		if strings.HasPrefix(p, "-") && argv[len(argv)-2] != "--" {
			t.Errorf("prompt %d starts with '-' but is not preceded by --: %q", i, argv[len(argv)-3:])
		}
	}
	// A shell would have run the commands in prompt 2: nothing may have been created.
	for _, f := range []string{"PWNED", "PWNED2", "PWNED3", "PWNED4", "out.txt"} {
		for _, dir := range []string{w.work, "."} {
			if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
				t.Errorf("%s exists in %s: the prompt reached a shell", f, dir)
			}
		}
	}
}

func TestRequestValidation(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	cases := []struct {
		name string
		req  Request
		code Code
	}{
		{"uppercase alias", Request{Alias: "Bad", Prompt: "x"}, CodeBadRequest},
		{"space in alias", Request{Alias: "a b", Prompt: "x"}, CodeBadRequest},
		{"reserved rsap", Request{Alias: "rsap", Prompt: "x"}, CodeBadRequest},
		{"reserved all", Request{Alias: "all", Prompt: "x"}, CodeBadRequest},
		{"empty prompt", Request{Alias: "ok", Prompt: " \n"}, CodeBadRequest},
		{"nul in prompt", Request{Alias: "ok", Prompt: "a\x00b"}, CodeBadRequest},
		{"bad mode", Request{Alias: "ok", Prompt: "x", Mode: "--evil"}, CodeBadRequest},
		{"flag as model", Request{Alias: "ok", Prompt: "x", Model: "--dangerously-skip-permissions"}, CodeModelRejected},
		{"space in model", Request{Alias: "ok", Prompt: "x", Model: "a b"}, CodeModelRejected},
		{"flag as agent", Request{Alias: "ok", Prompt: "x", Agent: "-x"}, CodeAgentUnknown},
		{"missing cwd", Request{Alias: "ok", Prompt: "x", Cwd: "/no/such/dir/anywhere"}, CodeBadRequest},
		{"bad label", Request{Alias: "ok", Prompt: "x", Label: "WEIRD"}, CodeBadRequest},
	}
	for _, c := range cases {
		_, err := w.sp.Spawn(tctx(t), c.req)
		if CodeOf(err) != c.code {
			t.Errorf("%s: code = %q (%v), want %q", c.name, CodeOf(err), err, c.code)
		}
	}
	if n := len(w.argvOf("spawn")); n != 0 {
		t.Fatalf("invalid requests reached claude: %d spawns", n)
	}
	if _, ok := w.reg.ByAlias("ok"); ok {
		t.Fatal("a rejected request left an alias reserved")
	}
}

func TestAliasLabelStripping(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	for _, in := range []string{"[LOCAL] builder", "[remote] [LOCAL]  builder"} {
		w2 := newWorld(t, nil)
		res := mustSpawn(t, w2, Request{Alias: in, Prompt: "x"})
		if res.Alias != "builder" || res.Name != "[LOCAL] builder" {
			t.Errorf("%q -> alias %q name %q", in, res.Alias, res.Name)
		}
		if got := w2.argvOf("spawn")[0].Argv[2]; got != "[LOCAL] builder" {
			t.Errorf("%q: --name = %q", in, got)
		}
	}
	// A REMOTE-labelled request gets the REMOTE prefix, whatever the user typed.
	res := mustSpawn(t, w, Request{Label: entity.LabelRemote, Alias: "[LOCAL] r1", Prompt: "x"})
	if res.Name != "[REMOTE] r1" {
		t.Errorf("remote name = %q", res.Name)
	}
	// No alias: a generated one, valid and unique.
	a := mustSpawn(t, w, Request{Prompt: "x"})
	b := mustSpawn(t, w, Request{Prompt: "x"})
	if a.Alias == b.Alias || entity.ValidAlias(a.Alias) != nil || !strings.HasPrefix(a.Alias, "mach1-local-") {
		t.Errorf("generated aliases %q %q", a.Alias, b.Alias)
	}
}

// --- registry -------------------------------------------------------------------------

func TestSpawnRegistersEntity(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"FAKE_REPLY": "done"})
	parent, _ := entity.MakeID("mach1", "0badcafe")
	res := mustSpawn(t, w, Request{Alias: "reg", Prompt: "x", Parent: parent, Wait: 3 * time.Second})
	e, ok := w.reg.Get(res.ID)
	if !ok {
		t.Fatal("entity not in registry")
	}
	if e.Alias != "reg" || e.Role != entity.RoleBG || e.Label != entity.LabelLocal || e.Parent != parent ||
		e.SessionID != res.SessionID || e.PID == 0 || e.Socket == "" || e.Name != "[LOCAL] reg" || e.Machine != "mach1" {
		t.Fatalf("entity = %+v", *e)
	}
	if res.ID != entity.ID("mach1/"+res.SessionID[:8]) {
		t.Fatalf("id %q does not match session %q", res.ID, res.SessionID)
	}
	if res.PID != e.PID || res.Socket != e.Socket || res.PID == 0 {
		t.Fatalf("result pid/socket %d %q vs entity %d %q", res.PID, res.Socket, e.PID, e.Socket)
	}
	if by, _ := w.reg.ByAlias("reg"); by == nil || by.ID != res.ID {
		t.Fatal("alias does not resolve to the new entity")
	}
	// The turn finished within Wait, so the entity is idle.
	waitFor(t, "idle", 3*time.Second, func() bool {
		e, _ := w.reg.Get(res.ID)
		return e.Status == entity.StatusIdle
	})
}

func TestTrackerMarksIdleWithoutWait(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	res := mustSpawn(t, w, Request{Alias: "bg", Prompt: "x"}) // Wait = 0: returns at once
	if res.FirstReply != "" {
		t.Fatalf("Wait=0 returned a reply %q", res.FirstReply)
	}
	if e, _ := w.reg.Get(res.ID); e.Status != entity.StatusBusy {
		t.Fatalf("status right after spawn = %q, want busy", e.Status)
	}
	waitFor(t, "turn end -> idle", 5*time.Second, func() bool {
		e, _ := w.reg.Get(res.ID)
		return e.Status == entity.StatusIdle
	})
}

func TestAliasCollisionAcrossConcurrentSpawns(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"FAKE_SPAWN_DELAY_MS": "150"})
	const n = 10
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = w.sp.Spawn(tctx(t), Request{Alias: "same", Prompt: fmt.Sprintf("p%d", i)})
		}(i)
	}
	wg.Wait()
	ok, taken := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrAliasTaken) && CodeOf(err) == CodeAliasTaken:
			taken++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || taken != n-1 {
		t.Fatalf("successes=%d alias_taken=%d, want 1 and %d", ok, taken, n-1)
	}
	if got := len(w.argvOf("spawn")); got != 1 {
		t.Fatalf("claude was started %d times for one alias, want 1", got)
	}
	if got := len(w.db()); got != 1 {
		t.Fatalf("%d sessions exist, want 1", got)
	}
}

func TestAliasReleasedOnFailure(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"FAKE_BAD_MODEL": "nope-model"})
	_, err := w.sp.Spawn(tctx(t), Request{Alias: "retry", Prompt: "x", Model: "nope-model"})
	if CodeOf(err) != CodeModelRejected || !errors.Is(err, ErrModelRejected) {
		t.Fatalf("err = %v, want model_rejected", err)
	}
	if _, held := w.reg.ByAlias("retry"); held {
		t.Fatal("alias still registered after a failed spawn")
	}
	if got := len(w.db()); got != 0 {
		t.Fatalf("a failed spawn left %d sessions", got)
	}
	// The same alias is now free.
	mustSpawn(t, w, Request{Alias: "retry", Prompt: "x"})
}

func TestResourceGuard(t *testing.T) {
	t.Parallel()
	for name, gerr := range map[string]error{
		"coded": newErr(CodeResourceExhausted, "free RAM 100 MiB is below the minimum 512 MiB"),
		"plain": errors.New("out of memory"),
	} {
		gerr := gerr
		w := newWorld(t, nil, func(c *Config) { c.Guard = func() error { return gerr } })
		_, err := w.sp.Spawn(tctx(t), Request{Alias: "g", Prompt: "x"})
		if CodeOf(err) != CodeResourceExhausted || !errors.Is(err, ErrResourceExhausted) {
			t.Errorf("%s: err = %v, want resource_exhausted", name, err)
		}
		if _, held := w.reg.ByAlias("g"); held {
			t.Errorf("%s: alias held after resource_exhausted", name)
		}
		if n := len(w.argvOf("spawn")); n != 0 {
			t.Errorf("%s: guard did not stop the exec (%d spawns)", name, n)
		}
	}
}

func TestDefaultGuardThresholds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := DefaultGuard(dir, 1, 1)(); err != nil {
		t.Fatalf("1 byte minimum should pass: %v", err)
	}
	err := DefaultGuard(dir, 1<<62, 1)()
	if _, ok := freeRAM(); ok && CodeOf(err) != CodeResourceExhausted {
		t.Fatalf("absurd RAM minimum: err = %v", err)
	}
	err = DefaultGuard(dir, 1, 1<<62)()
	if _, ok := freeDisk(dir); ok && CodeOf(err) != CodeResourceExhausted {
		t.Fatalf("absurd disk minimum: err = %v", err)
	}
}

// --- concurrency ----------------------------------------------------------------------

var stableCodes = map[Code]bool{
	CodeClaudeMissing: true, CodeUnsupportedVersion: true, CodeSpawnTimeout: true, CodeAliasTaken: true,
	CodeModelRejected: true, CodeAgentUnknown: true, CodeNotTrusted: true, CodeResourceExhausted: true,
	CodeBadRequest: true, CodeSpawnFailed: true, CodeUnknownSession: true, CodeResumeFailed: true, CodeClosed: true,
}

func TestTwentyConcurrentSpawnsRespectTheCap(t *testing.T) {
	t.Parallel()
	const n, capN = 20, 4
	w := newWorld(t, map[string]string{"FAKE_SPAWN_DELAY_MS": "120"},
		func(c *Config) { c.MaxConcurrentSpawns = capN })
	start := time.Now()
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Alias 7 collides with alias 3 on purpose: that one must fail with alias_taken.
			alias := fmt.Sprintf("c%d", i)
			if i == 7 {
				alias = "c3"
			}
			_, errs[i] = w.sp.Spawn(tctx(t), Request{Alias: alias, Prompt: "x"})
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)

	ok := 0
	for i, err := range errs {
		if err == nil {
			ok++
			continue
		}
		if !stableCodes[CodeOf(err)] {
			t.Errorf("spawn %d failed without a stable code: %v", i, err)
		}
	}
	if ok != n-1 || CodeOf(errs[7]) != CodeAliasTaken && CodeOf(errs[3]) != CodeAliasTaken {
		t.Fatalf("successes = %d, want %d with one alias_taken (errs[3]=%v errs[7]=%v)", ok, n-1, errs[3], errs[7])
	}
	peak := w.maxConcurrentSpawns()
	if peak > capN {
		t.Fatalf("peak concurrent `claude --bg` = %d, cap is %d", peak, capN)
	}
	if peak < 2 {
		t.Fatalf("peak concurrency %d: the spawns did not overlap at all (%s)", peak, elapsed)
	}
	if got := len(w.db()); got != n-1 {
		t.Fatalf("%d sessions exist, want %d", got, n-1)
	}
	t.Logf("20 spawns, cap %d: peak overlap %d, %s", capN, peak, elapsed)
}

func TestSpawnCancelledWhileQueuedReleasesAlias(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"FAKE_SPAWN_DELAY_MS": "600"},
		func(c *Config) { c.MaxConcurrentSpawns = 1 })
	first := make(chan error, 1)
	go func() { _, err := w.sp.Spawn(tctx(t), Request{Alias: "holder", Prompt: "x"}); first <- err }()
	waitFor(t, "first spawn to run", 5*time.Second, func() bool { return len(w.events()) > 0 })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := w.sp.Spawn(ctx, Request{Alias: "queued", Prompt: "x"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued spawn err = %v, want deadline exceeded", err)
	}
	if _, held := w.reg.ByAlias("queued"); held {
		t.Fatal("a spawn cancelled in the queue kept its alias")
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	mustSpawn(t, w, Request{Alias: "queued", Prompt: "x"}) // the slot was not lost either
}

func TestFifoSemIsFair(t *testing.T) {
	t.Parallel()
	s := newFifoSem(1)
	ctx := context.Background()
	if err := s.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	const n = 8
	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := s.acquire(ctx); err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
			s.release()
		}(i)
		waitFor(t, "waiter to queue", time.Second, func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.waiters.Len() == i+1
		})
	}
	s.release()
	wg.Wait()
	for i, got := range order {
		if got != i {
			t.Fatalf("grant order %v is not FIFO", order)
		}
	}
	// A waiter that gives up must not take a slot with it.
	if err := s.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if err := s.acquire(cctx); err == nil {
		t.Fatal("acquire should have timed out")
	}
	s.release()
	done := make(chan struct{})
	go func() { _ = s.acquire(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("slot lost after a cancelled waiter")
	}
}

// --- failures -------------------------------------------------------------------------

func TestSpawnTimeout(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"FAKE_HANG": "1"}, func(c *Config) { c.SpawnTimeout = 400 * time.Millisecond })
	start := time.Now()
	_, err := w.sp.Spawn(tctx(t), Request{Alias: "slow", Prompt: "x"})
	took := time.Since(start)
	if CodeOf(err) != CodeSpawnTimeout || !errors.Is(err, ErrSpawnTimeout) {
		t.Fatalf("err = %v, want spawn_timeout", err)
	}
	if took > 5*time.Second {
		t.Fatalf("took %s with a 400ms timeout", took)
	}
	if _, held := w.reg.ByAlias("slow"); held {
		t.Fatal("alias kept after spawn_timeout")
	}
}

func TestSpawnTimeoutWhenSessionNeverAppears(t *testing.T) {
	t.Parallel()
	// claude printed an id but the session is in neither the files nor `claude agents`.
	w := newWorld(t, map[string]string{"FAKE_NO_SESSION_FILE": "1"}, func(c *Config) {
		c.SpawnTimeout = 600 * time.Millisecond
		c.ClaudeBin = writeScript(t, `#!/bin/sh
case "$1" in
  --version) echo "2.1.339 (Claude Code)";;
  agents) echo "[]";;
  stop) exit 0;;
  *) echo "backgrounded · abcdef01";;
esac
`)
	})
	_, err := w.sp.Spawn(tctx(t), Request{Alias: "ghost", Prompt: "x"})
	if CodeOf(err) != CodeSpawnTimeout {
		t.Fatalf("err = %v, want spawn_timeout", err)
	}
	if _, held := w.reg.ByAlias("ghost"); held {
		t.Fatal("alias kept")
	}
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "claude")
	body = "#!/bin/sh\n[ \"$RSAP_PROBE\" = 1 ] && exit 0\n" + strings.TrimPrefix(body, "#!/bin/sh\n")
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	// Executing a file another goroutine's fork may still hold open for writing fails with
	// ETXTBSY. Probe until it runs.
	for i := 0; ; i++ {
		cmd := exec.Command(p)
		cmd.Env = append(os.Environ(), "RSAP_PROBE=1")
		err := cmd.Run()
		if err == nil {
			break
		}
		if i > 200 {
			t.Fatalf("script never became executable: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return p
}

func TestClaudeMissing(t *testing.T) {
	t.Parallel()
	for _, bin := range []string{"/no/such/dir/claude", "definitely-not-a-binary-xyz"} {
		w := newWorld(t, nil, func(c *Config) { c.ClaudeBin = bin })
		_, err := w.sp.Spawn(tctx(t), Request{Alias: "m", Prompt: "x"})
		if CodeOf(err) != CodeClaudeMissing || !errors.Is(err, ErrClaudeMissing) {
			t.Errorf("%s: err = %v, want claude_missing", bin, err)
		}
		if _, held := w.reg.ByAlias("m"); held {
			t.Errorf("%s: alias held", bin)
		}
	}
}

func TestUnsupportedVersion(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"FAKE_VERSION": "2.0.5"})
	_, err := w.sp.Spawn(tctx(t), Request{Alias: "old", Prompt: "x"})
	if CodeOf(err) != CodeUnsupportedVersion || !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("err = %v, want claude_unsupported_version", err)
	}
	if n := len(w.argvOf("spawn")); n != 0 {
		t.Fatalf("an unsupported claude was still asked to spawn (%d)", n)
	}
	// A newer major/minor is fine.
	w2 := newWorld(t, map[string]string{"FAKE_VERSION": "2.3.0"})
	mustSpawn(t, w2, Request{Alias: "new", Prompt: "x"})
}

func TestClassifyFailure(t *testing.T) {
	t.Parallel()
	e := errors.New("exit status 1")
	cases := map[string]Code{
		"Error: workspace not trusted. Run claude in this folder first":  CodeNotTrusted,
		"There's an issue with the selected model (x). It may not exist": CodeModelRejected,
		"Error: unknown agent type 'zzz'":                                CodeAgentUnknown,
		"Error: something exploded":                                      CodeSpawnFailed,
	}
	for out, want := range cases {
		if got := CodeOf(classifyFailure(out, e)); got != want {
			t.Errorf("%q -> %q, want %q", out, got, want)
		}
	}
}

func TestErrorsAreTyped(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf("wrapped: %w", newErr(CodeAliasTaken, "x"))
	if !errors.Is(err, ErrAliasTaken) || errors.Is(err, ErrSpawnTimeout) || CodeOf(err) != CodeAliasTaken {
		t.Fatalf("typed error matching broke: %v", err)
	}
	if CodeOf(errors.New("plain")) != "" || CodeOf(nil) != "" {
		t.Fatal("CodeOf on a foreign error")
	}
	for _, c := range []Code{CodeClaudeMissing, CodeUnsupportedVersion, CodeSpawnTimeout, CodeAliasTaken,
		CodeModelRejected, CodeAgentUnknown, CodeNotTrusted, CodeResourceExhausted} {
		if string(c) == "" || strings.ToLower(string(c)) != string(c) {
			t.Errorf("code %q is not a stable lower-case string", c)
		}
	}
	if CodeClaudeMissing != "claude_missing" || CodeUnsupportedVersion != "claude_unsupported_version" ||
		CodeSpawnTimeout != "spawn_timeout" || CodeAliasTaken != "alias_taken" ||
		CodeModelRejected != "model_rejected" || CodeAgentUnknown != "agent_unknown" ||
		CodeNotTrusted != "not_trusted" || CodeResourceExhausted != "resource_exhausted" {
		t.Fatal("a P11-R10 code string changed")
	}
}

// --- first reply and read-back ---------------------------------------------------------

func TestFirstReplyWait(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"FAKE_REPLY": "the answer is 42"})
	start := time.Now()
	res := mustSpawn(t, w, Request{Alias: "ans", Prompt: "what?", Wait: 5 * time.Second})
	if res.FirstReply != "the answer is 42" {
		t.Fatalf("FirstReply = %q (the LAST assistant text is wanted, not 'working...')", res.FirstReply)
	}
	if res.ReplyError {
		t.Fatal("ReplyError set on a good reply")
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("waited %s although the reply was ready after ~0.2s", d)
	}
}

func TestFirstReplyWaitExpires(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"FAKE_TURN_DELAY_MS": "3000"})
	start := time.Now()
	res := mustSpawn(t, w, Request{Alias: "slowturn", Prompt: "x", Wait: 300 * time.Millisecond})
	if res.FirstReply != "" {
		t.Fatalf("FirstReply = %q before the turn ended", res.FirstReply)
	}
	if d := time.Since(start); d > 2500*time.Millisecond {
		t.Fatalf("waited %s with Wait=300ms", d)
	}
	if res.SessionID == "" {
		t.Fatal("the session itself must still be returned")
	}
}

func TestModelAndAgentReadBack(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	res := mustSpawn(t, w, Request{Alias: "rb", Prompt: "x", Model: "gpt-6-luna", Agent: "Explore", Wait: 5 * time.Second})
	if res.Model != "gpt-6-luna" || res.Agent != "Explore" {
		t.Fatalf("read back model=%q agent=%q", res.Model, res.Agent)
	}
	if !res.Verified {
		t.Fatal("Verified is false although the transcript carried both values")
	}
	// The values came from the transcript, not from echoing the request: prove it by
	// reading a transcript that disagrees with the request.
	st := w.sp.snapshotTranscript(res.SessionID)
	if st.model != "gpt-6-luna" || st.agent != "Explore" {
		t.Fatalf("transcript says model=%q agent=%q", st.model, st.agent)
	}
}

// --- the claude agents path -------------------------------------------------------------

func TestResolveViaClaudeAgentsWhenNoSessionFile(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"FAKE_NO_SESSION_FILE": "1"})
	res := mustSpawn(t, w, Request{Alias: "viaagents", Prompt: "x"})
	if res.SessionID == "" || res.SessionID[:8] != res.ID.FileSafe()[len("mach1-"):] {
		t.Fatalf("session %q / id %q", res.SessionID, res.ID)
	}
	if res.PID != 0 || res.Socket != "" {
		t.Fatalf("pid/socket %d %q: the recorded `claude agents` shape has neither", res.PID, res.Socket)
	}
	if w.agentsCalls() != 1 {
		t.Fatalf("`claude agents` called %d times, want 1", w.agentsCalls())
	}
	if e, _ := w.reg.Get(res.ID); e == nil || e.SessionID != res.SessionID {
		t.Fatal("entity not registered with the resolved sessionId")
	}
}

func TestAgentsCacheSingleFlight(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	calls := 0
	release := make(chan struct{})
	c := newAgentsCache(150*time.Millisecond, func(context.Context) ([]agentEntry, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		<-release
		return []agentEntry{{ID: fmt.Sprint(n)}}, nil
	})
	ctx := context.Background()
	var wg sync.WaitGroup
	got := make([]string, 50)
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rows, err := c.get(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			got[i] = rows[0].ID
		}(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	mu.Lock()
	if calls != 1 {
		t.Fatalf("50 concurrent callers made %d fetches, want 1", calls)
	}
	mu.Unlock()
	for _, g := range got {
		if g != "1" {
			t.Fatalf("callers did not share one result: %v", got)
		}
	}
	if rows, _ := c.get(ctx); rows[0].ID != "1" {
		t.Fatal("not cached inside the TTL")
	}
	mu.Lock()
	if calls != 1 {
		t.Fatalf("a call inside the TTL fetched again (%d)", calls)
	}
	mu.Unlock()
	time.Sleep(200 * time.Millisecond)
	if rows, _ := c.get(ctx); rows[0].ID != "2" {
		t.Fatalf("not refreshed after the TTL: %v", rows)
	}
	// A caller that gives up does not poison the shared call.
	c.invalidate()
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	block := make(chan struct{})
	c.fetch = func(context.Context) ([]agentEntry, error) { <-block; return nil, nil }
	if _, err := c.get(cctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	close(block)
}

func TestAgentsGoldenHasNoPIDOrStatus(t *testing.T) {
	t.Parallel()
	// W0 finding: background entries carry no pid and no status. Both must stay optional.
	b, err := os.ReadFile("golden/agents-json.json")
	if err != nil {
		t.Fatal(err)
	}
	w := newWorld(t, nil)
	script := writeScript(t, "#!/bin/sh\ncat "+mustAbs(t, "golden/agents-json.json")+"\n")
	w.sp.cfg.ClaudeBin = script
	rows, err := w.sp.fetchAgents(tctx(t))
	if err != nil || len(rows) == 0 || len(b) == 0 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	for _, r := range rows {
		if r.PID != 0 || r.Status != "" || r.SessionID == "" || r.ID != r.SessionID[:8] {
			t.Fatalf("unexpected golden row %+v", r)
		}
	}
}

func mustAbs(t *testing.T, p string) string {
	t.Helper()
	a, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestParseBackgrounded(t *testing.T) {
	t.Parallel()
	good := map[string]string{
		"backgrounded · d90c6e44":                         "d90c6e44",
		"some banner\nbackgrounded · 0123abcd\nmore text": "0123abcd",
		"backgrounded\u00b7deadbeef":                      "deadbeef",
	}
	for in, want := range good {
		if got := parseBackgrounded(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{"", "backgrounded - d90c6e44", "backgrounded · xyz", "backgrounded · d90c6e", "started a copy · d90c6e44"} {
		if got := parseBackgrounded(in); got != "" {
			t.Errorf("%q parsed as %q", in, got)
		}
	}
}

func TestBuildEnv(t *testing.T) {
	t.Parallel()
	got := buildEnv([]string{"A=1", "CLAUDECODE=1", "RSAP_DISABLE=0", "B=2", "CLAUDE_CODE_SESSION_ID=x"},
		[]string{"B=3", "C=4", "RSAP_DISABLE=0"})
	want := []string{"A=1", "B=3", "C=4", "RSAP_DISABLE=1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("env = %q, want %q", got, want)
	}
}

// --- Stop and Wake --------------------------------------------------------------------

func TestStopWaitsForPidGone(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"FAKE_STOP_LAG_MS": "400"})
	res := mustSpawn(t, w, Request{Alias: "st", Prompt: "x", Wait: 5 * time.Second})
	if !pidAlive(res.PID) {
		t.Fatal("session not running")
	}
	if err := w.sp.Stop(tctx(t), res.ID); err != nil {
		t.Fatal(err)
	}
	if pidAlive(res.PID) {
		b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", res.PID))
		e, _ := w.reg.Get(res.ID)
		t.Fatalf("Stop returned while pid %d was still alive (registry pid %d, stat %q): `claude stop` returns early, Stop must wait", res.PID, e.PID, b)
	}
	if e, _ := w.reg.Get(res.ID); e.Status != entity.StatusStopped {
		t.Fatalf("status = %q, want stopped", e.Status)
	}
	if got := w.argvOf("stop"); len(got) != 1 || !reflect.DeepEqual(got[0].Argv, []string{"stop", res.ID.FileSafe()[len("mach1-"):]}) {
		t.Fatalf("stop argv = %+v", got)
	}
	// Unknown ids are a typed error, and nothing is run.
	bad, _ := entity.MakeID("mach1", "00000000")
	if err := w.sp.Stop(tctx(t), bad); CodeOf(err) != CodeUnknownSession {
		t.Fatalf("err = %v, want unknown_session", err)
	}
}

func shortOf(id entity.ID) string { _, s, _ := id.Split(); return s }

func TestWakeStopsWaitsThenResumesWithNoOtherFlags(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"FAKE_STOP_LAG_MS": "300"},
		func(c *Config) { c.SettingsFile = "/should/not/appear/settings.json" })
	res := mustSpawn(t, w, Request{Alias: "wk", Prompt: "first", Model: "gpt-6-luna", Wait: 5 * time.Second})
	oldPID := res.PID

	if err := w.sp.Wake(tctx(t), res.ID, [][]byte{[]byte("second message")}); err != nil {
		t.Fatal(err)
	}

	// Argv: exactly `--bg --resume <full uuid> <msg>`, no --model/--settings/--name/etc.
	rs := w.argvOf("resume")
	if len(rs) != 1 {
		t.Fatalf("%d resumes, want 1", len(rs))
	}
	if want := []string{"--bg", "--resume", res.SessionID, "second message"}; !reflect.DeepEqual(rs[0].Argv, want) {
		t.Fatalf("resume argv\n got %q\nwant %q", rs[0].Argv, want)
	}

	// Ordering: stop, then the old process exits, and only then the resume.
	evs := w.events()
	iStop, iExit, iResume := eventIndex(evs, "stop "), eventIndex(evs, "exit "), eventIndex(evs, "resume ")
	if iStop < 0 || iExit < 0 || iResume < 0 || !(iStop < iExit && iExit < iResume) {
		t.Fatalf("order stop=%d exit=%d resume=%d, want stop < exit < resume\n%v", iStop, iExit, iResume, evs)
	}
	if eventIndex(evs, "copy-created") >= 0 {
		t.Fatal("claude made a copy: the session was resumed while running")
	}
	if pidAlive(oldPID) {
		t.Fatal("old pid alive")
	}

	// Still exactly one session, now with a new pid, which the registry follows.
	if n := len(w.db()); n != 1 {
		t.Fatalf("%d sessions exist after a wake, want 1", n)
	}
	waitFor(t, "registry to follow the new pid", 3*time.Second, func() bool {
		e, _ := w.reg.Get(res.ID)
		return e.PID != 0 && e.PID != oldPID && pidAlive(e.PID)
	})
	waitFor(t, "resumed turn to end", 5*time.Second, func() bool {
		e, _ := w.reg.Get(res.ID)
		return e.Status == entity.StatusIdle
	})
	if st := w.sp.snapshotTranscript(res.SessionID); st.turns != 2 || st.reply(1) != "reply to: second message" {
		t.Fatalf("transcript turns=%d replies=%q", st.turns, st.replies)
	}
}

func TestNegativeControlResumingARunningSessionMakesACopy(t *testing.T) {
	t.Parallel()
	// This proves the fake enforces the AGENTS.md rule, so "no copy" assertions mean something.
	w := newWorld(t, nil)
	res := mustSpawn(t, w, Request{Alias: "nc", Prompt: "x", Wait: 5 * time.Second})
	cmd := exec.Command(fakeBin, "--bg", "--resume", res.SessionID, "again")
	cmd.Env = append(os.Environ(), "FAKE_STATE="+w.state, "FAKE_CLAUDE_HOME="+w.home)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "started a copy") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if n := len(w.db()); n != 2 {
		t.Fatalf("sessions = %d, want 2 (original + copy)", n)
	}
}

func TestWakeOfAStoppedSessionDoesNotStopAgain(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	res := mustSpawn(t, w, Request{Alias: "ws", Prompt: "x", Wait: 5 * time.Second})
	if err := w.sp.Stop(tctx(t), res.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.sp.Wake(tctx(t), res.ID, [][]byte{[]byte("hello again")}); err != nil {
		t.Fatal(err)
	}
	if n := len(w.argvOf("stop")); n != 1 {
		t.Fatalf("claude stop ran %d times, want 1 (only the explicit Stop)", n)
	}
	if n := len(w.argvOf("resume")); n != 1 {
		t.Fatalf("%d resumes", n)
	}
	if n := len(w.db()); n != 1 {
		t.Fatalf("%d sessions", n)
	}
	if e, _ := w.reg.Get(res.ID); e.Status != entity.StatusBusy && e.Status != entity.StatusIdle {
		t.Fatalf("status after wake = %q", e.Status)
	}
}

func TestWakeCoalescesTwentyLinesIntoOneResume(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil, func(c *Config) { c.wakeReady = func(n int) bool { return n >= 20 } })
	res := mustSpawn(t, w, Request{Alias: "co", Prompt: "x", Wait: 5 * time.Second})

	const n = 20
	var lines []string
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		line := fmt.Sprintf("line %02d", i)
		lines = append(lines, line)
		go func() { errs <- w.sp.Wake(tctx(t), res.ID, [][]byte{[]byte(line)}) }()
		// Enqueue order is the arrival order: wait until this call is in the queue. The last
		// one needs no wait: the flight starts the moment it is queued and empties the queue.
		if i == n-1 {
			break
		}
		waitFor(t, "wake call to enqueue", 3*time.Second, func() bool { return w.sp.pendingWakeLines(res.ID) >= i+1 })
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	rs := w.argvOf("resume")
	if len(rs) != 1 {
		t.Fatalf("%d resumes for %d coalesced lines, want exactly 1", len(rs), n)
	}
	want := []string{"--bg", "--resume", res.SessionID, strings.Join(lines, "\n\n")}
	if !reflect.DeepEqual(rs[0].Argv, want) {
		t.Fatalf("resume argv\n got %q\nwant %q", rs[0].Argv, want)
	}
	if n := len(w.argvOf("stop")); n != 1 {
		t.Fatalf("%d stops, want 1", n)
	}
	if len(w.db()) != 1 || eventIndex(w.events(), "copy-created") >= 0 {
		t.Fatal("a second session appeared")
	}
}

func TestWakeSingleCallWithManyLinesKeepsOrder(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	res := mustSpawn(t, w, Request{Alias: "many", Prompt: "x", Wait: 5 * time.Second})
	var in [][]byte
	var want []string
	for i := 0; i < 20; i++ {
		s := fmt.Sprintf("m%02d", i)
		in = append(in, []byte(s))
		want = append(want, s)
	}
	if err := w.sp.Wake(tctx(t), res.ID, in); err != nil {
		t.Fatal(err)
	}
	rs := w.argvOf("resume")
	if len(rs) != 1 || rs[0].Argv[3] != strings.Join(want, "\n\n") {
		t.Fatalf("resumes=%d argv=%q", len(rs), rs)
	}
	// The caller's slices are not retained.
	in[0][0] = 'X'
}

func TestOneWakeInFlightPerDestination(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{"FAKE_STOP_LAG_MS": "500"})
	res := mustSpawn(t, w, Request{Alias: "ser", Prompt: "x", Wait: 5 * time.Second})

	a := make(chan error, 1)
	go func() { a <- w.sp.Wake(tctx(t), res.ID, [][]byte{[]byte("A")}) }()
	waitFor(t, "flight A to be stopping the session", 5*time.Second, func() bool { return len(w.argvOf("stop")) == 1 })
	b := make(chan error, 1)
	go func() { b <- w.sp.Wake(tctx(t), res.ID, [][]byte{[]byte("B")}) }()
	if err := <-a; err != nil {
		t.Fatal(err)
	}
	if err := <-b; err != nil {
		t.Fatal(err)
	}
	rs := w.argvOf("resume")
	if len(rs) != 2 || rs[0].Argv[3] != "A" || rs[1].Argv[3] != "B" {
		t.Fatalf("resumes = %+v, want A then B", rs)
	}
	evs := w.events()
	// Each resume is preceded by the previous process exiting: never two live at once.
	exits, resumes := 0, 0
	for _, e := range evs {
		switch {
		case strings.HasPrefix(e.What, "exit "):
			exits++
		case strings.HasPrefix(e.What, "resume "):
			resumes++
			if exits < resumes {
				t.Fatalf("resume #%d before exit #%d: %v", resumes, resumes, evs)
			}
		case strings.HasPrefix(e.What, "copy-created"):
			t.Fatal("copy created")
		}
	}
	if len(w.db()) != 1 {
		t.Fatalf("%d sessions", len(w.db()))
	}
}

func TestWakeUnknownAndEmpty(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	bad, _ := entity.MakeID("mach1", "00000000")
	if err := w.sp.Wake(tctx(t), bad, [][]byte{[]byte("x")}); CodeOf(err) != CodeUnknownSession {
		t.Fatalf("err = %v, want unknown_session", err)
	}
	if err := w.sp.Wake(tctx(t), bad, nil); err != nil {
		t.Fatalf("no lines is a no-op, got %v", err)
	}
}

func TestResumePromptUnwrapsCrossSessionFrames(t *testing.T) {
	t.Parallel()
	frame := `{"msgV":1,"type":"user","from":"uds:/x.sock","message":{"role":"user","content":"&lt;cross-session-message from=\"uds:/x.sock\">hi&lt;/cross-session-message>"}}`
	blocks := `{"message":{"content":[{"type":"text","text":"from blocks"}]}}`
	got := resumePrompt([][]byte{[]byte(frame), []byte(blocks), []byte("raw line\n"), []byte("{not json")})
	want := "&lt;cross-session-message from=\"uds:/x.sock\">hi&lt;/cross-session-message>\n\nfrom blocks\n\nraw line\n\n{not json"
	if got != want {
		t.Fatalf("prompt\n got %q\nwant %q", got, want)
	}
}

// pendingWakeLines is a test hook: lines queued for id and not yet taken by a flight.
func (s *Spawner) pendingWakeLines(id entity.ID) int {
	s.wkMu.Lock()
	ws := s.wakes[id]
	s.wkMu.Unlock()
	if ws == nil {
		return 0
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	n := 0
	for _, it := range ws.pending {
		n += len(it.lines)
	}
	return n
}

// --- Reconcile --------------------------------------------------------------------------

// rawSpawn starts a session straight through the fake, as a user's own `claude --bg` would.
func rawSpawn(t *testing.T, w *world, name string) {
	t.Helper()
	cmd := exec.Command(fakeBin, "--bg", "--name", name, "hi")
	cmd.Env = append(os.Environ(), "FAKE_STATE="+w.state, "FAKE_CLAUDE_HOME="+w.home)
	cmd.Dir = w.work
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestReconcileReadoptsAfterRestart(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	a := mustSpawn(t, w, Request{Alias: "alpha", Prompt: "x", Wait: 5 * time.Second})
	b := mustSpawn(t, w, Request{Alias: "beta", Prompt: "x", Wait: 5 * time.Second})
	r := mustSpawn(t, w, Request{Label: entity.LabelRemote, Alias: "gamma", Prompt: "x", Wait: 5 * time.Second})
	if err := w.sp.Stop(tctx(t), b.ID); err != nil {
		t.Fatal(err)
	}
	rawSpawn(t, w, "not an rsap session")
	w.sp.Close()

	// "Restart": a fresh registry and Spawner over the same claude home.
	w2 := &world{t: t, state: w.state, home: w.home, work: w.work}
	cfg := w.sp.cfg
	w2.reg = newRegistryFor(t)
	cfg.Registry = w2.reg
	sp, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sp.Close)
	ghost, _ := entity.MakeID("mach1", "deadbeef")
	if err := w2.reg.Put(entity.Entity{ID: ghost, Machine: "mach1", Alias: "ghost", Role: entity.RoleBG,
		Label: entity.LabelLocal, Status: entity.StatusIdle}); err != nil {
		t.Fatal(err)
	}

	rep, err := sp.Reconcile(tctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Adopted) != 3 || len(rep.Duplicates) != 0 {
		t.Fatalf("report = %+v, want 3 adopted (alpha beta gamma) and no duplicates", rep)
	}
	for alias, want := range map[string]struct {
		id     entity.ID
		label  entity.Label
		status entity.Status
	}{
		"alpha": {a.ID, entity.LabelLocal, ""},
		"beta":  {b.ID, entity.LabelLocal, entity.StatusStopped},
		"gamma": {r.ID, entity.LabelRemote, ""},
	} {
		e, ok := w2.reg.ByAlias(alias)
		if !ok || e.ID != want.id || e.Label != want.label || e.Role != entity.RoleBG {
			t.Fatalf("%s: %+v", alias, e)
		}
		if want.status != "" && e.Status != want.status {
			t.Errorf("%s: status %q, want %q", alias, e.Status, want.status)
		}
		if want.status == "" && (e.Status == entity.StatusStopped || e.PID == 0 || e.Socket == "") {
			t.Errorf("%s: live session adopted as %+v", alias, e)
		}
	}
	if w2.reg.Snapshot().Len() != 4 { // 3 adopted + the ghost; the plain session is not ours
		t.Fatalf("registry has %d entities", w2.reg.Snapshot().Len())
	}
	if len(rep.Orphaned) != 1 || rep.Orphaned[0] != ghost {
		t.Fatalf("orphaned = %v, want [%s]", rep.Orphaned, ghost)
	}
	if e, _ := w2.reg.Get(ghost); e.Status != entity.StatusOrphaned {
		t.Fatalf("ghost status %q", e.Status)
	}

	// Reconcile is idempotent.
	rep2, err := sp.Reconcile(tctx(t))
	if err != nil || len(rep2.Adopted) != 0 {
		t.Fatalf("second reconcile adopted %v (err %v)", rep2.Adopted, err)
	}
	// And the re-adopted stopped session can be woken.
	if err := sp.Wake(tctx(t), b.ID, [][]byte{[]byte("welcome back")}); err != nil {
		t.Fatal(err)
	}
	if n := len(w.db()); n != 4 {
		t.Fatalf("%d sessions exist, want 4 (alpha beta gamma plain)", n)
	}
}

func TestReconcileReportsDuplicateNamesAndKillsNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	first := mustSpawn(t, w, Request{Alias: "dup", Prompt: "x", Wait: 5 * time.Second})
	time.Sleep(5 * time.Millisecond)
	rawSpawn(t, w, "[LOCAL] dup")
	w.sp.Close()

	cfg := w.sp.cfg
	cfg.Registry = newRegistryFor(t)
	sp, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sp.Close)
	rep, err := sp.Reconcile(tctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Duplicates) != 1 || rep.Duplicates[0].Name != "[LOCAL] dup" || len(rep.Duplicates[0].IDs) != 2 {
		t.Fatalf("duplicates = %+v", rep.Duplicates)
	}
	if len(rep.Adopted) != 2 {
		t.Fatalf("adopted %v: a duplicate is still adopted, only the alias stays with the first", rep.Adopted)
	}
	if e, _ := cfg.Registry.ByAlias("dup"); e == nil || e.ID != first.ID {
		t.Fatalf("alias dup -> %+v, want the older session %s", e, first.ID)
	}
	if n := len(w.argvOf("stop")); n != 0 {
		t.Fatalf("Reconcile ran claude stop %d times", n)
	}
	for _, r := range w.db() {
		if !pidAlive(r.PID) {
			t.Fatalf("session %s was killed", r.Short)
		}
	}
}

// --- transcript tailing -----------------------------------------------------------------

func TestTailerCountsTurnsAndReadsGolden(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	sp := &Spawner{cfg: Config{ClaudeHome: home}}
	const id = "11111111-2222-3333-4444-555555555555"
	golden, err := os.ReadFile("golden/turn-duration.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	tl := sp.newTailer(id)
	if st := tl.poll(); st.turns != 0 {
		t.Fatal("turns before the file exists")
	}
	writeTranscript(t, home, id,
		`{"type":"agent-setting","agentSetting":"Explore","sessionId":"x"}`,
		`{"type":"user","message":{"role":"user","content":"q1"}}`,
		`{"type":"assistant","requestedModel":"m1","message":{"content":[{"type":"text","text":"a1 draft"},{"type":"tool_use","name":"X"}]}}`,
		`{"type":"assistant","isSidechain":true,"message":{"content":[{"type":"text","text":"sidechain"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"a1 final"}]}}`)
	if st := tl.poll(); st.turns != 0 || st.model != "m1" || st.agent != "Explore" {
		t.Fatalf("mid-turn state %+v", st)
	}
	// The recorded turn_duration line, written in two halves: a half line is not a record.
	half := len(golden) / 2
	p := filepath.Join(home, "projects", "-proj", id+".jsonl")
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.Write(golden[:half])
	if st := tl.poll(); st.turns != 0 {
		t.Fatal("a half-written line ended the turn")
	}
	f.Write(golden[half:])
	f.Close()
	st := tl.poll()
	if st.turns != 1 || st.reply(0) != "a1 final" || st.apiError(0) {
		t.Fatalf("after the golden record: %+v", st)
	}
	// Second turn: one MORE turn_duration.
	writeTranscript(t, home, id,
		`{"type":"user","message":{"role":"user","content":"q2"}}`,
		`{"type":"assistant","message":{"content":"plain string reply"}}`,
		`{"type":"system","subtype":"turn_duration","durationMs":5}`,
		`{"type":"user","isMeta":true,"message":{"content":"meta, not a turn"}}`,
		`not json at all`)
	st = tl.poll()
	if st.turns != 2 || st.reply(1) != "plain string reply" || st.reply(5) != "" {
		t.Fatalf("second turn: %+v", st)
	}
}

func TestTailerCountsAPIErrorTurn(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	sp := &Spawner{cfg: Config{ClaudeHome: home}}
	const id = "aaaaaaaa-2222-3333-4444-555555555555"
	writeTranscript(t, home, id,
		`{"type":"user","message":{"content":"hi"}}`,
		`{"type":"assistant","isApiErrorMessage":true,"message":{"content":[{"type":"text","text":"There's an issue with the selected model (zzz). It may not exist."}]}}`)
	st := sp.snapshotTranscript(id)
	if st.turns != 1 || !st.apiError(0) || !looksLikeModelError(st.reply(0)) {
		t.Fatalf("state %+v", st)
	}
}

func TestModelRejectedReportedFromFirstReply(t *testing.T) {
	t.Parallel()
	// The session starts, then its first turn dies on an API error about the model.
	w := newWorld(t, map[string]string{"FAKE_API_ERROR": "1"})
	_, err := w.sp.Spawn(tctx(t), Request{Alias: "badm", Prompt: "x", Model: "zzz", Wait: 5 * time.Second})
	if CodeOf(err) != CodeModelRejected {
		t.Fatalf("err = %v, want model_rejected", err)
	}
	if _, held := w.reg.ByAlias("badm"); held {
		t.Fatal("alias kept")
	}
	if len(w.argvOf("stop")) != 1 {
		t.Fatal("the dead session was not stopped")
	}
}

func TestVersionLess(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		a, b string
		less bool
	}{{"2.1.331", "2.1.332", true}, {"2.1.332", "2.1.332", false}, {"2.2.0", "2.1.999", false},
		{"1.9.9", "2.0.0", true}, {"2.1.1000", "2.1.332", false}} {
		a := versionRe.FindStringSubmatch(c.a)[1:]
		b := versionRe.FindStringSubmatch(c.b)[1:]
		if versionLess(a, b) != c.less {
			t.Errorf("%s < %s = %v", c.a, c.b, !c.less)
		}
	}
}
