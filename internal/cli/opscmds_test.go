package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestNewCommandsDaemonDownAndUsage(t *testing.T) {
	e := newEnv(t)
	for _, args := range [][]string{
		{"machines"}, {"resolve", "x"}, {"alias", "ls"}, {"resume", "x"}, {"tail", "-n", "1"}, {"spool", "ls"}, {"msg", "x"},
	} {
		if _, se, code := e.run(nil, args...); code != ExitNotRunning || !strings.Contains(se, "not running") {
			t.Errorf("%v with no daemon: %d %q", args, code, se)
		}
	}
	for _, args := range [][]string{
		{"machines", "extra"}, {"resolve"}, {"alias"}, {"alias", "set", "x"}, {"alias", "frob"}, {"resume"},
		{"tail", "a", "b"}, {"spool"}, {"spool", "purge"}, {"spool", "purge", "x", "--all"}, {"spool", "ls", "x"},
		{"config"}, {"config", "edit"}, {"completion"}, {"completion", "tcsh"}, {"mesh", "revoke"},
		{"msg"}, {"msg", "x", "--from", "y"}, {"msg", "--from", "y", "-n", "0"},
	} {
		if _, _, code := e.run(nil, args...); code != ExitUsage {
			t.Errorf("%v: want usage exit %d, got %d", args, ExitUsage, code)
		}
	}
}

