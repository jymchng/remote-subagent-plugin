package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type fixOut struct {
	OK      bool
	Fixed   []fixAction
	Refused []fixAction `json:"fix_refused"`
	Checks  []struct{ Name, Level, Detail, Fix string }
}

func (e *env) fix(t *testing.T, args ...string) (fixOut, string, int) {
	t.Helper()
	so, se, code := e.run(nil, append([]string{"doctor", "--fix", "--json"}, args...)...)
	var f fixOut
	if err := json.Unmarshal([]byte(so), &f); err != nil {
		t.Fatalf("doctor --fix --json: %v %q %q", err, so, se)
	}
	return f, so, code
}

func (f fixOut) did(action, path string) bool {
	for _, a := range f.Fixed {
		if a.Action == action && a.Path == path {
			return true
		}
	}
	return false
}

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}

// deadPID returns the pid of a process that has exited.
func deadPID(t *testing.T) int {
	t.Helper()
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return c.Process.Pid
}

func TestFixModes(t *testing.T) {
	e := newEnv(t)
	h := filepath.Join(e.root, "h")
	os.MkdirAll(h, 0o755)
	os.Chmod(h, 0o755)
	tok := filepath.Join(h, "hook.token")
	other := filepath.Join(h, "something.log")
	good := filepath.Join(h, "mine.txt")
	os.WriteFile(tok, []byte("tok"), 0o644)
	os.WriteFile(other, []byte("x"), 0o664)
	os.WriteFile(good, []byte("x"), 0o600)
	os.Chmod(tok, 0o644)
	os.Chmod(other, 0o664)

	f, so, _ := e.fix(t)
	if !f.did("chmod", h) || !f.did("chmod", tok) || !f.did("chmod", other) || f.did("chmod", good) {
		t.Fatalf("actions: %+v", f.Fixed)
	}
	if mode(t, h) != 0o700 || mode(t, tok) != 0o600 || mode(t, other) != 0o600 {
		t.Fatalf("modes: %o %o %o", mode(t, h), mode(t, tok), mode(t, other))
	}
	for _, c := range f.Checks { // re-run after fixing: the mode failures are gone
		if strings.Contains(c.Name, "mode") && c.Level == "fail" {
			t.Errorf("still failing after fix: %+v\n%s", c, so)
		}
	}
	// Idempotent.
	f, _, _ = e.fix(t)
	if len(f.Fixed) != 0 || len(f.Refused) != 0 {
		t.Fatalf("second run did something: %+v %+v", f.Fixed, f.Refused)
	}
}

func TestFixCreatesHome(t *testing.T) {
	e := newEnv(t)
	h := filepath.Join(e.root, "h")
	f, _, _ := e.fix(t)
	if !f.did("mkdir", h) || mode(t, h) != 0o700 {
		t.Fatalf("%+v", f.Fixed)
	}
	// And the human output names it.
	os.RemoveAll(h)
	so, _, _ := e.run(nil, "doctor", "--fix")
	if !strings.Contains(so, "fixed: mkdir "+h) || !strings.Contains(so, "checks after --fix") {
		t.Fatalf("human output:\n%s", so)
	}
	// It never started the daemon.
	if _, _, code := e.run(nil, "status"); code != ExitNotRunning {
		t.Fatalf("--fix started the daemon: %d", code)
	}
}

func TestFixStaleFiles(t *testing.T) {
	e := newEnv(t)
	h := filepath.Join(e.root, "h")
	os.MkdirAll(h, 0o700)
	port, pidf := filepath.Join(h, "hook.port"), filepath.Join(h, "rsapd.pid")
	dead := deadPID(t)
	os.WriteFile(port, []byte("45999\n"), 0o600)
	os.WriteFile(pidf, []byte(itoa(dead)+"\n"), 0o600)
	other := filepath.Join(h, "keep.me")
	os.WriteFile(other, []byte("x"), 0o600)

	f, _, _ := e.fix(t)
	if !f.did("remove", port) || !f.did("remove", pidf) {
		t.Fatalf("%+v %+v", f.Fixed, f.Refused)
	}
	for _, p := range []string{port, pidf} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still exists", p)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("--fix deleted an unrelated file")
	}
	if f, _, _ = e.fix(t); len(f.Fixed) != 0 {
		t.Fatalf("not idempotent: %+v", f.Fixed)
	}

	// A pid file naming a live process is left alone even though no daemon answers.
	os.WriteFile(pidf, []byte(itoa(os.Getpid())+"\n"), 0o600)
	f, _, _ = e.fix(t)
	if f.did("remove", pidf) || len(f.Refused) == 0 {
		t.Fatalf("%+v %+v", f.Fixed, f.Refused)
	}
	if _, err := os.Stat(pidf); err != nil {
		t.Fatal("removed the pid file of a live process")
	}
	os.Remove(pidf) // the cleanup runs `rsap down`, which would SIGTERM this test process
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestFixLeavesLiveDaemonAlone(t *testing.T) {
	e := newEnv(t)
	e.up()
	os.Chmod(filepath.Join(e.root, "h"), 0o700)
	h := filepath.Join(e.root, "h")
	before := map[string][]byte{}
	for _, n := range []string{"hook.port", "rsapd.pid", "hook.token"} {
		b, err := os.ReadFile(filepath.Join(h, n))
		if err != nil {
			t.Fatal(err)
		}
		before[n] = b
	}
	pid, _ := readPIDFileForTest(t, filepath.Join(h, "rsapd.pid"))
	f, so, code := e.fix(t)
	if code != 0 || len(f.Fixed) != 0 || len(f.Refused) != 0 {
		t.Fatalf("%d %+v %+v\n%s", code, f.Fixed, f.Refused, so)
	}
	for n, b := range before {
		got, err := os.ReadFile(filepath.Join(h, n))
		if err != nil || string(got) != string(b) {
			t.Fatalf("%s changed: %v", n, err)
		}
	}
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("the daemon is gone")
	}
	if _, _, code := e.run(nil, "status"); code != 0 {
		t.Fatalf("daemon not running after --fix: %d", code)
	}
	// A loose token is fixed while the daemon keeps running.
	os.Chmod(filepath.Join(h, "hook.token"), 0o644)
	f, _, _ = e.fix(t)
	if !f.did("chmod", filepath.Join(h, "hook.token")) {
		t.Fatalf("%+v", f.Fixed)
	}
	if _, _, code := e.run(nil, "status"); code != 0 {
		t.Fatal("daemon stopped by --fix")
	}
}

