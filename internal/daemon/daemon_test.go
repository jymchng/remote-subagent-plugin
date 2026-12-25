package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

var fakeBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("/tmp", "dmn-fake-")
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
	// After the build, which has its cache there: a daemon trusts the directories it makes in ~/.claude.json, and that must
	// never be the one of whoever runs the tests.
	if err := os.Setenv("HOME", dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type rig struct {
	t    *testing.T
	d    *Daemon
	cfg  Config
	root string
}

// newRig starts a daemon against the fake claude. Short paths: unix sockets are limited to
// 104 bytes.
func newRig(t *testing.T, mod func(*Config)) *rig {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "dmn")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	state := filepath.Join(root, "st")
	chome := filepath.Join(root, "ch")
	for _, d := range []string{state, chome, filepath.Join(root, "w")} {
		os.MkdirAll(d, 0o755)
	}
	cfg := Config{
		Machine: "mach1", Home: filepath.Join(root, "h"), ClaudeBin: fakeBin, ClaudeHome: chome,
		WorkDir: filepath.Join(root, "w"), HookAddr: "127.0.0.1:0", NoDiscover: true,
		SpawnerConfig: func(c *spawn.Config) {
			c.Env = append(c.Env, "FAKE_STATE="+state, "FAKE_CLAUDE_HOME="+chome)
			c.Guard = func() error { return nil }
			c.PollInterval = 20 * time.Millisecond
			c.StopTimeout = 5 * time.Second
			c.FileGrace = 400 * time.Millisecond
			c.StopSettle = 100 * time.Millisecond
		},
	}
	if mod != nil {
		mod(&cfg)
	}
	d, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return &rig{t: t, d: d, cfg: cfg, root: root}
}

func (r *rig) post(payload any, token string) (int, string) {
	b, _ := json.Marshal(payload)
	req, _ := http.NewRequest("POST", r.d.HookURL(), bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func agentCall(sessionID, alias, prompt string) map[string]any {
	return map[string]any{
		"session_id": sessionID, "hook_event_name": "PreToolUse", "tool_name": "Agent",
		"permission_mode": "default", "cwd": "/tmp",
		"tool_input": map[string]any{"description": "x", "prompt": prompt, "subagent_type": "LocalClaudeSession", "name": alias},
	}
}

type deny struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// spawnVia makes a real LocalClaudeSession call over the hook HTTP server and returns the
// reason text and the registered entity.
func (r *rig) spawnVia(alias string) (string, entity.Entity) {
	r.t.Helper()
	code, body := r.post(agentCall("11111111-2222-3333-4444-555555555555", alias, "do the thing"), string(r.d.Token()))
	if code != 200 {
		r.t.Fatalf("hook status %d: %s", code, body)
	}
	var dn deny
	if err := json.Unmarshal([]byte(body), &dn); err != nil {
		r.t.Fatalf("not JSON: %v: %s", err, body)
	}
	if dn.HookSpecificOutput.PermissionDecision != "deny" ||
		!strings.HasPrefix(dn.HookSpecificOutput.PermissionDecisionReason, "[DO NOT BE ALARMED]") {
		r.t.Fatalf("not a [DO NOT BE ALARMED] deny: %s", body)
	}
	e, ok := r.d.Registry.ByAlias(alias)
	if !ok {
		r.t.Fatalf("alias %q not registered after spawn; reply: %s", alias, dn.HookSpecificOutput.PermissionDecisionReason)
	}
	return dn.HookSpecificOutput.PermissionDecisionReason, *e
}

// session stands in for Claude's messaging socket of one spawned session.
type session struct {
	ln    net.Listener
	lines chan string
}

func listenSession(t *testing.T, e entity.Entity) *session {
	t.Helper()
	if e.Socket == "" {
		t.Fatalf("entity %s has no messaging socket", e.ID)
	}
	os.Remove(e.Socket)
	ln, err := net.Listen("unix", e.Socket)
	if err != nil {
		t.Fatal(err)
	}
	s := &session{ln: ln, lines: make(chan string, 64)}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				sc := bufio.NewScanner(c)
				sc.Buffer(make([]byte, 1<<20), 1<<20)
				for sc.Scan() {
					s.lines <- sc.Text()
				}
			}()
		}
	}()
	return s
}

func (s *session) next(t *testing.T) string {
	t.Helper()
	select {
	case l := <-s.lines:
		return l
	case <-time.After(5 * time.Second):
		t.Fatal("no message arrived")
		return ""
	}
}

func crossLine(from, fromName, body string) string {
	content := fmt.Sprintf(`<cross-session-message from=%q from-name=%q>%s</cross-session-message>`, from, fromName, body)
	b, _ := json.Marshal(map[string]any{
		"msgV": 1, "type": "user", "priority": "next", "from": from,
		"message": map[string]any{"role": "user", "content": content},
	})
	return string(b)
}