// The new commands against a real daemon and fake claude sessions: machines, resolve, alias, tail,
// resume, and spool outside a mesh.
func TestNewCommandsEndToEnd(t *testing.T) {
	e := newEnv(t)
	e.up()
	if so, se, code := e.run(nil, "spawn", "local", "--name", "w1", "--wait", "10", "hello"); code != 0 {
		t.Fatalf("spawn: %d %q %q", code, so, se)
	}

	// machines: this machine, its idle session, the detail fields
	so, _, code := e.run(nil, "machines", "--json")
	var mr struct {
		Machines []struct {
			Name     string
			Self     bool
			Known    bool
			CPUs     float64
			OS       string
			Sessions struct{ Busy, Idle, Other int }
		}
		InMesh bool `json:"in_mesh"`
	}
	if code != 0 || json.Unmarshal([]byte(so), &mr) != nil || len(mr.Machines) != 1 || mr.InMesh {
		t.Fatalf("machines --json: %d %q", code, so)
	}
	if m := mr.Machines[0]; m.Name != "mach1" || !m.Self || !m.Known || m.CPUs <= 0 || m.OS == "" || m.Sessions.Idle+m.Sessions.Busy != 1 {
		t.Fatalf("machines row: %+v", m)
	}
	if so, _, _ := e.run(nil, "machines", "--detail"); !strings.Contains(so, "CLAUDE") || !strings.Contains(so, "mach1 *") {
		t.Fatalf("machines --detail:\n%s", so)
	}

	// resolve
	so, _, code = e.run(nil, "resolve", "@w1", "--json")
	var rr struct {
		ID, Alias, Address, Kind string
		Local                    bool
	}
	if code != 0 || json.Unmarshal([]byte(so), &rr) != nil || rr.Kind != "session" || rr.Alias != "w1" || !rr.Local || !strings.HasPrefix(rr.ID, "mach1/") {
		t.Fatalf("resolve: %d %q", code, so)
	}
	if _, se, code := e.run(nil, "resolve", "nobody"); code != ExitNotFound || !strings.Contains(se, "not_found") {
		t.Fatalf("resolve unknown: %d %q", code, se)
	}

	// alias set, ls, a bad alias, rm, set back
	if so, se, code := e.run(nil, "alias", "set", "w1", "builder"); code != 0 || !strings.Contains(so, `now "builder"`) {
		t.Fatalf("alias set: %d %q %q", code, so, se)
	}
	if so, _, _ := e.run(nil, "alias", "ls"); !strings.Contains(so, "builder") || strings.Contains(so, "w1 ") {
		t.Fatalf("alias ls:\n%s", so)
	}
	if _, se, code := e.run(nil, "alias", "set", "builder", "Bad Alias"); code != ExitUsage || !strings.Contains(se, "bad_alias") {
		t.Fatalf("bad alias: %d %q", code, se)
	}
	if so, _, code := e.run(nil, "alias", "rm", "@builder"); code != 0 || !strings.Contains(so, "no longer") {
		t.Fatalf("alias rm: %d %q", code, so)
	}
	if _, _, code := e.run(nil, "resolve", "@builder"); code != ExitNotFound {
		t.Fatalf("a removed alias still resolves: %d", code)
	}
	if _, _, code := e.run(nil, "alias", "set", rr.ID, "builder"); code != 0 {
		t.Fatalf("alias set by ID: %d", code)
	}

	// tail sees a message sent while it watches
	c := exec.Command(rsapBin, "tail", "-n", "2", "--json", "@builder")
	c.Env = e.vars
	var tout, terr bytes.Buffer
	c.Stdout, c.Stderr = &tout, &terr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	time.Sleep(500 * time.Millisecond) // the watch is in place before the send
	if so, se, code := e.run(nil, "send", "@builder", "ping"); code != 0 {
		t.Fatalf("send: %d %q %q", code, so, se)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("tail: %v %q", err, terr.String())
		}
	case <-time.After(15 * time.Second):
		c.Process.Kill()
		t.Fatalf("tail saw no events: %q %q", tout.String(), terr.String())
	}
	lines := strings.Split(strings.TrimSpace(tout.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"event":"ingress"`) || !strings.Contains(lines[1], `"event":"delivered"`) ||
		!strings.Contains(tout.String(), rr.ID) {
		t.Fatalf("tail output:\n%s", tout.String())
	}

	// resume: a running session is left alone; a stopped one starts again
	if so, _, code := e.run(nil, "resume", "builder"); code != 0 || !strings.Contains(so, "not stopped") {
		t.Fatalf("resume a running session: %d %q", code, so)
	}
	if _, _, code := e.run(nil, "stop", "builder", "--yes"); code != 0 {
		t.Fatalf("stop: %d", code)
	}
	so, se, code := e.run(nil, "resume", "builder", "--json", "carry", "on")
	if code != 0 || !strings.Contains(so, `"result":"resumed"`) {
		t.Fatalf("resume: %d %q %q", code, so, se)
	}
	for _, x := range e.ls() {
		if x.Alias == "builder" && x.Status == "stopped" {
			t.Fatalf("still stopped after resume: %+v", x)
		}
	}
	if _, se, code := e.run(nil, "resume", "nobody"); code != ExitNotFound {
		t.Fatalf("resume unknown: %d %q", code, se)
	}

	// spool: no mesh, no spool (exit 5)
	if _, se, code := e.run(nil, "spool", "ls"); code != ExitNotInMesh || !strings.Contains(se, "not in a mesh") {
		t.Fatalf("spool ls outside a mesh: %d %q", code, se)
	}
	if _, _, code := e.run(nil, "spool", "purge", "--all", "--yes"); code != ExitNotInMesh {
		t.Fatalf("spool purge outside a mesh: %d", code)
	}
}

// P16-R10: a destructive command asks on a terminal and needs --yes otherwise.
func TestConfirm(t *testing.T) {
	old := isTerminal
	defer func() { isTerminal = old }()
	cases := []struct {
		yes   bool
		tty   bool
		input string
		want  int
	}{
		{true, false, "", ExitOK},
		{false, false, "y\n", ExitAuth}, // no terminal: refused even if "y" is piped in
		{false, true, "y\n", ExitOK},
		{false, true, "YES\n", ExitOK},
		{false, true, "n\n", ExitGeneric},
		{false, true, "\n", ExitGeneric},
	}
	for _, c := range cases {
		tty := c.tty
		isTerminal = func(io.Reader) bool { return tty }
		var errOut bytes.Buffer
		if got := confirm(c.yes, strings.NewReader(c.input), &errOut, "x", "doing x", "Do x?"); got != c.want {
			t.Errorf("yes=%v tty=%v input=%q: got %d, want %d (%s)", c.yes, c.tty, c.input, got, c.want, errOut.String())
		}
	}
}

func TestMeshRevokeAsks(t *testing.T) {
	e := newEnv(t)
	if so, se, code := e.run(nil, "mesh", "init", "--name", "mach1", "--listen", "127.0.0.1:0"); code != 0 {
		t.Fatalf("mesh init: %d %q %q", code, so, se)
	}
	if _, se, code := e.run(nil, "mesh", "revoke", "other"); code != ExitAuth || !strings.Contains(se, "--yes") {
		t.Fatalf("revoke without --yes: %d %q", code, se)
	}
	if _, err := os.Stat(e.root + "/h/pki/revoked.json"); err == nil {
		t.Fatal("a refused revoke wrote the revocation list")
	}
	if so, se, code := e.run(nil, "mesh", "revoke", "other", "--yes"); code == ExitAuth || code == ExitUsage {
		t.Fatalf("revoke --yes was not let through: %d %q %q", code, so, se)
	}
	// unrevoke lifts a block: it does not ask
	if _, se, code := e.run(nil, "mesh", "unrevoke", "other"); code == ExitAuth {
		t.Fatalf("unrevoke asked: %q", se)
	}
}

// Every command Run accepts is completed, and completion offers no command Run lacks.
func TestCompletionCoversEveryCommand(t *testing.T) {
	src, err := os.ReadFile("cli.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	body := s[strings.Index(s, "func Run("):strings.Index(s, "func daemonConfig(")]
	var run []string
	for _, m := range regexp.MustCompile(`case ((?:"[a-z-]+",? ?)+):`).FindAllStringSubmatch(body, -1) {
		for _, q := range regexp.MustCompile(`"([a-z][a-z-]*)"`).FindAllStringSubmatch(m[1], -1) {
			run = append(run, q[1])
		}
	}
	sort.Strings(run)
	inRun := map[string]bool{"version": true} // answered in main
	for _, c := range run {
		inRun[c] = true
		if _, ok := commandTree[c]; !ok {
			t.Errorf("Run accepts %q but completion does not offer it", c)
		}
	}
	for c := range commandTree {
		if !inRun[c] {
			t.Errorf("completion offers %q, which Run does not accept", c)
		}
	}
}

func TestCompletionBash(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	complete := func(words ...string) string {
		script := bashCompletion() + "\nCOMP_WORDS=(" + strings.Join(words, " ") + "); COMP_CWORD=" +
			string(rune('0'+len(words)-1)) + "; _rsap; echo \"${COMPREPLY[*]}\"\n"
		out, err := exec.Command(bash, "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("bash: %v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := complete("rsap", "sp"); got != "spawn spool" {
		t.Errorf("rsap sp<TAB>: %q", got)
	}
	if got := complete("rsap", "spool", "''"); got != "ls stats purge" {
		t.Errorf("rsap spool <TAB>: %q", got)
	}
	if got := complete("rsap", "stop", "x", "--"); got != "--tree --keep-workdir --yes --json" {
		t.Errorf("rsap stop x --<TAB>: %q", got)
	}
	if got := complete("rsap", "machines", "--d"); got != "--detail" {
		t.Errorf("rsap machines --d<TAB>: %q", got)
	}
	for shell, gen := range map[string]func() string{"zsh": zshCompletion, "fish": fishCompletion} {
		p, err := exec.LookPath(shell)
		if err != nil {
			continue // not installed here: syntax checked where it is
		}
		f := t.TempDir() + "/rsap." + shell
		os.WriteFile(f, []byte(gen()), 0o644)
		if out, err := exec.Command(p, "-n", f).CombinedOutput(); err != nil {
			t.Errorf("%s -n: %v\n%s", shell, err, out)
		}
	}
	if !strings.HasPrefix(zshCompletion(), "#compdef rsap") || !strings.Contains(fishCompletion(), "complete -c rsap") {
		t.Error("zsh or fish script lacks its header")
	}
}

// `rsap send` names the message on stderr, its stdout stays the result alone, and `rsap msg` finds the message.
func TestMsgCommand(t *testing.T) {
	e := newEnv(t)
	e.up()
	if so, se, code := e.run(nil, "spawn", "local", "--name", "w1", "--wait", "10", "hello"); code != 0 {
		t.Fatalf("spawn: %d %q %q", code, so, se)
	}
	so, se, _ := e.run(nil, "send", "@w1", "hi")
	i := strings.Index(se, "msg_id ")
	if i < 0 || strings.Contains(so, "msg_id") {
		t.Fatalf("send: stdout %q, stderr %q", so, se)
	}
	id := strings.Fields(se[i:])[1]
	var r struct {
		Messages []struct {
			MsgID string `json:"msg_id"`
			State string `json:"state"`
		} `json:"messages"`
	}
	so, se, code := e.run(nil, "msg", id, "--json")
	if code != 0 || json.Unmarshal([]byte(so), &r) != nil || len(r.Messages) != 1 || r.Messages[0].MsgID != id || r.Messages[0].State == "" {
		t.Fatalf("msg --json: %d %q %q", code, so, se)
	}
	if so, _, code = e.run(nil, "msg", id); code != 0 || !strings.Contains(so, id) || !strings.Contains(so, r.Messages[0].State) {
		t.Errorf("msg: %d %q", code, so)
	}
	if _, _, code = e.run(nil, "msg", "no-such-id"); code != ExitNotFound {
		t.Errorf("unknown id: exit %d", code)
	}
}
