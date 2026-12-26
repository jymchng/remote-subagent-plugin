package sshhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/sshconn"
)

const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// answers installs an ssh that ignores what it is asked and runs script.
func answers(t *testing.T, script string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(bin, []byte("#!/bin/bash\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sshconn.Configure(bin, 0)
	t.Cleanup(func() { sshconn.Configure("ssh", 0) })
}

func fails(t *testing.T, what string, err error, wantCode, wantText string) {
	t.Helper()
	if code(err) != wantCode || err == nil || !strings.Contains(err.Error(), wantText) {
		t.Errorf("%s: %v (%s), want %s with %q", what, err, code(err), wantCode, wantText)
	}
}

func TestHostThatAnswersNonsense(t *testing.T) {
	c := client("box")
	flood := `while :; do echo "motd motd motd motd motd motd motd motd motd"; done`
	long := fmt.Sprintf(`head -c %d /dev/zero | tr '\0' x; echo`, 2*maxLine)
	open := func() error { _, err := c.Open(ctx10(t), sha); return err }
	attach := func() error { _, err := c.Attach(ctx10(t), "/x/y", sha); return err }
	serve := func() error {
		var rep struct{ OK bool }
		_, _, err := c.Serve(ctx10(t), "/x/y", sha, map[string]string{"op": "start"}, &rep)
		return err
	}

	answers(t, "exit 0")
	fails(t, "open, nothing", open(), CodeUnreachable, "")
	fails(t, "attach, nothing", attach(), CodeUnreachable, "")
	fails(t, "serve, nothing", serve(), CodeBootstrap, "did not start")
	answers(t, flood)
	fails(t, "open, a flood", open(), CodeBootstrap, "prints too much at login")
	fails(t, "attach, a flood", attach(), CodeBootstrap, "prints too much at login")
	fails(t, "serve, a flood", serve(), CodeBootstrap, "no answer among what the login prints")
	answers(t, `echo "Welcome"; echo "@@attach=there is no guest any more"; sleep 5`)
	fails(t, "attach, no guest", attach(), CodeBootstrap, "box: there is no guest any more")
	answers(t, "echo '{broken'; sleep 5")
	fails(t, "serve, broken JSON", serve(), CodeBootstrap, "did not start")

	// a line longer than any of ours is skipped, whatever is in it; the answer after it counts
	answers(t, long+`; echo "@@os=Linux"; echo "@@arch=aarch64"; echo "@@probe=1"; cat >/dev/null`)
	s, err := c.Open(ctx10(t), sha)
	if err != nil {
		t.Fatal(err)
	}
	if s.Probe.OS != "linux" || s.Probe.Arch != "arm64" {
		t.Errorf("the probe: %+v", s.Probe)
	}
	s.Close()

	// attach joins the bytes after "ok", those that came in the same packet too
	answers(t, `printf 'hello\n@@attach=ok\nfirst '; cat`)
	conn, err := c.Attach(ctx10(t), "/x/y", sha)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintln(conn, "second")
	b := make([]byte, len("first second\n"))
	if _, err := io.ReadFull(conn, b); err != nil || string(b) != "first second\n" {
		t.Errorf("%q %v", b, err)
	}
}

// A host that hangs must not hang the daemon: the caller's deadline ends ssh and says so.
func TestHostThatHangs(t *testing.T) {
	answers(t, "exec sleep 60")
	c := client("box")
	soon := func() context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		t.Cleanup(cancel)
		return ctx
	}
	t0 := time.Now()
	_, err := c.Open(soon(), sha)
	fails(t, "open", err, CodeUnreachable, "did not answer in time")
	_, err = c.Attach(soon(), "/x/y", sha)
	fails(t, "attach", err, CodeUnreachable, "did not answer in time")
	_, _, err = c.Serve(soon(), "/x/y", sha, "x", &struct{}{})
	fails(t, "serve", err, CodeBootstrap, "did not start in time")
	if d := time.Since(t0); d > 30*time.Second {
		t.Errorf("three deadlines of 0.2 s took %v", d)
	}
}

func TestNothingBadReachesACommand(t *testing.T) {
	answers(t, "echo called >&2; exit 9")
	good := client("box")
	bad := map[string]func() error{
		"open, mesh id":     func() error { c := good; c.MeshShort = "x;y"; _, err := c.Open(ctx10(t), ""); return err },
		"open, checksum":    func() error { _, err := good.Open(ctx10(t), "x"); return err },
		"open, host":        func() error { c := good; c.Host.GuestDir = "/a b"; _, err := c.Open(ctx10(t), ""); return err },
		"attach, directory": func() error { _, err := good.Attach(ctx10(t), "/x;y", sha); return err },
		"serve, checksum":   func() error { _, _, err := good.Serve(ctx10(t), "/x/y", "$(id)", 1, nil); return err },
		"attach, no address": func() error {
			c := good
			c.Host.Dest = "-oProxyCommand=x"
			_, err := c.Attach(ctx10(t), "/x/y", sha)
			return err
		},
	}
	for name, f := range bad {
		if err := f(); err == nil || strings.Contains(err.Error(), "called") || code(err) == CodeUnreachable {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestUploadTrouble(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rsap")
	if err := os.WriteFile(file, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	open := func(more string) *Session {
		t.Helper()
		// reads the script up to the request, as the real one does with its own input
		answers(t, `echo "@@disk=1"; echo "@@probe=1"; while read -r l; do case "$l" in "upload "*) break ;; esac; done; `+more)
		s, err := client("box").Open(ctx10(t), sha)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	s := open("exit 1")
	fails(t, "a missing file", s.Upload(ctx10(t), file+"x"), CodeBootstrap, "no such file")
	fails(t, "a full disk", s.Upload(ctx10(t), file), "resource_exhausted", "too little free disk")
	s.Probe.DiskFree = 0 // unknown
	fails(t, "a host that goes away", s.Upload(ctx10(t), file), CodeUnreachable, "")
	s = open(`echo "@@ready=1"; head -c 1000 >/dev/null; echo "@@upload=wrong checksum"; sleep 5`)
	s.Probe.DiskFree = 0
	fails(t, "a copy that arrives changed", s.Upload(ctx10(t), file), CodeBootstrap, "wrong checksum")
	if s.Probe.Have {
		t.Error("the host counts as having the binary")
	}
	if _, err := Checksum(file + "x"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the checksum of a missing file: %v", err)
	}
	if _, err := Checksum(filepath.Dir(file)); err == nil {
		t.Error("a directory has a checksum")
	}
}

func TestClassifySaysWhatToDo(t *testing.T) {
	h := Host{Name: "box", Dest: "u@gpu1"}
	unknown := errors.New("ssh: Host key verification failed.")
	fails(t, "a changed key", Classify(h, errors.New("@ REMOTE HOST IDENTIFICATION HAS CHANGED! @ Host key verification failed.")), CodeHostKey, "ssh-keygen -R")
	fails(t, "an unknown key", Classify(h, unknown), CodeHostKey, "`rsap ssh test box`")
	h.AdHoc = true // not registered, so rsap has no name to test
	fails(t, "ad hoc", Classify(h, unknown), CodeHostKey, "`ssh u@gpu1`")
	h.Port = 2200
	fails(t, "ad hoc with a port", Classify(h, unknown), CodeHostKey, "`ssh -p 2200 u@gpu1`")
	fails(t, "end of file", Classify(h, io.EOF), CodeUnreachable, "ended without an answer")
	known := Errorf(CodeBusy, "busy")
	if Classify(h, known) != known {
		t.Error("an error that has its code gets another")
	}
	s := &Session{host: h, Probe: Probe{OS: "linux", Arch: "amd64", Exec: "ok", Base: "/home/o'neil/x", Claude: "/c"}}
	fails(t, "a home with a quote", s.Check(), CodeBootstrap, "--guest-dir")
	if code(known) != CodeBusy || MeshShort("01234567-89ab-cdef") != "0123456789ab" || MeshShort("ab") != "ab" {
		t.Error("codes or short mesh ids")
	}
}

func TestTableFile(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "hosts.json")
	tb, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"zed", "abe", "mia"} {
		if err := tb.Put(Host{Name: n, Dest: n}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tb.Put(Host{Name: "x y", Dest: "a"}); err == nil {
		t.Error("a bad name is stored")
	}
	if err := errors.Join(tb.Remove("mia"), tb.SetPin("zed", "p1"), tb.SetPin("nobody", "p2")); err != nil {
		t.Fatal(err)
	}
	again, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if all := again.All(); len(all) != 2 || all[0].Name != "abe" || all[1].Name != "zed" || all[1].Pin != "p1" {
		t.Errorf("read again: %+v", all)
	}
	for text, want := range map[string]string{"{": "hosts.json", `[{"name":"ok","dest":"-oProxyCommand=x"}]`: "hosts.json"} {
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", text, err)
		}
	}
	if _, err := Open(d); err == nil {
		t.Error("a directory opens as a table")
	}
	gone, _ := Open(filepath.Join(d, "no", "hosts.json"))
	if err := gone.Put(Host{Name: "a", Dest: "a"}); err == nil {
		t.Error("a table that cannot be written says nothing")
	}
	for addr, want := range map[string]Host{
		"ssh://u@[fe80::1]:2222":                          {Dest: "u@[fe80::1]", Port: 2222},
		"ssh://" + strings.Repeat("a", 31) + ".x.example": {Dest: strings.Repeat("a", 31) + ".x.example"},
	} {
		if h, err := AdHoc(addr); err != nil || h.Dest != want.Dest || h.Port != want.Port || !h.AdHoc || h.Name == "" {
			t.Errorf("%s: %+v %v", addr, h, err)
		}
	}
	if _, err := AdHoc("http://x"); err == nil {
		t.Error("an address that is not ssh")
	}
}
