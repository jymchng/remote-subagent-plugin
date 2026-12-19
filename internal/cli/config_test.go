package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func (e *env) writeConfig(body string) {
	e.t.Helper()
	h := filepath.Join(e.root, "h")
	if err := os.MkdirAll(h, 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h, "config.toml"), []byte(body), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// PRD-16 acceptance: a typo in config.toml makes `serve` exit 2 with the line number. `up` and
// `config check` refuse it the same way, and `config show` reports it after the listing.
func TestConfigTypoStopsServeWithTheLine(t *testing.T) {
	e := newEnv(t)
	e.writeConfig("[limits]\nmax_entities = 10\n\n[log]\nlevle = \"debug\"\n")
	want := "config.toml:5: unknown key \"levle\" in [log] (did you mean log.level?)"
	for _, args := range [][]string{{"serve", "--foreground"}, {"up"}, {"config", "check"}, {"config", "show"}} {
		_, se, code := e.runTimeout(20*time.Second, args...)
		if code != ExitUsage || !strings.Contains(se, want) {
			t.Errorf("%v: %d %q, want exit 2 and %q", args, code, se, want)
		}
	}
	if running := e.daemonUp(); running {
		t.Fatal("a bad config.toml started the daemon")
	}
	so, _, code := e.run(nil, "config", "check", "--json")
	var r struct {
		OK          bool
		Code, Error string
	}
	if code != ExitUsage || json.Unmarshal([]byte(so), &r) != nil || r.OK || r.Code != "bad_config" || !strings.Contains(r.Error, ":5:") {
		t.Fatalf("config check --json: %d %q", code, so)
	}
}

// runTimeout is run with a deadline, for a command that must exit (a daemon that wrongly starts
// is killed and reported as exit -1).
func (e *env) runTimeout(d time.Duration, args ...string) (string, string, int) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	c := exec.CommandContext(ctx, rsapBin, args...)
	c.Env = e.vars
	var o, er bytes.Buffer
	c.Stdout, c.Stderr = &o, &er
	err := c.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return o.String(), er.String(), code
}

func (e *env) daemonUp() bool {
	_, _, code := e.run(nil, "status")
	return code == ExitOK
}

func TestConfigShowSources(t *testing.T) {
	e := newEnv(t)
	e.writeConfig("[machine]\ntags = [\"gpu\", \"fast\"]\n[limits]\nmax_entities = 42\n")
	e.vars = append(e.vars, "RSAP_SPOOL_MIN_FREE=1000")
	so, se, code := e.run(nil, "config", "show", "--json")
	var r struct{ Settings []Setting }
	if code != 0 || json.Unmarshal([]byte(so), &r) != nil {
		t.Fatalf("config show --json: %d %q %q", code, so, se)
	}
	got := map[string]Setting{}
	for _, s := range r.Settings {
		got[s.Name] = s
	}
	for name, want := range map[string]Setting{
		"machine.name":        {Value: "mach1", Source: "env", Origin: "RSAP_MACHINE"},
		"machine.tags":        {Value: "gpu,fast", Source: "file", Origin: "config.toml:2"},
		"limits.max_entities": {Value: "42", Source: "file", Origin: "config.toml:4"},
		"spool.min_free":      {Value: "1000", Source: "env", Origin: "RSAP_SPOOL_MIN_FREE"},
		"log.level":           {Value: "info", Source: "default"},
		"mesh listen":         {Value: "(not in a mesh)", Source: "default"},
	} {
		s := got[name]
		if s.Value != want.Value || s.Source != want.Source || s.Origin != want.Origin {
			t.Errorf("%s = %+v, want %+v", name, s, want)
		}
	}
	if !got["limits.max_entities"].Hot || got["hook.addr"].Hot || got["limits.max_entities"].Env != "RSAP_LIMITS_MAX_ENTITIES" {
		t.Errorf("hot/env flags: %+v %+v", got["limits.max_entities"], got["hook.addr"])
	}
	if so, _, _ := e.run(nil, "config", "show"); !strings.Contains(so, "RSAP_HOOK_ADDR") || !strings.Contains(so, "file (config.toml:4)") {
		t.Fatalf("config show:\n%s", so)
	}
	if so, _, code := e.run(nil, "config", "example"); code != 0 || !strings.Contains(so, "# max_entities = 20000") {
		t.Fatalf("config example: %d\n%s", code, so)
	}
}

