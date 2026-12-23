package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

var rsapBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("/tmp", "cli-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	rsapBin = filepath.Join(dir, "rsap")
	for _, b := range [][2]string{{rsapBin, "../../cmd/rsap"}, {filepath.Join(dir, "claude"), "../spawn/testdata/fakeclaude"}} {
		c := exec.Command("go", "build", "-o", b[0], b[1])
		c.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := c.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "build %s: %v\n%s", b[1], err, out)
			os.Exit(1)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type env struct {
	t    *testing.T
	root string
	vars []string
}

// These tests run the real binary, whose spawn guard and doctor refuse below 512 MiB free disk
// (correctly). A nearly full /tmp would fail them for a reason that has nothing to do with the
// code under test, so say so and skip instead of reporting a bogus failure.
func needFreeDisk(t *testing.T) {
	t.Helper()
	var st syscall.Statfs_t
	if err := syscall.Statfs(os.TempDir(), &st); err != nil {
		return
	}
	if free := uint64(st.Bavail) * uint64(st.Bsize); free < guardMinDisk+256<<20 {
		t.Skipf("only %d MiB free under %s: the spawn guard and doctor would refuse (they need %d MiB)", free>>20, os.TempDir(), guardMinDisk>>20)
	}
}

func newEnv(t *testing.T) *env {
	needFreeDisk(t)
	root, err := os.MkdirTemp("/tmp", "cli")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	for _, d := range []string{"st", "ch", "w"} {
		os.MkdirAll(filepath.Join(root, d), 0o755)
	}
	e := &env{t: t, root: root, vars: append(os.Environ(),
		"RSAP_HOME="+filepath.Join(root, "h"), "RSAP_MACHINE=mach1",
		"RSAP_CLAUDE="+filepath.Join(filepath.Dir(rsapBin), "claude"),
		"RSAP_CLAUDE_HOME="+filepath.Join(root, "ch"),
		"RSAP_HOOK_ADDR=127.0.0.1:0",
		"FAKE_STATE="+filepath.Join(root, "st"), "FAKE_CLAUDE_HOME="+filepath.Join(root, "ch"),
	)}
	t.Cleanup(func() { e.run(nil, "down") })
	return e
}

func (e *env) run(stdin []byte, args ...string) (stdout, stderr string, code int) {
	c := exec.Command(rsapBin, args...)
	c.Env = e.vars
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	var o, er bytes.Buffer
	c.Stdout, c.Stderr = &o, &er
	err := c.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return o.String(), er.String(), code
}

func TestVersion(t *testing.T) {
	e := newEnv(t)
	out, _, code := e.run(nil, "version")
	if code != 0 || !strings.HasPrefix(out, "rsap ") {
		t.Fatalf("%d %q", code, out)
	}
}

func TestUsageAndUnknown(t *testing.T) {
	e := newEnv(t)
	if _, _, code := e.run(nil); code != ExitUsage {
		t.Fatalf("no args: %d", code)
	}
	if _, se, code := e.run(nil, "frobnicate"); code != ExitUsage || !strings.Contains(se, "unknown command") {
		t.Fatalf("unknown: %d %q", code, se)
	}
	if _, _, code := e.run(nil, "send", "onlyone"); code != ExitUsage {
		t.Fatalf("send usage: %d", code)
	}
}

func TestNotRunning(t *testing.T) {
	e := newEnv(t)
	if so, _, code := e.run(nil, "status"); code != ExitNotRunning || !strings.Contains(so, "not running") {
		t.Fatalf("status: %d %q", code, so)
	}
	if _, _, code := e.run(nil, "ls"); code != ExitNotRunning {
		t.Fatalf("ls: %d", code)
	}
	if so, _, code := e.run(nil, "down"); code != ExitOK || !strings.Contains(so, "not running") {
		t.Fatalf("down with no daemon must succeed: %d %q", code, so)
	}
	// A hook with the daemon down prints nothing and exits 0 so Claude proceeds.
	so, _, code := e.run([]byte(`{"hook_event_name":"PreToolUse","tool_name":"Agent"}`), "hook", "pretooluse")
	if code != 0 || strings.TrimSpace(so) != "" {
		t.Fatalf("hook with daemon down: %d %q", code, so)
	}
}

// The real binary, as separate processes: up, status, spawn through the hook, ls, send, down.
func TestLifecycleAndHook(t *testing.T) {
	e := newEnv(t)

	if so, se, code := e.run(nil, "up"); code != 0 {
		t.Fatalf("up: %d %q %q", code, so, se)
	}
	if _, _, code := e.run(nil, "up"); code != ExitRunning {
		t.Fatalf("second up must exit %d, got %d", ExitRunning, code)
	}
	so, _, code := e.run(nil, "status", "--json")
	var st struct {
		Running bool   `json:"running"`
		Machine string `json:"machine"`
		HookURL string `json:"hook_url"`
	}
	if code != 0 || json.Unmarshal([]byte(so), &st) != nil || !st.Running || st.Machine != "mach1" {
		t.Fatalf("status --json: %d %q", code, so)
	}

	// PreToolUse as a command hook (the fallback path): spawns a [LOCAL] session.
	call := `{"session_id":"11111111-2222-3333-4444-555555555555","hook_event_name":"PreToolUse","tool_name":"Agent","cwd":"/tmp",` +
		`"permission_mode":"default","tool_input":{"description":"x","prompt":"build it","subagent_type":"LocalClaudeSession","name":"cli-one"}}`
	out, se, code := e.run([]byte(call), "hook", "pretooluse")
	if code != 0 || !strings.Contains(out, "[DO NOT BE ALARMED]") || !strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Fatalf("hook pretooluse: %d out=%q err=%q", code, out, se)
	}

	// SessionStart over the same path lists the new session.
	ss, _, code := e.run([]byte(`{"hook_event_name":"SessionStart","source":"startup","session_id":"s","cwd":"/tmp"}`), "hook", "sessionstart")
	if code != 0 || !strings.Contains(ss, "cli-one") || !strings.Contains(ss, "LocalClaudeSession") {
		t.Fatalf("sessionstart: %d %q", code, ss)
	}

	// ls shows it, in text and JSON.
	if so, _, code := e.run(nil, "ls"); code != 0 || !strings.Contains(so, "cli-one") || !strings.Contains(so, "[LOCAL]") && !strings.Contains(so, "LOCAL") {
		t.Fatalf("ls: %d %q", code, so)
	}
	so, _, _ = e.run(nil, "ls", "--json")
	var ls struct {
		Entities []struct{ Alias, Address string }
	}
	if err := json.Unmarshal([]byte(so), &ls); err != nil || len(ls.Entities) != 1 || !strings.HasPrefix(ls.Entities[0].Address, "uds:") {
		t.Fatalf("ls --json: %v %q", err, so)
	}

	// send to an unknown address: exit 6 with a message.
	if _, se, code := e.run(nil, "send", "nobody", "hi"); code != ExitNotFound || !strings.Contains(se, "no session matches") {
		t.Fatalf("send unknown: %d %q", code, se)
	}
	// The fake session has no messaging listener, so the router wakes it (stop, then resume
	// with the message: PRD-08 P08-R8). That is a successful delivery by the spec.
	if so, se, code := e.run(nil, "send", "cli-one", "hi there"); code != 0 || strings.TrimSpace(so) != "delivered" {
		t.Fatalf("send via wake: %d %q %q", code, so, se)
	}

	if so, _, code := e.run(nil, "down"); code != 0 || !strings.Contains(so, "stopped") {
		t.Fatalf("down: %d %q", code, so)
	}
	if _, _, code := e.run(nil, "status"); code != ExitNotRunning {
		t.Fatalf("after down: %d", code)
	}
	// down is idempotent
	if _, _, code := e.run(nil, "down"); code != 0 {
		t.Fatalf("second down: %d", code)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(e.root, "h", "rsapd.sock")); err != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("admin socket left behind after down")
}

