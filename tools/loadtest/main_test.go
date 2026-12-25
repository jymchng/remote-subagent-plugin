package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// asProgram makes a copy of the test binary behave as the loadtest program. A run of the load test starts itself
// again as daemon, session host, stub claude and rsap; under `go test` that is the test binary.
const asProgram = "LT_TEST_AS_PROGRAM"

func TestMain(m *testing.M) {
	if os.Getenv(asProgram) != "" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// program runs the load test's command line as a process of its own, under the given name.
func program(t *testing.T, name string, env []string, args ...string) (out string, code int) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(self, args...)
	c.Args[0] = name
	c.Env = append(append(os.Environ(), asProgram+"=1"), env...)
	b, err := c.CombinedOutput()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	return string(b), c.ProcessState.ExitCode()
}

// shortDir is a temporary directory whose sockets stay under the length limit of a unix socket path.
func shortDir(t *testing.T) string {
	t.Helper()
	parent := os.TempDir()
	if len(parent) > 20 {
		parent = "/var/tmp"
	}
	d, err := os.MkdirTemp(parent, "lt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// stdoutOf returns what f prints.
func stdoutOf(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	got := make(chan string, 1)
	go func() { b, _ := io.ReadAll(r); got <- string(b) }()
	func() {
		defer func() { os.Stdout = old; w.Close() }()
		f()
	}()
	return <-got
}

func writeTemp(t *testing.T, name, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCommandLine(t *testing.T) {
	csv := writeTemp(t, "bench.csv", sample)
	for _, c := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"loadtest", nil, 2, "usage: loadtest run|daemon|report"},
		{"loadtest", []string{"dance"}, 1, `unknown command "dance"`},
		{"loadtest", []string{"run", "-nosuch"}, 1, "flag provided but not defined: -nosuch"},
		{"loadtest", []string{"daemon", "-nosuch"}, 1, "flag provided but not defined"},
		{"loadtest", []string{"report"}, 1, "usage: loadtest report"},
		{"loadtest", []string{"benchgate", csv}, 1, "4 benchmark regression(s)"},
		{"loadtest", []string{"rsap", "help"}, 0, "usage: rsap <command>"},
		{"/x/claude", []string{"--version"}, 0, "2.1.339 (Claude Code)"},
		{"/x/claude", []string{"dance"}, 2, "stub claude: unsupported"},
		{"/x/claude", []string{"loadtest-host", "-nosuch"}, 1, "session host: flag provided but not defined"},
	} {
		out, code := program(t, c.name, nil, c.args...)
		if code != c.code || !strings.Contains(out, c.want) {
			t.Errorf("%s %v: exit %d, want %d with %q:\n%s", c.name, c.args, code, c.code, c.want, out)
		}
	}
}

func TestBenchGateCommand(t *testing.T) {
	var err error
	out := stdoutOf(t, func() { err = runBenchGate([]string{"-threshold", "30", writeTemp(t, "b.csv", sample)}) })
	if err == nil || !strings.Contains(out, "REGRESSION Edge-4 sec/op: 1.5e-08 -> 2.5e-08 (+66.67%)") || strings.Contains(out, "REGRESSION FrameEncode-4") {
		t.Errorf("threshold 30: err %v\n%s", err, out)
	}
	clean := ",base.txt,,head.txt,,,\n,sec/op,CI,sec/op,CI,vs base,P\nA-4,4.0e-07,1%,4.1e-07,2%,~,p=0.2 n=8\n"
	out = stdoutOf(t, func() { err = runBenchGate([]string{writeTemp(t, "c.csv", clean)}) })
	if err != nil || !strings.Contains(out, "1 comparisons checked") || !strings.Contains(out, "no regression") {
		t.Errorf("clean: err %v\n%s", err, out)
	}
	if err := runBenchGate(nil); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("no file: %v", err)
	}
	if err := runBenchGate([]string{"/nosuch/file"}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	if err := runBenchGate([]string{"-nosuch"}); err == nil {
		t.Error("an unknown flag was accepted")
	}
}

func TestStub(t *testing.T) {
	var code int
	if out := stdoutOf(t, func() { code = runStub([]string{"agents", "--json"}) }); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Errorf("agents: %d %q", code, out)
	}
	for _, a := range []string{"stop", "rm"} {
		if code := runStub([]string{a, "00000001"}); code != 0 {
			t.Errorf("%s: %d", a, code)
		}
	}
	// --bg asks the session host, whatever it answers
	sock := filepath.Join(shortDir(t), "ctl.sock")
	t.Setenv("LOADTEST_CTL", sock)
	if code := runStub([]string{"--bg", "x"}); code != 1 {
		t.Errorf("--bg without a session host: %d", code)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	answers := []string{`{"short":"00800000"}` + "\n", `{"error":"no threads"}` + "\n", "", "junk\n"}
	asked := make(chan string, len(answers))
	go func() {
		for _, a := range answers {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b := make([]byte, 100)
			n, _ := c.Read(b)
			asked <- string(bytes.TrimSpace(b[:n]))
			c.Write([]byte(a))
			c.Close()
		}
	}()
	if out := stdoutOf(t, func() { code = runStub([]string{"--bg", "--name", "x", "do it"}) }); code != 0 || out != "backgrounded \u00b7 00800000\n" {
		t.Errorf("--bg: %d %q", code, out)
	}
	if got := <-asked; got != `{"op":"spawn"}` {
		t.Errorf("the host was asked %q", got)
	}
	for _, a := range answers[1:] {
		if out := stdoutOf(t, func() { code = runStub([]string{"--bg", "x"}) }); code != 1 || out != "" {
			t.Errorf("--bg with the answer %q: %d %q", a, code, out)
		}
	}
}
