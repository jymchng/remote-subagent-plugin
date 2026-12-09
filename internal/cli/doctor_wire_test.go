package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeSession writes <ClaudeHome>/sessions/<pid>.json for a live pid (the test process).
func (e *env) writeSession(t *testing.T, mod func(m map[string]any)) string {
	t.Helper()
	sd := filepath.Join(e.root, "ch", "sessions")
	if err := os.MkdirAll(sd, 0o755); err != nil {
		t.Fatal(err)
	}
	m := map[string]any{
		"pid": os.Getpid(), "sessionId": "abcdef12-0000-4000-8000-000000000001", "cwd": e.root,
		"procStart": "429124733", "kind": "interactive", "messagingSocketPath": filepath.Join(e.root, "s.sock"),
		"version": "2.1.336", "status": "idle", "name": "x",
	}
	if mod != nil {
		mod(m)
	}
	b, _ := json.Marshal(m)
	p := filepath.Join(sd, fmt.Sprint(os.Getpid())+".json")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func wireChecks(d doctorOut) (out []string) {
	for _, c := range d.Checks {
		if strings.HasPrefix(c.Name, "wire ") {
			out = append(out, c.Name+"="+c.Level)
		}
	}
	return
}

func (d doctorOut) find(prefix string) (c struct{ Name, Level, Detail, Fix string }, ok bool) {
	for _, c := range d.Checks {
		if strings.HasPrefix(c.Name, prefix) {
			return c, true
		}
	}
	return c, false
}

func TestDoctorWireGood(t *testing.T) {
	e := newEnv(t)
	e.writeSession(t, nil)
	// A .key file next to it must never be opened: make it unreadable.
	key := filepath.Join(e.root, "ch", "sessions", fmt.Sprint(os.Getpid())+"."+strings.Repeat("ab", 32)+".key")
	if err := os.WriteFile(key, []byte("secret"), 0o000); err != nil {
		t.Fatal(err)
	}
	d, so, _ := e.doctor("--wire")
	for _, name := range []string{"wire session files", "wire parse", "wire rewrite", "wire router", "wire claude version"} {
		if c, ok := d.find(name); !ok || c.Level != "ok" {
			t.Errorf("%s: %+v\n%s", name, c, so)
		}
	}
	if c, _ := d.find("wire session files"); !strings.Contains(c.Detail, "1 live session file") || !strings.Contains(c.Detail, "2.1.336") {
		t.Errorf("detail: %q", c.Detail)
	}
	for _, c := range d.Checks {
		if strings.HasPrefix(c.Name, "wire session ") && c.Name != "wire session files" {
			t.Errorf("unexpected per-session finding: %+v", c)
		}
	}
	// Only the wire section is conditional: without --wire there are no wire checks.
	if d, _, _ := e.doctor(); len(wireChecks(d)) != 0 {
		t.Fatalf("wire checks without --wire: %v", wireChecks(d))
	}
	// The daemon is down and the exit code reflects only the daemon check, never --wire.
	if _, _, code := e.run(nil, "doctor", "--wire"); code != ExitGeneric {
		t.Fatalf("exit %d: the down daemon is the only failure", code)
	}
	// The real RSAP_HOME was never created by --wire.
	if _, err := os.Stat(filepath.Join(e.root, "h")); err == nil {
		t.Fatal("--wire created RSAP_HOME")
	}
}

func TestDoctorWireMissingField(t *testing.T) {
	e := newEnv(t)
	e.writeSession(t, func(m map[string]any) {
		delete(m, "messagingSocketPath")
		m["pid"] = fmt.Sprint(os.Getpid()) // wrong type
		m["version"] = "2.1.338"
	})
	d, so, _ := e.doctor("--wire")
	c, ok := d.find("wire session " + fmt.Sprint(os.Getpid()))
	if !ok || c.Level != "warn" {
		t.Fatalf("want a warn for the entry:\n%s", so)
	}
	for _, want := range []string{"messagingSocketPath missing", "pid is a string", "2.1.338"} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("detail %q lacks %q", c.Detail, want)
		}
	}
	if c.Fix == "" {
		t.Error("no fix hint")
	}
	// A warning alone does not fail: the other wire checks pass.
	if s, _ := d.find("wire router"); s.Level != "ok" {
		t.Errorf("router: %+v", s)
	}
	if !strings.Contains(so, "WARN") && !strings.Contains(so, `"warn"`) {
		t.Errorf("no warn: %s", so)
	}
}

func TestDoctorWireNoSessionsDir(t *testing.T) {
	e := newEnv(t)
	os.RemoveAll(filepath.Join(e.root, "ch"))
	d, so, _ := e.doctor("--wire")
	if c, ok := d.find("wire session files"); !ok || c.Level != "warn" || !strings.Contains(c.Detail, "does not exist") || c.Fix == "" {
		t.Fatalf("%+v\n%s", c, so)
	}
	for _, n := range []string{"wire parse", "wire rewrite", "wire router"} {
		if c, _ := d.find(n); c.Level != "ok" {
			t.Errorf("%s must not depend on sessions: %+v", n, c)
		}
	}
}

func TestDoctorWireStaleSessionSkipped(t *testing.T) {
	e := newEnv(t)
	sd := filepath.Join(e.root, "ch", "sessions")
	os.MkdirAll(sd, 0o755)
	// pid 2^22+1 is beyond the default pid_max on this host class and not alive.
	os.WriteFile(filepath.Join(sd, "4194999.json"), []byte(`{"pid":4194999}`), 0o644)
	d, _, _ := e.doctor("--wire")
	if c, _ := d.find("wire session files"); c.Level != "ok" || !strings.Contains(c.Detail, "no live session files") {
		t.Fatalf("%+v", c)
	}
}

func TestDoctorWireClaudeOutOfRange(t *testing.T) {
	e := newEnv(t)
	e.vars = append(e.vars, "FAKE_VERSION=2.1.400")
	e.writeSession(t, nil)
	d, _, _ := e.doctor("--wire")
	if c, _ := d.find("wire claude version"); c.Level != "warn" || !strings.Contains(c.Detail, "2.1.400") || c.Fix == "" {
		t.Fatalf("%+v", c)
	}
	// Out of range alone is a warning, not a failure of the wire section.
	for _, n := range []string{"wire parse", "wire rewrite", "wire router"} {
		if c, _ := d.find(n); c.Level != "ok" {
			t.Errorf("%s: %+v", n, c)
		}
	}
	e = newEnv(t)
	e.vars = append(e.vars, "RSAP_CLAUDE="+filepath.Join(e.root, "no-such-claude"))
	d, _, _ = e.doctor("--wire")
	if c, _ := d.find("wire claude version"); c.Level != "fail" {
		t.Fatalf("missing claude: %+v", c)
	}
}

// With the daemon up, an all-ok wire section exits 0.
func TestDoctorWireExitZeroWithDaemon(t *testing.T) {
	e := newEnv(t)
	e.writeSession(t, nil)
	e.up()
	os.Chmod(filepath.Join(e.root, "h"), 0o700)
	if so, _, code := e.run(nil, "doctor", "--wire"); code != 0 {
		t.Fatalf("%d\n%s", code, so)
	}
}
