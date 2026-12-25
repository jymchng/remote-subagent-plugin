package cli

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
)

func TestLogCommand(t *testing.T) {
	e := newEnv(t)
	for _, args := range [][]string{{"log"}, {"log", "a", "b"}, {"log", "a", "-n", "-1"}, {"log", "a", "--turn", "0"}, {"log", "a", "--turn", "1", "-f"}, {"log", "a", "--turn", "1", "-n", "2"}, {"log", "a", "--frob"}} {
		if _, _, code := e.run(nil, args...); code != ExitUsage {
			t.Errorf("%v exits %d", args, code)
		}
	}
	if _, _, code := e.run(nil, "log", "a"); code != ExitNotRunning {
		t.Errorf("without a daemon: %d", code)
	}
	e.up()
	if so, se, code := e.run(nil, "spawn", "local", "--name", "w1", "--wait", "10", "say \x1b[2J password=hunter22"); code != 0 {
		t.Fatalf("spawn: %d %q %q", code, so, se)
	}
	so, se, code := e.run(nil, "log", "w1")
	if code != 0 || se != "" || !strings.Contains(so, "== user\n  say \\x1b[2J password=[redacted]\n") || strings.Contains(so, "\x1b") {
		t.Errorf("log: %d %q %q", code, so, se)
	}
	if so, _, code := e.run(nil, "log", "w1", "--turn", "1", "--raw"); code != 0 || !strings.Contains(so, `"password=hunter22`) && !strings.Contains(so, "hunter22") || !strings.HasSuffix(so, "}\n") {
		t.Errorf("--raw: %d %q", code, so)
	}
	if _, se, code := e.run(nil, "log", "nobody"); code != ExitNotFound || !strings.Contains(se, "[not_found]") {
		t.Errorf("nobody: %d %s", code, se)
	}
	if _, _, code := e.run(nil, "attach", "nobody"); code != ExitNotFound {
		t.Errorf("attach nobody: %d", code)
	}
}

type fullPipe struct{ bytes.Buffer }

func (*fullPipe) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestSafeOut(t *testing.T) {
	var b bytes.Buffer
	o := safeOut{w: &b}
	for _, p := range []string{"a\x1b[2J\xc3", "", "\xa9b\nsecond ", "\x9b", "line"} { // é is cut in two
		if err := o.write([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	if b.String() != "a\\x1b[2Jéb\n" {
		t.Errorf("%q", b.String())
	}
	o.flush()
	if b.String() != "a\\x1b[2Jéb\nsecond \\x9bline" {
		t.Errorf("%q", b.String())
	}
	b.Reset()
	o = safeOut{w: &b, raw: true}
	_ = o.write([]byte("\x1b\xff"))
	if o.flush(); b.String() != "\x1b\xff" {
		t.Errorf("raw: %q", b.String())
	}
	o = safeOut{w: &fullPipe{}}
	if o.write([]byte("x\n")) == nil {
		t.Error("the end of the pipe goes unnoticed")
	}
	if s := deadlines(daemon.Listed{Status: "busy", StuckFor: "12m"}, time.Now()); s != "  [stuck? nothing written for 12m]" {
		t.Error(s)
	}
}

// What a session said reaches a terminal without its control characters, and a script as it is.
func TestSessionTextOnATerminal(t *testing.T) {
	e := newEnv(t)
	e.up()
	said := "reply to: go \x1b]0;owned\x07\u009b31m"
	if so, se, code := e.run(nil, "spawn", "local", "--name", "w1", "--wait", "10", strings.TrimPrefix(said, "reply to: ")); code != 0 || !strings.HasSuffix(so, "first reply:\n"+said+"\n") {
		t.Fatalf("spawn: %d %q %q", code, so, se)
	}
	t.Setenv("RSAP_HOME", e.root+"/h") // from here in this process, where the terminal can be faked
	old := isTerminalOut
	defer func() { isTerminalOut = old }()
	for tty, want := range map[bool]string{false: said + "\n", true: "reply to: go \\x1b]0;owned\\x07\\u009b31m\n"} {
		isTerminalOut = func(io.Writer) bool { return tty }
		for name, cmd := range map[string]func([]string, io.Writer, io.Writer) int{"result": cmdResult, "wait": cmdWait} {
			var so, se bytes.Buffer
			if code := cmd([]string{"w1"}, &so, &se); code != 0 || so.String() != want {
				t.Errorf("%s, terminal %v: %d %q %q", name, tty, code, so.String(), se.String())
			}
		}
	}
}
