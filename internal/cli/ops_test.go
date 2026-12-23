package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func readJSON(t *testing.T, p string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s is not JSON: %v", p, err)
	}
	return m
}

func TestTrustWritesClaudeJSONUnderThrowawayHome(t *testing.T) {
	e := newEnv(t)
	dir := filepath.Join(e.root, "proj-to-trust")
	home := filepath.Join(e.root, "fakehome")
	os.MkdirAll(home, 0o755)
	// pre-existing keys of Claude's own must survive
	os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"theme":"dark","projects":{"/other":{"hasTrustDialogAccepted":true,"x":1}}}`), 0o600)
	e.vars = append(e.vars, "HOME="+home)
	so, se, code := e.run(nil, "trust", dir, filepath.Join(e.root, "second"))
	if code != 0 || strings.Count(so, "trusted:") != 2 {
		t.Fatalf("trust: %d %q %q", code, so, se)
	}
	m := readJSON(t, filepath.Join(home, ".claude.json"))
	if m["theme"] != "dark" {
		t.Fatalf("an unrelated key was lost: %v", m)
	}
	proj := m["projects"].(map[string]any)
	if proj["/other"].(map[string]any)["x"] != float64(1) {
		t.Fatalf("another project's entry was changed: %v", proj)
	}
	real, _ := filepath.EvalSymlinks(dir)
	if proj[real].(map[string]any)["hasTrustDialogAccepted"] != true {
		t.Fatalf("%s not trusted: %v", real, proj)
	}
	if st, _ := os.Stat(filepath.Join(home, ".claude.json")); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode changed to %v", st.Mode().Perm())
	}
	if _, _, code := e.run(nil, "trust"); code != ExitUsage {
		t.Fatalf("trust with no dirs: %d", code)
	}
}

func TestInstallPluginWritesAValidPluginThatCallsThisBinary(t *testing.T) {
	e := newEnv(t)
	so, se, code := e.run(nil, "install-plugin", "--no-register")
	if code != 0 {
		t.Fatalf("install-plugin: %d %q %q", code, so, se)
	}
	dir := filepath.Join(e.root, "h", "plugin-go")
	pj := readJSON(t, filepath.Join(dir, ".claude-plugin", "plugin.json"))
	if pj["name"] != "rsap" || pj["version"] == "" {
		t.Fatalf("plugin.json: %v", pj)
	}
	readJSON(t, filepath.Join(dir, ".claude-plugin", "marketplace.json"))
	hj := readJSON(t, filepath.Join(dir, "hooks", "hooks.json"))
	hooks := hj["hooks"].(map[string]any)
	ss := hooks["SessionStart"].([]any)[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	pre := hooks["PreToolUse"].([]any)[0].(map[string]any)
	if ss["type"] != "command" {
		t.Fatalf("SessionStart must be a command hook (Claude ignores http there): %v", ss)
	}
	if !strings.Contains(ss["command"].(string), "hook sessionstart") || !strings.Contains(ss["command"].(string), "rsap") {
		t.Fatalf("SessionStart command %v", ss["command"])
	}
	if pre["matcher"] != "Agent|Task" {
		t.Fatalf("matcher %v", pre["matcher"])
	}
	pc := pre["hooks"].([]any)[0].(map[string]any)
	if !strings.Contains(pc["command"].(string), "hook pretooluse") {
		t.Fatalf("PreToolUse command %v", pc["command"])
	}
	// doctor's linter must be happy with what we generate
	so, _, _ = e.run(nil, "doctor", "--hooks", filepath.Join(dir, "hooks", "hooks.json"))
	if !strings.Contains(so, "hooks file looks correct") {
		t.Fatalf("doctor --hooks rejects our own plugin:\n%s", so)
	}
	// re-running overwrites cleanly and still works
	if _, _, code := e.run(nil, "install-plugin", "--no-register"); code != 0 {
		t.Fatalf("second install-plugin: %d", code)
	}
}

func TestInstallServiceWritesUnitWithoutEnabling(t *testing.T) {
	e := newEnv(t)
	home := filepath.Join(e.root, "svchome")
	os.MkdirAll(home, 0o755)
	e.vars = append(e.vars, "HOME="+home)
	so, se, code := e.run(nil, "install-service", "--no-enable")
	if code != 0 {
		t.Fatalf("install-service: %d %q %q", code, so, se)
	}
	unit := filepath.Join(home, ".config", "systemd", "user", "rsap.service")
	if _, err := os.Stat(unit); err != nil {
		t.Skipf("no unit written on this OS: %v (%s)", err, so)
	}
	b, _ := os.ReadFile(unit)
	for _, want := range []string{"ExecStart=", " serve", "RSAP_HOME=" + filepath.Join(e.root, "h"), "Restart=on-failure"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("unit lacks %q:\n%s", want, b)
		}
	}
}

func TestRestartAndPing(t *testing.T) {
	e := newEnv(t)
	if _, _, code := e.run(nil, "ping"); code != ExitNotRunning {
		t.Fatalf("ping with no daemon: %d", code)
	}
	if _, _, code := e.run(nil, "restart"); code != 0 {
		t.Fatalf("restart from stopped: %d", code)
	}
	if so, _, code := e.run(nil, "ping"); code != 0 || !strings.Contains(so, "not in a mesh") {
		t.Fatalf("ping on a one-machine daemon: %d %q", code, so)
	}
	first, _, _ := e.run(nil, "status", "--json")
	if _, _, code := e.run(nil, "restart"); code != 0 {
		t.Fatalf("restart while running: %d", code)
	}
	second, _, _ := e.run(nil, "status", "--json")
	var a, b struct {
		PID int `json:"pid"`
	}
	json.Unmarshal([]byte(first), &a)
	json.Unmarshal([]byte(second), &b)
	if a.PID == 0 || b.PID == 0 || a.PID == b.PID {
		t.Fatalf("restart must replace the daemon process: %d -> %d", a.PID, b.PID)
	}
}

// A unit from before 2.11.0 let systemd end the sessions of other coding agents together with the daemon.
func TestRestartUpdatesAnOldUnit(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd")
	}
	e := newEnv(t)
	home, bin := filepath.Join(e.root, "home"), filepath.Join(e.root, "sbin")
	unit := filepath.Join(home, ".config/systemd/user/rsap.service")
	for _, d := range []string{filepath.Dir(unit), bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	old := "[Service]\nExecStart=/x/rsap serve\nRestart=on-failure\nRestartSec=2\nNoNewPrivileges=true\n"
	for p, text := range map[string]string{unit: old, filepath.Join(bin, "systemctl"): "#!/bin/sh\necho \"$*\" >> " + bin + "/calls\n"} {
		if err := os.WriteFile(p, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e.vars = append(e.vars, "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"))
	for range 2 { // the second time there is nothing to do
		if _, se, code := e.run(nil, "restart"); code != 0 {
			t.Fatalf("%d %s", code, se)
		}
	}
	want := strings.Replace(old, "RestartSec=2\n", "RestartSec=2\nKillMode=process\n", 1)
	if b, _ := os.ReadFile(unit); string(b) != want {
		t.Errorf("%s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(bin, "calls")); string(b) != "--user daemon-reload\n" {
		t.Errorf("systemctl: %q", b)
	}
}
