package sshconn

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	for in, want := range map[string]Target{
		"ssh://gpu1":                 {Host: "gpu1", MeshPort: 7777},
		"ssh://user@gpu1:2222":       {User: "user", Host: "gpu1", Port: 2222, MeshPort: 7777},
		"ssh://user@gpu1/7790":       {User: "user", Host: "gpu1", MeshPort: 7790},
		"ssh://user@[fd00::1]:22/99": {User: "user", Host: "fd00::1", Port: 22, MeshPort: 99},
		"ssh://10.0.0.7":             {Host: "10.0.0.7", MeshPort: 7777},
	} {
		got, err := Parse(in)
		if err != nil || got != want {
			t.Errorf("%s: %+v %v", in, got, err)
		}
		if again, err := Parse(got.String()); err != nil || again != got {
			t.Errorf("%s: printed as %s, read back as %+v %v", in, got, again, err)
		}
	}
	for _, in := range []string{"", "gpu1:7777", "ssh://", "ssh://-oProxyCommand=x", "ssh://-l@gpu1", "ssh://%2doProxyCommand=x", "ssh://a b",
		"ssh://user:secret@gpu1", "ssh://gpu1:0", "ssh://gpu1/x", "ssh://gpu1/70000", "ssh://gpu1?x=1", "ssh://gpu1;id", "ssh://$(id)", "ssh://u%0a@gpu1"} {
		if got, err := Parse(in); err == nil {
			t.Errorf("%q accepted: %+v", in, got)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("the password is in the error: %v", err)
		}
	}
}

// fakeSSH puts a shell script named ssh first in PATH.
func fakeSSH(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestDialCarriesBytesAndPassesFixedArguments(t *testing.T) {
	out := filepath.Join(t.TempDir(), "args")
	fakeSSH(t, `printf '%s\n' "$@" > '`+out+`'; exec cat`)
	c, err := Dial(context.Background(), "ssh://user@gpu1:2222/7790")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 5)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "hello" {
		t.Fatalf("%q %v", b, err)
	}
	got, _ := os.ReadFile(out)
	if want := "-T -o BatchMode=yes -o ConnectTimeout=10 -W 127.0.0.1:7790 -p 2222 -l user -- gpu1"; strings.Join(strings.Fields(string(got)), " ") != want {
		t.Errorf("ssh %s\nwant %s", got, want)
	}
	_ = c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, err := c.Read(b); !os.IsTimeout(err) {
		t.Errorf("a read deadline does not work: %v", err)
	}
}

func TestFailureSaysWhatSSHSaid(t *testing.T) {
	fakeSSH(t, "echo 'user@gpu1: Permission denied (publickey).' >&2; exit 255")
	c, err := Dial(context.Background(), "ssh://user@gpu1")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err = c.Read(make([]byte, 1)); err == nil || !strings.Contains(err.Error(), "Permission denied (publickey)") {
		t.Fatalf("%v", err)
	}
}

func TestCloseEndsSSHAndItsHelpers(t *testing.T) {
	pids := filepath.Join(t.TempDir(), "pids")
	fakeSSH(t, "sleep 60 & echo $$ $! > '"+pids+"'; wait")
	c, err := Dial(context.Background(), "ssh://gpu1")
	if err != nil {
		t.Fatal(err)
	}
	var fields []string
	for i := 0; i < 200 && len(fields) < 2; i++ {
		time.Sleep(10 * time.Millisecond)
		b, _ := os.ReadFile(pids)
		fields = strings.Fields(string(b))
	}
	c.Close()
	for _, p := range fields {
		gone := false
		for i := 0; i < 300 && !gone; i++ {
			out, _ := exec.Command("ps", "-o", "stat=", "-p", p).Output()
			s := strings.TrimSpace(string(out))
			gone = s == "" || strings.HasPrefix(s, "Z") // an orphan may wait for init to reap it
			time.Sleep(10 * time.Millisecond)
		}
		if !gone {
			t.Errorf("process %s still runs", p)
		}
	}
	if len(fields) != 2 {
		t.Fatal("the fake ssh did not start")
	}
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Error("read after close worked")
	}
}

func TestNoSSHClient(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := Dial(context.Background(), "ssh://gpu1"); err == nil || !strings.Contains(err.Error(), "cannot run ssh") {
		t.Fatalf("%v", err)
	}
}