func readPIDFileForTest(t *testing.T, p string) (int, bool) {
	t.Helper()
	pid, _, ok := readPIDFile(p)
	if !ok {
		t.Fatalf("no pid in %s", p)
	}
	return pid, ok
}

const httpStartDoc = `{"hooks":{
  "SessionStart":[{"hooks":[{"type":"http","url":"http://127.0.0.1:47318/v2/hook/sessionstart","timeout":7}]}],
  "PreToolUse":[{"matcher":"Agent|Task","hooks":[{"type":"command","command":"rsap hook pretooluse"}]}]},
  "other":{"keep":[1,2,3]}}`

func TestFixHooksFile(t *testing.T) {
	e := newEnv(t)
	p := filepath.Join(e.root, "hooks.json")
	os.WriteFile(p, []byte(httpStartDoc), 0o640)

	f, so, _ := e.fix(t, "--hooks", p)
	if !f.did("rewrite-hooks", p) {
		t.Fatalf("%+v %+v\n%s", f.Fixed, f.Refused, so)
	}
	bak, err := os.ReadFile(p + ".bak")
	if err != nil || string(bak) != httpStartDoc {
		t.Fatalf("backup is not the original: %v", err)
	}
	var doc struct {
		Hooks map[string][]struct {
			Hooks []map[string]any
		}
		Other map[string]any `json:"other"`
	}
	b, _ := os.ReadFile(p)
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("rewritten file is invalid: %v\n%s", err, b)
	}
	h := doc.Hooks["SessionStart"][0].Hooks[0]
	if h["type"] != "command" || h["command"] != rsapBin+" hook sessionstart" || h["url"] != nil || h["timeout"] != float64(7) {
		t.Fatalf("hook: %+v", h)
	}
	if doc.Hooks["PreToolUse"][0].Hooks[0]["command"] != "rsap hook pretooluse" || doc.Other["keep"] == nil {
		t.Fatalf("other content changed: %s", b)
	}
	if mode(t, p) != 0o640 {
		t.Errorf("mode %o", mode(t, p))
	}
	// The lint is now clean for SessionStart.
	for _, c := range f.Checks {
		if strings.HasPrefix(c.Name, "hooks ") && c.Level == "fail" {
			t.Errorf("hooks still failing: %+v", c)
		}
	}
	// Idempotent: nothing left to convert; the .bak is not touched.
	f, _, _ = e.fix(t, "--hooks", p)
	if len(f.Fixed) != 0 || len(f.Refused) != 0 {
		t.Fatalf("second run: %+v %+v", f.Fixed, f.Refused)
	}
	if b2, _ := os.ReadFile(p + ".bak"); string(b2) != httpStartDoc {
		t.Fatal("backup modified")
	}
}

func TestFixHooksRefusesWhenBakExists(t *testing.T) {
	e := newEnv(t)
	p := filepath.Join(e.root, "hooks.json")
	os.WriteFile(p, []byte(httpStartDoc), 0o644)
	os.WriteFile(p+".bak", []byte("precious"), 0o644)
	f, _, _ := e.fix(t, "--hooks", p)
	if f.did("rewrite-hooks", p) || len(f.Refused) != 1 || !strings.Contains(f.Refused[0].Detail, "already exists") {
		t.Fatalf("%+v %+v", f.Fixed, f.Refused)
	}
	if b, _ := os.ReadFile(p); string(b) != httpStartDoc {
		t.Fatal("hooks file was modified")
	}
	if b, _ := os.ReadFile(p + ".bak"); string(b) != "precious" {
		t.Fatal(".bak was overwritten")
	}
}

func TestFixHooksLeavesGoodFileAlone(t *testing.T) {
	e := newEnv(t)
	good := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"rsap hook sessionstart"}]}],
 "PreToolUse":[{"matcher":"Agent","hooks":[{"type":"command","command":"rsap hook pretooluse"}]}]}}`
	p := filepath.Join(e.root, "hooks.json")
	os.WriteFile(p, []byte(good), 0o644)
	bad := filepath.Join(e.root, "bad.json")
	os.WriteFile(bad, []byte(`{"hooks": {`), 0o644)
	f, _, _ := e.fix(t, "--hooks", p, "--hooks", bad)
	if len(f.Fixed) != 1 || f.Fixed[0].Action != "mkdir" || len(f.Refused) != 0 {
		t.Fatalf("%+v %+v", f.Fixed, f.Refused)
	}
	if b, _ := os.ReadFile(p); string(b) != good {
		t.Fatal("good file modified")
	}
	if b, _ := os.ReadFile(bad); string(b) != `{"hooks": {` {
		t.Fatal("invalid file modified")
	}
	for _, q := range []string{p + ".bak", bad + ".bak"} {
		if _, err := os.Stat(q); err == nil {
			t.Fatalf("%s created", q)
		}
	}
}
