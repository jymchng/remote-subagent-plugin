package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// mcpStub is an MCP server that answers every call with the key it was given, once the file "go" exists.
func mcpStub(t *testing.T) (cmd []string, dir string) {
	t.Helper()
	dir = shortDir(t)
	p := filepath.Join(dir, "mcp")
	script := `#!/bin/sh
read -r hello; echo '{"id":1,"result":{}}'
read -r call; while [ ! -e ` + dir + `/go ]; do sleep 0.05; done
echo "{\"id\":2,\"result\":{\"content\":[{\"text\":\"$1 $RSAP_AGENT_KEY\"}]}}"
`
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return []string{p, "a 'b'"}, dir
}

func release(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func closeServer(t *testing.T, d Driver) {
	if c, ok := d.(interface{ Close(context.Context) error }); ok {
		t.Cleanup(func() { _ = c.Close(context.Background()) })
	}
}

// Every agent but onlybash gets RSAP's MCP server in its settings, with the key that proves which session calls, and its
// tool calls show in the turns: while they run and afterwards.
func TestSessionsCallTheMCPServer(t *testing.T) {
	bin, env := fakes(t)
	for name, model := range map[string]string{"codex": "m", "fdx": "m", "opencode": "p/m"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			cmd, gate := mcpStub(t)
			key, dir := Secret(), shortDir(t)
			d := New(name, Host{Bin: filepath.Join(bin, name), Dir: shortDir(t), Env: env, MCP: cmd}, key)
			closeServer(t, d)
			s := &Session{Agent: name, Dir: dir, Cwd: dir, Name: "x", Key: key, Model: model, Role: "plan"}
			if err := d.Start(ctx, s, `CALL machines {"a":1}`); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = d.Stop(ctx, s) }()
			tool := func(text, result string) func() bool {
				return func() bool {
					ts, err := d.Turns(ctx, s)
					return err == nil && len(ts) == 1 && ts[0].Text == text && len(ts[0].Tools) == 1 &&
						strings.HasSuffix(ts[0].Tools[0].Name, "machines") && ts[0].Tools[0].Input == `{"a":1}` && ts[0].Tools[0].Result == result
				}
			}
			eventually(t, tool("", "running"))
			release(t, gate)
			eventually(t, tool(`RESULT a 'b' `+key, "ok"))
		})
	}
}