// The daemon reads its settings from config.toml: the limit there refuses a spawn.
func TestConfigTOMLReachesTheDaemon(t *testing.T) {
	e := newEnv(t)
	e.writeConfig("[limits]\nmax_entities = 1\n")
	e.up()
	if so, se, code := e.run(nil, "spawn", "local", "--name", "a1", "--wait", "0", "hi"); code != 0 {
		t.Fatalf("first spawn: %d %q %q", code, so, se)
	}
	waitFor(t, func() bool { so, _, _ := e.run(nil, "ls"); return strings.Contains(so, "a1") })
	if so, se, code := e.run(nil, "spawn", "local", "--name", "a2", "--wait", "0", "hi"); code == 0 || !strings.Contains(so+se, "registry_full") {
		t.Fatalf("second spawn past max_entities=1: %d %q %q", code, so, se)
	}
}

// `rsap config reload` and SIGHUP apply hot settings without a restart and name the others.
func TestConfigReloadAndSIGHUP(t *testing.T) {
	e := newEnv(t)
	e.writeConfig("[limits]\nmax_entities = 1\n")
	e.up()
	if so, se, code := e.run(nil, "spawn", "local", "--name", "b1", "--wait", "0", "hi"); code != 0 {
		t.Fatalf("spawn: %d %q %q", code, so, se)
	}
	waitFor(t, func() bool { so, _, _ := e.run(nil, "ls"); return strings.Contains(so, "b1") })

	// Raise the limit, change a structural setting, reload.
	e.writeConfig("[limits]\nmax_entities = 5\n[metrics]\naddr = \"127.0.0.2\"\n")
	so, se, code := e.run(nil, "config", "reload", "--json")
	var r struct {
		Applied, Restart []struct{ Name, From, To string }
		Error            string
	}
	if code != 0 || json.Unmarshal([]byte(so), &r) != nil {
		t.Fatalf("config reload: %d %q %q", code, so, se)
	}
	if len(r.Applied) != 1 || r.Applied[0].Name != "limits.max_entities" || r.Applied[0].To != "5" {
		t.Fatalf("applied = %+v", r.Applied)
	}
	if len(r.Restart) != 1 || r.Restart[0].Name != "metrics.addr" {
		t.Fatalf("restart = %+v", r.Restart)
	}
	if so, se, code := e.run(nil, "spawn", "local", "--name", "b2", "--wait", "0", "hi"); code != 0 {
		t.Fatalf("spawn after raising the limit: %d %q %q", code, so, se)
	}

	// A bad file changes nothing and says why.
	e.writeConfig("[limits]\nmax_entities = 1\nbogus = 1\n")
	if _, se, code := e.run(nil, "config", "reload"); code != ExitUsage || !strings.Contains(se, "config.toml:3") {
		t.Fatalf("reload of a bad file: %d %q", code, se)
	}

	// SIGHUP does the same as `config reload`: log.level is hot.
	e.writeConfig("[limits]\nmax_entities = 5\n[log]\nlevel = \"debug\"\n")
	pidb, err := os.ReadFile(filepath.Join(e.root, "h", "rsapd.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(pidb)))
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { so, _, _ := e.run(nil, "log-level"); return strings.Contains(so, "debug") })
	if !e.daemonUp() {
		t.Fatal("SIGHUP stopped the daemon")
	}
}

// obs.off (RSAP_OBS_OFF) turns tracing off in the daemon; `config show` listed it before the
// daemon honoured it.
func TestObsOffIsHonoured(t *testing.T) {
	e := newEnv(t)
	e.vars = append(e.vars, "RSAP_OBS_OFF=1")
	e.up()
	if _, se, code := e.runTimeout(10*time.Second, "tail", "-n", "1"); code == 0 || !strings.Contains(se, "tracing_off") {
		t.Fatalf("tail with obs.off: %d %q", code, se)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("condition not met within 15s")
}