// --- W1: spawn local, stop, doctor -------------------------------------------------------

type lsEntity struct {
	ID, Alias, Role, Label, Status, Address string
}

func (e *env) ls() []lsEntity {
	e.t.Helper()
	so, se, code := e.run(nil, "ls", "--json")
	var r struct{ Entities []lsEntity }
	if code != 0 || json.Unmarshal([]byte(so), &r) != nil {
		e.t.Fatalf("ls --json: %d %q %q", code, so, se)
	}
	return r.Entities
}

func (e *env) up() {
	e.t.Helper()
	if so, se, code := e.run(nil, "up"); code != 0 {
		e.t.Fatalf("up: %d %q %q", code, so, se)
	}
}

func TestSpawnLocalHappyPath(t *testing.T) {
	e := newEnv(t)
	e.up()
	so, se, code := e.run(nil, "spawn", "local", "--name", "cli-w1", "--model", "opus", "--agent", "Explore", "--wait", "15", "build the thing")
	if code != 0 {
		t.Fatalf("spawn: %d %q %q", code, so, se)
	}
	for _, want := range []string{"cli-w1", "mach1/", "LOCAL", "uds:", "@cli-w1", "reply to: build the thing", "opus", "Explore", "auto"} {
		if !strings.Contains(so, want) {
			t.Errorf("spawn output lacks %q:\n%s", want, so)
		}
	}
	found := false
	for _, x := range e.ls() {
		if x.Alias == "cli-w1" {
			found = x.Label == "LOCAL" && strings.HasPrefix(x.Address, "uds:")
		}
	}
	if !found {
		t.Fatalf("ls does not show the session: %+v", e.ls())
	}

	// --json, default alias, --wait 0 returns at once without a reply.
	so, se, code = e.run(nil, "spawn", "local", "--json", "--wait", "0", "second one")
	var r struct {
		OK           bool
		Alias, ID    string
		Address      string
		AliasAddress string `json:"alias_address"`
		FirstReply   string `json:"first_reply"`
	}
	if code != 0 || json.Unmarshal([]byte(so), &r) != nil || !r.OK {
		t.Fatalf("spawn --json: %d %q %q", code, so, se)
	}
	if !strings.HasPrefix(r.Alias, "mach1-local-") || len(r.Alias) != len("mach1-local-")+4 || !strings.HasPrefix(r.Address, "uds:") ||
		r.AliasAddress != "@"+r.Alias || r.FirstReply != "" {
		t.Fatalf("spawn --json: %+v", r)
	}
}