// All sessions of OpenCode share a server and so a key: its record of the calls says which one is asking.
func TestOpenCodeCaller(t *testing.T) {
	bin, env := fakes(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd, gate := mcpStub(t)
	o := New("opencode", Host{Bin: filepath.Join(bin, "opencode"), Dir: shortDir(t), Env: env, MCP: cmd}, Secret()).(*OpenCode)
	closeServer(t, o)
	var live []*Session
	for _, prompt := range []string{`CALL list {"n":1}`, `CALL list {"n":2}`, `CALL list {"n":2}`, `SAY idle`} {
		dir := shortDir(t)
		s := &Session{Agent: "opencode", Dir: dir, Cwd: dir, Name: "x"}
		if err := o.Start(ctx, s, prompt); err != nil {
			t.Fatal(err)
		}
		live = append(live, s)
	}
	for _, s := range live[1:3] {
		eventually(t, func() bool { ts, err := o.Turns(ctx, s); return err == nil && len(ts) == 1 && len(ts[0].Tools) == 1 })
	}
	if s, err := o.Caller(ctx, "list", []byte(` { "n" : 1 } `), live); err != nil || s != live[0] {
		t.Errorf("%+v %v", s, err)
	}
	for what, in := range map[string]string{"two make the same call": `{"n":2}`, "nobody makes this call": `{"n":3}`} {
		var e *Error
		if s, err := o.Caller(ctx, "list", []byte(in), live); s != nil || !errors.As(err, &e) || e.ErrorCode() != "caller_unknown" {
			t.Errorf("%s: %+v %v", what, s, err)
		}
	}
	if _, err := o.Caller(ctx, "list", []byte("{"), live); err == nil {
		t.Error("broken input")
	}
	gone, stop := context.WithCancel(ctx)
	stop()
	if _, err := o.Caller(gone, "list", []byte(`{"n":1}`), live); !errors.Is(err, context.Canceled) {
		t.Errorf("the caller went away: %v", err)
	}
	release(t, gate)
}

// What a user opened in a terminal is found, and takes messages with the settings its user gave it.
func TestSessionsOfTheUser(t *testing.T) {
	bin, env := fakes(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cwd := shortDir(t)
	port := freePort(t)
	for name, args := range map[string][]string{"codex": {"terminal"}, "opencode": {"--port", port}} {
		cmd := exec.Command(filepath.Join(bin, name), args...)
		cmd.Dir, cmd.Env = cwd, with(env, "OPENCODE_SERVER_USERNAME=me", "OPENCODE_SERVER_PASSWORD=pw", CallerEnv+"=")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		d := New(name, Host{Bin: filepath.Join(bin, name), Dir: shortDir(t), Env: env}, "")
		var f Found
		eventually(t, func() bool {
			fs, err := d.(Lister).List(ctx)
			n := 0
			for _, x := range fs { // this machine may have others
				if x.Cwd == cwd {
					n, f = n+1, x
				}
			}
			return err == nil && n == 1 // not the subagent, not the old one
		})
		if f.Name != "mine" || f.Agent != name || f.ID == "" {
			t.Errorf("%s: %+v", name, f)
		}
		s := f.Session
		if _, err := d.Deliver(ctx, &s, Message{From: "uds:/x", Name: "n", Text: "SAY from afar"}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		eventually(t, func() bool {
			ts, err := d.Turns(ctx, &s)
			return err == nil && len(ts) == 2 && ts[1].Text == "from afar"
		})
		line, vars := d.Attach(&s)
		if name == "opencode" && (!strings.Contains(strings.Join(line, " "), "attach http://127.0.0.1:"+port) ||
			!reflect.DeepEqual(vars, []string{"OPENCODE_SERVER_PASSWORD=pw", "OPENCODE_SERVER_USERNAME=me"})) {
			t.Errorf("attach: %q %q", line, vars)
		}
		if name == "opencode" {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			if err := d.Wake(ctx, &s); !errors.Is(err, ErrGone) {
				t.Errorf("RSAP cannot start a user's OpenCode again: %v", err)
			}
			if line, _ := d.Attach(&s); !reflect.DeepEqual(line[1:], []string{"--session", s.ID}) {
				t.Errorf("attach to an ended one: %q", line)
			}
		}
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	return p
}

func TestOpenCodeWantsAProvider(t *testing.T) {
	bin, env := fakes(t)
	o := New("opencode", Host{Bin: filepath.Join(bin, "opencode"), Dir: shortDir(t), Env: env}, "")
	closeServer(t, o)
	for _, m := range []string{"opus", "/m", "p/"} {
		var e *Error
		if err := o.Start(context.Background(), &Session{Cwd: "/tmp", Model: m}, "x"); !errors.As(err, &e) || e.Code != "model_rejected" {
			t.Errorf("%q: %v", m, err)
		}
	}
}

// A program that ends at once or prints something else is an error with its own words, not a session.
func TestProgramsThatDoNotStart(t *testing.T) {
	dir := shortDir(t)
	bin := filepath.Join(dir, "x")
	write := func(script string) {
		t.Helper()
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, i := range Infos {
		d := New(i.Name, Host{Bin: bin, Dir: dir, Env: os.Environ()}, "")
		s := func() *Session { return &Session{Agent: i.Name, Dir: dir, Cwd: dir, Name: "x"} }
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		write("echo 'no licence' >&2; exit 3")
		if err := d.Start(ctx, s(), "hi"); err == nil || !strings.Contains(err.Error(), "no licence") {
			t.Errorf("%s ends: %v", i.Name, err)
		}
		if _, err := d.Version(ctx); err == nil || !strings.Contains(err.Error(), "no licence") {
			t.Errorf("%s --version ends: %v", i.Name, err)
		}
		write("echo soon")
		if _, err := d.Version(ctx); err == nil || !strings.Contains(err.Error(), "no version number") {
			t.Errorf("%s without a version: %v", i.Name, err)
		}
		if err := d.Start(ctx, s(), "hi"); err == nil {
			t.Errorf("%s started from nonsense", i.Name)
		}
		cancel()
		write("exec sleep 30")
		soon, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		if err := d.Start(soon, s(), "hi"); err == nil {
			t.Errorf("%s that says nothing has started", i.Name)
		}
		cancel()
		if err := New(i.Name, Host{Bin: dir + "/none", Dir: dir}, "").Start(context.Background(), s(), "hi"); err == nil {
			t.Errorf("%s: started a program that is not there", i.Name)
		}
	}
}

// ps shows when a process began: a PID that somebody else has by now is left alone.
func TestEndOnlyOurProcess(t *testing.T) {
	dir := shortDir(t)
	pid, err := start("/bin/sh", dir, filepath.Join(dir, "log"), os.Environ(), []string{"-c", "trap '' TERM; echo ready; while :; do sleep 0.1; done"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-pid, syscall.SIGKILL) }()
	eventually(t, func() bool { return tail(filepath.Join(dir, "log")) == "ready" })
	since := began(pid)
	if err := end(context.Background(), pid, "Mon Jan 1 00:00:00 2024"); err != nil || !alive(pid, since) {
		t.Errorf("a process of somebody else was ended: %v", err)
	}
	soon, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := end(soon, pid, since); !errors.Is(err, context.DeadlineExceeded) || !alive(pid, since) {
		t.Errorf("it ignores SIGTERM, and the caller cannot wait: %v", err)
	}
	if err := end(context.Background(), pid, since); err != nil || alive(pid, since) {
		t.Errorf("a process that ignores SIGTERM: %v", err)
	}
	if began(0) != "" || alive(pid, "") {
		t.Error("no process")
	}
	if _, err := start("/bin/sh", dir, filepath.Join(dir, "no", "log"), nil, nil); err == nil {
		t.Error("a log that cannot be written")
	}
}

func TestNamesAndTexts(t *testing.T) {
	for name, want := range map[string]string{"": "Claude Code", Claude: "Claude Code", "codex": "Codex", "fdx": "fdx", "opencode": "OpenCode", "zed": "zed"} {
		if got := Title(name); got != want {
			t.Errorf("%q: %s", name, got)
		}
	}
	if Names() != "codex, fdx, onlybash, opencode" || New("zed", Host{}, "") != nil || LoginFile("zed", nil) != "" {
		t.Errorf("names: %s", Names())
	}
	if a, b := Short("codex", "1"), Short("fdx", "1"); len(a) != 8 || a == b || a != Short("codex", "1") {
		t.Errorf("short ids %s %s", a, b)
	}
	if in := Intro("codex", "m1", "cat", 2); !strings.Contains(in, `"cat" on the machine "m1"`) || !strings.Contains(in, "session_send") || !strings.Contains(in, "2 level(s) deep") {
		t.Error(in)
	}
	if in := Intro("codex", "m1", "cat", 0); strings.Contains(in, "session_spawn") {
		t.Errorf("a session that may start none is told how: %s", in)
	}
	if in := Intro("onlybash", "m1", "cat", 1); strings.Contains(in, "MCP") {
		t.Errorf("onlybash has no MCP server of RSAP: %s", in)
	}
	if got := oneLine("a\n b "+strings.Repeat("é", 50), 10); !strings.HasPrefix(got, "a b é") || !strings.HasSuffix(got, "...") || strings.Contains(got, "\ufffd") {
		t.Errorf("%q", got)
	}
}

func TestCodexItems(t *testing.T) {
	var th codexThread
	if err := json.Unmarshal([]byte(`{"status":{"type":"active","activeFlags":["waitingOnUserInput"]},"turns":[{"items":[
		{"type":"commandExecution","command":"ls","status":"completed","exitCode":2},{"type":"commandExecution","command":"pwd","status":"completed","exitCode":0},
		{"type":"fileChange","status":"declined"},{"type":"mcpToolCall","tool":"x","arguments":{"a":1},"status":"inProgress"},{"type":"reasoning"}]}]}`), &th); err != nil {
		t.Fatal(err)
	}
	var u Turn
	for _, i := range th.Turns[0].Items {
		i.add(&u)
	}
	want := []Tool{{"shell", "ls", "error"}, {"shell", "pwd", "ok"}, {"edit", "", "error"}, {"x", `{"a":1}`, "running"}}
	if !reflect.DeepEqual(u.Tools, want) {
		t.Errorf("%+v", u.Tools)
	}
	if st := codexStatus(th); !st.Busy || st.Dialog != "question" {
		t.Errorf("%+v", st)
	}
}

// serveWS answers the upgrade with head and then sends raw; what the client sends after its request goes to got.
func serveWS(t *testing.T, head string, raw []byte, got chan<- byte) string {
	t.Helper()
	sock := filepath.Join(shortDir(t), "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		for l := ""; l != "\r\n"; {
			if l, err = r.ReadString('\n'); err != nil {
				return
			}
		}
		_, _ = c.Write(append([]byte(head), raw...))
		if b, err := r.ReadByte(); err == nil && got != nil {
			got <- b
		}
	}()
	return sock
}

func TestWebSocketFrames(t *testing.T) {
	const up = "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	long := strings.Repeat("x", 200)
	pong := make(chan byte, 1)
	// a ping, then a message in three parts, one of them with a 16-bit length, then the end
	w, err := dialWS(ctx, serveWS(t, up, []byte("\x89\x02hi\x01\x02ab\x00\x7e\x00\xc8"+long+"\x80\x01c\x88\x00"), pong))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := w.recv(); err != nil || string(b) != "ab"+long+"c" {
		t.Errorf("%q %v", b, err)
	}
	if b := <-pong; b != 0x8a {
		t.Errorf("the ping got %x", b)
	}
	if _, err := w.recv(); err != io.EOF {
		t.Errorf("the end: %v", err)
	}
	w.close()
	for what, raw := range map[string]string{"masked": "\x81\x81", "too long": "\x81\x7f\x7f\xff\xff\xff\xff\xff\xff\xff", "cut off": "\x81\x05ab", "no length": "\x81\x7e\x00", "no long length": "\x81\x7f\x00"} {
		w, err := dialWS(ctx, serveWS(t, up, []byte(raw), nil))
		if err != nil {
			t.Fatal(err)
		}
		_ = w.c.(*net.UnixConn).CloseWrite()
		if b, err := w.recv(); err == nil {
			t.Errorf("%s: %q", what, b)
		}
		w.close()
	}
	if _, err := dialWS(ctx, serveWS(t, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n", nil, nil)); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("another server: %v", err)
	}
}