func sendTo(t *testing.T, sock, line string) string {
	t.Helper()
	c, err := net.DialTimeout("unix", sock, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", sock, err)
	}
	defer c.Close()
	if _, err := c.Write([]byte(line + "\n")); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	res, _ := bufio.NewReader(c).ReadString('\n')
	return strings.TrimSpace(res)
}

// The W1 exit criterion in one test: a foreground session spawns two [LOCAL] sessions over
// the hook, messages one, is answered, and the two sessions message each other.
func TestW1EndToEnd(t *testing.T) {
	r := newRig(t, nil)

	// --- spawn two sessions through the real hook HTTP server -------------------------
	reasonA, a := r.spawnVia("builder")
	_, b := r.spawnVia("tester")
	for _, want := range []string{"builder", "uds:", a.Socket[:0]} {
		if !strings.Contains(reasonA, want) {
			t.Fatalf("reply lacks %q:\n%s", want, reasonA)
		}
	}
	if a.Label != entity.LabelLocal || a.Role != entity.RoleBG {
		t.Fatalf("entity %+v", a)
	}
	peerA, peerB := r.d.Peers.SocketFor(a), r.d.Peers.SocketFor(b)
	if !strings.Contains(reasonA, "uds:"+peerA) {
		t.Fatalf("the reply must name builder's peer address uds:%s:\n%s", peerA, reasonA)
	}
	for _, p := range []string{peerA, peerB} {
		if st, err := os.Stat(p); err != nil || st.Mode()&os.ModeSocket == 0 {
			t.Fatalf("peer socket %s: %v", p, err)
		}
	}
	// the alias symlink exists and resolves to the same socket
	if got, err := os.Readlink(filepath.Join(r.cfg.PeersDir(), "@builder.sock")); err != nil || !strings.HasSuffix(got, filepath.Base(peerA)) {
		t.Fatalf("alias link: %q %v", got, err)
	}

	sa, sb := listenSession(t, a), listenSession(t, b)

	// --- builder -> tester: from is rewritten, body untouched -----------------------
	body := `hello "tester" ✓ line1\nline2`
	if res := sendTo(t, peerB, crossLine("uds:"+a.Socket, "forged-name", body)); res != "" {
		t.Fatalf("a peer socket must stay silent like Claude's own socket, got %q", res)
	}
	got := sb.next(t)
	var m struct {
		From    string `json:"from"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatal(err)
	}
	if m.From != "uds:"+peerA {
		t.Fatalf("from = %q, want builder's peer address %q", m.From, "uds:"+peerA)
	}
	if !strings.Contains(m.Message.Content, `from="uds:`+peerA+`"`) || strings.Contains(m.Message.Content, "forged-name") {
		t.Fatalf("attributes not rewritten: %s", m.Message.Content)
	}
	if !strings.Contains(m.Message.Content, ">"+body+"</cross-session-message>") {
		t.Fatalf("body changed: %s", m.Message.Content)
	}

	// --- tester replies to the `from` it was given -> arrives at builder -------------
	sendTo(t, strings.TrimPrefix(m.From, "uds:"), crossLine("uds:"+b.Socket, "tester", "pong"))
	var back struct{ From string }
	if err := json.Unmarshal([]byte(sa.next(t)), &back); err != nil {
		t.Fatal(err)
	}
	if back.From != "uds:"+peerB {
		t.Fatalf("reply from = %q, want tester's peer address %q", back.From, "uds:"+peerB)
	}

	// --- via the alias symlink --------------------------------------------------------
	sendTo(t, filepath.Join(r.cfg.PeersDir(), "@tester.sock"), crossLine("uds:"+a.Socket, "builder", "via alias"))
	sb.next(t)

	// --- unknown destination is an error line, not silence ----------------------------
	_ = sendTo(t, filepath.Join(r.cfg.PeersDir(), "@all.sock"), crossLine("uds:"+a.Socket, "builder", "broadcast"))
	sb.next(t) // @all reaches tester
	select {
	case l := <-sa.lines:
		t.Fatalf("@all must not echo to the sender: %s", l)
	case <-time.After(300 * time.Millisecond):
	}

	// --- SessionStart over the admin socket (command-only per P14-R2a) ---------------
	var out bytes.Buffer
	in := `{"session_id":"11111111-2222-3333-4444-555555555555","hook_event_name":"SessionStart","source":"startup","cwd":"/tmp"}`
	if err := hook.HookCommand("sessionstart", strings.NewReader(in), &out, hook.UnixDialer(r.cfg.AdminSocket())); err != nil {
		t.Fatal(err)
	}
	var ss struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &ss); err != nil {
		t.Fatalf("SessionStart output %q: %v", out.String(), err)
	}
	ctx := ss.HookSpecificOutput.AdditionalContext
	for _, want := range []string{"LocalClaudeSession", "builder", "tester", "uds:"} {
		if !strings.Contains(ctx, want) {
			t.Fatalf("SessionStart context lacks %q:\n%s", want, ctx)
		}
	}
	if strings.Contains(ctx, "RemoteClaudeSession") {
		t.Fatal("W1 must not advertise RemoteClaudeSession")
	}
	if n := hook.EstimateTokens(ctx); n >= hook.MaxContextTokens {
		t.Fatalf("context is %d tokens", n)
	}
}

func TestHookRejectsAndIgnores(t *testing.T) {
	r := newRig(t, nil)
	call := agentCall("s", "x1", "task")
	if code, _ := r.post(call, ""); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := r.post(call, "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}
	// not ours: untouched
	other := agentCall("s", "x2", "task")
	other["tool_input"].(map[string]any)["subagent_type"] = "general-purpose"
	if code, body := r.post(other, string(r.d.Token())); code != 200 || strings.TrimSpace(body) != "{}" {
		t.Fatalf("non-matching call: %d %q", code, body)
	}
	if r.d.Registry.Snapshot().Len() != 0 {
		t.Fatal("a rejected or ignored call must not register anything")
	}
	// Remote is not available in W1
	rem := agentCall("s", "x3", "task")
	rem["tool_input"].(map[string]any)["subagent_type"] = "RemoteClaudeSession"
	_, body := r.post(rem, string(r.d.Token()))
	if !strings.Contains(body, "remote_unavailable") && !strings.Contains(strings.ToLower(body), "remote") {
		t.Fatalf("remote call answer: %s", body)
	}
	if r.d.Registry.Snapshot().Len() != 0 {
		t.Fatal("a remote call must not start a local session")
	}
}

func TestAliasCollisionOverHook(t *testing.T) {
	r := newRig(t, nil)
	r.spawnVia("dup")
	code, body := r.post(agentCall("s", "dup", "again"), string(r.d.Token()))
	if code != 200 || !strings.Contains(body, "alias_taken") {
		t.Fatalf("collision: %d %s", code, body)
	}
	if r.d.Registry.Snapshot().Len() != 1 {
		t.Fatalf("want 1 entity, have %d", r.d.Registry.Snapshot().Len())
	}
}

func TestSecondDaemonRefused(t *testing.T) {
	r := newRig(t, nil)
	cfg := r.cfg
	d2, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if err := d2.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "already served") {
		t.Fatalf("second Start should fail with 'already served', got %v", err)
	}
	// the first daemon is unharmed
	if code, _ := r.post(agentCall("s", "still-ok", "t"), string(r.d.Token())); code != 200 {
		t.Fatalf("first daemon broken: %d", code)
	}
}

func TestFilesAndPermissions(t *testing.T) {
	r := newRig(t, nil)
	for _, p := range []string{r.cfg.TokenFile(), r.cfg.AdminSocket()} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s is %v: must not be group/world accessible", p, st.Mode().Perm())
		}
	}
	if st, _ := os.Stat(r.cfg.PeersDir()); st.Mode().Perm() != 0o700 {
		t.Fatalf("peers dir %v", st.Mode().Perm())
	}
	if b, err := os.ReadFile(r.cfg.PortFile()); err != nil || strings.TrimSpace(string(b)) == "" {
		t.Fatalf("port file: %q %v", b, err)
	}
	if !strings.HasPrefix(r.d.HookURL(), "http://127.0.0.1:") {
		t.Fatalf("hook url %s", r.d.HookURL())
	}
}

func TestCloseCleansUp(t *testing.T) {
	before := runtime.NumGoroutine()
	root, _ := os.MkdirTemp("/tmp", "dmn")
	defer os.RemoveAll(root)
	d, err := New(Config{Machine: "mach1", Home: filepath.Join(root, "h"), ClaudeBin: fakeBin,
		ClaudeHome: filepath.Join(root, "c"), HookAddr: "127.0.0.1:0", NoDiscover: true,
		SpawnerConfig: func(c *spawn.Config) { c.Guard = func() error { return nil } }})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Close()
	d.Close() // idempotent
	for _, p := range []string{d.cfg.AdminSocket(), d.cfg.PIDFile(), d.cfg.PortFile()} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s left behind", p)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+2 {
		buf := make([]byte, 1<<16)
		t.Fatalf("goroutines %d -> %d\n%s", before, n, buf[:runtime.Stack(buf, true)])
	}
}

func TestParseClaudeVersion(t *testing.T) {
	for in, want := range map[string]string{
		"2.1.339 (Claude Code)\n":            "2.1.339",
		"claude 2.1.339\n":                   "2.1.339",
		"Claude Code v2.1.332 (build abc)\n": "2.1.332",
		"  2.1.339  ":                        "2.1.339",
	} {
		if got, err := parseClaudeVersion(in); err != nil || got != want {
			t.Errorf("parseClaudeVersion(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "   \n", "claude", "no digits here 1.2"} {
		if got, err := parseClaudeVersion(bad); err == nil {
			t.Errorf("parseClaudeVersion(%q) = %q, want an error", bad, got)
		}
	}
}