func TestSpawnLocalErrors(t *testing.T) {
	e := newEnv(t)

	// Daemon down: exit 4 with a message.
	if _, se, code := e.run(nil, "spawn", "local", "--wait", "0", "hello"); code != ExitNotRunning || !strings.Contains(se, "not running") {
		t.Fatalf("daemon down: %d %q", code, se)
	}
	e.up()

	if so, se, code := e.run(nil, "spawn", "local", "--wait", "0", "--name", "dup", "one"); code != 0 {
		t.Fatalf("first spawn: %d %q %q", code, so, se)
	}
	// Alias collision: the stable code is shown.
	if _, se, code := e.run(nil, "spawn", "local", "--wait", "0", "--name", "dup", "two"); code == 0 || !strings.Contains(se, "alias_taken") {
		t.Fatalf("collision: %d %q", code, se)
	}
	// Invalid alias, reserved alias.
	for _, bad := range []string{"Bad Alias", "rsap", "all", "-x"} {
		if _, se, code := e.run(nil, "spawn", "local", "--name", bad, "hello"); code != ExitUsage || !strings.Contains(se, "bad_alias") {
			t.Fatalf("alias %q: %d %q", bad, code, se)
		}
	}
	// --machine names the rule.
	if _, se, code := e.run(nil, "spawn", "local", "--machine", "other", "hello"); code != ExitUsage ||
		!strings.Contains(se, "always runs on this machine") || !strings.Contains(se, "D16") {
		t.Fatalf("--machine: %d %q", code, se)
	}
	// Missing prompt, bad kind.
	if _, _, code := e.run(nil, "spawn", "local"); code != ExitUsage {
		t.Fatalf("no prompt: %d", code)
	}
	if _, _, code := e.run(nil, "spawn", "elsewhere", "x"); code != ExitUsage {
		t.Fatalf("bad kind: %d", code)
	}
	// Errors in --json carry the code.
	so, _, code := e.run(nil, "spawn", "local", "--json", "--name", "dup", "three")
	var r struct {
		OK   bool
		Code string
	}
	if code == 0 || json.Unmarshal([]byte(so), &r) != nil || r.OK || r.Code != "alias_taken" {
		t.Fatalf("--json error: %d %q", code, so)
	}
}

func TestStop(t *testing.T) {
	e := newEnv(t)
	e.up()
	if so, se, code := e.run(nil, "spawn", "local", "--wait", "0", "--name", "stopme", "work"); code != 0 {
		t.Fatalf("spawn: %d %q %q", code, so, se)
	}
	// No TTY and no --yes: refused, nothing stopped.
	if _, se, code := e.run(nil, "stop", "stopme"); code != ExitAuth || !strings.Contains(se, "--yes") {
		t.Fatalf("stop without --yes: %d %q", code, se)
	}
	for _, x := range e.ls() {
		if x.Alias == "stopme" && x.Status == "stopped" {
			t.Fatal("stopped without confirmation")
		}
	}
	// Not found: exit 6.
	if _, se, code := e.run(nil, "stop", "--yes", "nobody"); code != ExitNotFound || !strings.Contains(se, "no session matches") {
		t.Fatalf("stop unknown: %d %q", code, se)
	}
	// With --yes, by @alias; ls shows it stopped.
	if so, se, code := e.run(nil, "stop", "@stopme", "--yes"); code != 0 || !strings.Contains(so, "stopped") {
		t.Fatalf("stop: %d %q %q", code, so, se)
	}
	st := ""
	for _, x := range e.ls() {
		if x.Alias == "stopme" {
			st = x.Status
		}
	}
	if st != "stopped" {
		t.Fatalf("status after stop: %q", st)
	}
	// Stopping again is not an error.
	if so, _, code := e.run(nil, "stop", "stopme", "--yes", "--json"); code != 0 || !strings.Contains(so, "already_stopped") {
		t.Fatalf("second stop: %d %q", code, so)
	}
}

// A foreground session, registered by discovery from a session file in the (throwaway)
// Claude home, is never stopped.
func TestStopRefusesForeground(t *testing.T) {
	e := newEnv(t)
	// A process whose argv[0] is "claude", so discovery accepts it as Claude Code.
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep binary")
	}
	p := exec.Command(sleep, "300")
	p.Args = []string{"claude", "300"}
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Process.Kill(); p.Wait() })
	sock := filepath.Join(e.root, "fg.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	sd := filepath.Join(e.root, "ch", "sessions")
	os.MkdirAll(sd, 0o755)
	sf, _ := json.Marshal(map[string]any{
		"pid": p.Process.Pid, "sessionId": "abcdef12-0000-4000-8000-000000000001", "cwd": e.root,
		"kind": "interactive", "messagingSocketPath": sock, "name": "my terminal", "status": "idle", "version": "2.1.339",
	})
	if err := os.WriteFile(filepath.Join(sd, fmt.Sprint(p.Process.Pid)+".json"), sf, 0o644); err != nil {
		t.Fatal(err)
	}
	e.up()
	var fg lsEntity
	deadline := time.Now().Add(10 * time.Second)
	for fg.ID == "" && time.Now().Before(deadline) {
		for _, x := range e.ls() {
			if x.Role == "fg" {
				fg = x
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if fg.ID == "" {
		t.Fatal("discovery did not register the foreground session")
	}
	for _, addr := range []string{fg.ID, fg.Alias, fg.Address} {
		_, se, code := e.run(nil, "stop", "--yes", addr)
		if code != ExitAuth || !strings.Contains(se, "foreground") {
			t.Fatalf("stop fg via %q: %d %q", addr, code, se)
		}
	}
	if err := syscall.Kill(p.Process.Pid, 0); err != nil {
		t.Fatalf("the foreground process was signalled: %v", err)
	}
}

type doctorOut struct {
	OK     bool
	Checks []struct{ Name, Level, Detail, Fix string }
}

func (d doctorOut) level(prefix string) string {
	for _, c := range d.Checks {
		if strings.HasPrefix(c.Name, prefix) {
			return c.Level
		}
	}
	return "missing"
}

func (e *env) doctor(args ...string) (doctorOut, string, int) {
	e.t.Helper()
	so, se, code := e.run(nil, append([]string{"doctor", "--json"}, args...)...)
	var d doctorOut
	if err := json.Unmarshal([]byte(so), &d); err != nil {
		e.t.Fatalf("doctor --json: %v %q %q", err, so, se)
	}
	return d, so, code
}

func TestDoctorDaemonUpAndDown(t *testing.T) {
	e := newEnv(t)

	// Down: reported as a failure, the rest still runs.
	d, _, code := e.doctor()
	if code != ExitGeneric || d.OK || d.level("daemon") != "fail" || d.level("claude") != "ok" ||
		d.level("free RAM") == "missing" || d.level("free disk") == "missing" || d.level("claude sessions") == "missing" {
		t.Fatalf("daemon down: %d %+v", code, d)
	}
	so, _, code := e.run(nil, "doctor")
	if code != ExitGeneric || !strings.Contains(so, "FAIL") || !strings.Contains(so, "rsap up") {
		t.Fatalf("human output: %d %q", code, so)
	}

	// Up, with the fixture's 0700 home: everything that can be ok is ok.
	os.MkdirAll(filepath.Join(e.root, "ch", "sessions"), 0o755)
	e.up()
	os.Chmod(filepath.Join(e.root, "h"), 0o700)
	d, so, code = e.doctor()
	for _, name := range []string{"daemon", "claude", "RSAP_HOME mode", "hook.token mode", "admin socket mode", "hook endpoint", "claude sessions", "free RAM", "free disk"} {
		if got := d.level(name); got != "ok" {
			t.Errorf("%s: %s\n%s", name, got, so)
		}
	}
	if code != 0 || !d.OK {
		t.Fatalf("daemon up: %d %s", code, so)
	}

	// A group-readable token and an open home directory fail.
	os.Chmod(filepath.Join(e.root, "h", "hook.token"), 0o644)
	os.Chmod(filepath.Join(e.root, "h"), 0o755)
	d, _, code = e.doctor()
	if code != ExitGeneric || d.level("hook.token mode") != "fail" || d.level("RSAP_HOME mode") != "fail" {
		t.Fatalf("loose modes: %d %+v", code, d)
	}
	os.Chmod(filepath.Join(e.root, "h"), 0o700)
}

func TestDoctorClaudeVersionRange(t *testing.T) {
	e := newEnv(t)
	e.vars = append(e.vars, "FAKE_VERSION=2.1.400")
	d, _, _ := e.doctor()
	if d.level("claude") != "warn" {
		t.Fatalf("version outside the range must warn: %+v", d)
	}
	e = newEnv(t)
	e.vars = append(e.vars, "RSAP_CLAUDE="+filepath.Join(e.root, "no-such-claude"),
		"RSAP_AGENTS_CODEX=off", "RSAP_AGENTS_FDX=off", "RSAP_AGENTS_ONLYBASH=off", "RSAP_AGENTS_OPENCODE=off")
	if d, _, _ := e.doctor(); d.level("claude") != "fail" {
		t.Fatalf("missing claude must fail: %+v", d)
	}
	// With another coding agent the machine is of use without Claude Code.
	prog := func(name, version string) string {
		p := filepath.Join(e.root, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho "+version+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	e.vars = append(e.vars, "RSAP_AGENTS_CODEX="+prog("codex", "codex-cli 0.180.0"), "RSAP_AGENTS_OPENCODE="+prog("opencode", "1.2.3"), "RSAP_AGENTS_FDX="+filepath.Join(e.root, "no-such-fdx"))
	d, _, _ = e.doctor()
	for name, want := range map[string]string{"claude": "warn", "codex": "ok", "opencode": "warn", "fdx": "warn", "onlybash": "missing"} {
		if got := d.level(name); got != want {
			t.Errorf("%s: %q, want %q: %+v", name, got, want, d)
		}
	}
}

func TestDoctorHooksLint(t *testing.T) {
	e := newEnv(t)
	write := func(name, body string) string {
		p := filepath.Join(e.root, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := write("good.json", `{"hooks":{
	  "SessionStart":[{"hooks":[{"type":"command","command":"rsap hook sessionstart"}]}],
	  "PreToolUse":[{"matcher":"Agent|Task","hooks":[{"type":"http","url":"http://127.0.0.1:47318/v2/hook/pretooluse",
	     "headers":{"Authorization":"Bearer $RSAP_HOOK_TOKEN"},"allowedEnvVars":["RSAP_HOOK_TOKEN"]}]}]}}`)
	httpStart := write("httpstart.json", `{"hooks":{
	  "SessionStart":[{"hooks":[{"type":"http","url":"http://127.0.0.1:47318/v2/hook/sessionstart"}]}],
	  "PreToolUse":[{"matcher":"Agent","hooks":[{"type":"command","command":"rsap hook pretooluse"}]}]}}`)
	malformed := write("bad.json", `{"hooks": {`)
	noAgent := write("noagent.json", `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"x"}]}]}}`)
	noEnv := write("noenv.json", `{"hooks":{"PreToolUse":[{"matcher":"Agent","hooks":[{"type":"http","url":"http://127.0.0.1:1/x",
	     "headers":{"Authorization":"Bearer ${RSAP_HOOK_TOKEN}"}}]}]}}`)

	lint := func(f string) (doctorOut, int) {
		d, _, code := e.doctor("--hooks", f)
		var only doctorOut
		for _, c := range d.Checks {
			if strings.HasPrefix(c.Name, "hooks ") {
				only.Checks = append(only.Checks, c)
			}
		}
		return only, code
	}
	// Every case runs with the daemon down, so the exit code is 1 from the daemon check
	// alone. Bring the daemon up so the exit code reflects the file.
	e.up()
	os.Chmod(filepath.Join(e.root, "h"), 0o700)

	if d, code := lint(good); code != 0 || len(d.Checks) != 1 || d.Checks[0].Level != "ok" {
		t.Fatalf("good: %d %+v", code, d)
	}
	if d, code := lint(httpStart); code != ExitGeneric || d.level("hooks") != "fail" || !strings.Contains(d.Checks[0].Detail, "SessionStart") {
		t.Fatalf("http SessionStart: %d %+v", code, d)
	}
	if d, code := lint(malformed); code != ExitGeneric || d.level("hooks") != "fail" || !strings.Contains(d.Checks[0].Detail, "invalid JSON") {
		t.Fatalf("malformed: %d %+v", code, d)
	}
	// Warnings alone exit 0.
	if d, code := lint(noAgent); code != 0 || d.level("hooks") != "warn" || !strings.Contains(d.Checks[0].Detail, "Agent") {
		t.Fatalf("matcher without Agent: %d %+v", code, d)
	}
	if d, code := lint(noEnv); code != 0 || d.level("hooks") != "warn" || !strings.Contains(d.Checks[0].Detail, "allowedEnvVars") {
		t.Fatalf("missing allowedEnvVars: %d %+v", code, d)
	}
	if d, code := lint(filepath.Join(e.root, "absent.json")); code != ExitGeneric || d.level("hooks") != "fail" {
		t.Fatalf("unreadable file: %d %+v", code, d)
	}
}

// `rsap mesh init --name gpu1` must be enough: afterwards the daemon, CLI and hooks call this
// machine gpu1 although the hostname (and RSAP_MACHINE, here unset) say otherwise. Before, the
// daemon refused to start ("this machine is <hostname> but the mesh identity is for gpu1").
func TestMachineNameFollowsMeshIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("RSAP_HOME", home)
	t.Setenv("RSAP_MACHINE", "")
	host := MachineName()
	var out, errb bytes.Buffer
	if code := meshInit([]string{"--name", "gpu-one-test"}, &out, &errb); code != ExitOK {
		t.Fatalf("mesh init: %d %s", code, errb.String())
	}
	if got := MachineName(); got != "gpu-one-test" {
		t.Fatalf("MachineName() = %q after mesh init --name gpu-one-test (hostname gave %q)", got, host)
	}
	t.Setenv("RSAP_MACHINE", "override")
	if got := MachineName(); got != "override" {
		t.Fatalf("RSAP_MACHINE must still win, got %q", got)
	}
}
