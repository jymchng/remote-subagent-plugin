package guest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/sshhost"
)

// TestMain lets the test binary be the guest daemon: `<binary> guest serve --foreground --home HOME`.
func TestMain(m *testing.M) {
	if len(os.Args) == 6 && os.Args[1] == "guest" && os.Args[2] == "serve" && os.Args[4] == "--home" {
		fakeDaemon(os.Args[5])
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeDaemon answers its two sockets until SIGTERM. What it gets on guest.sock it sends back.
func fakeDaemon(home string) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	_ = os.WriteFile(filepath.Join(home, "rsapd.pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
	for _, name := range []string{Socket(home), adminSocket(home)} {
		_ = os.Remove(name)
		ln, err := net.Listen("unix", name)
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() { io.Copy(c, c); c.Close() }()
			}
		}()
	}
	select {
	case <-sig:
	case <-time.After(2 * time.Minute): // the test is gone
	}
}

// guestHome is a short path for a guest of mesh m, whose daemon is stopped when the test ends.
func guestHome(t *testing.T, m *pki.Mesh) string {
	t.Helper()
	parent := os.TempDir()
	if len(parent) > 20 { // the sockets have to fit into 107 characters
		parent = "/var/tmp"
	}
	d, err := os.MkdirTemp(parent, "guest")
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(d, sshhost.MeshShort(m.Self.MeshID))
	t.Cleanup(func() {
		if err := Stop(home); err != nil {
			t.Errorf("stop: %v", err)
		}
		os.RemoveAll(d)
	})
	return home
}

func newMesh(t *testing.T) *pki.Mesh {
	t.Helper()
	m, err := pki.Init(t.TempDir(), "alpha", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func serve(t *testing.T, home string, q Request, more string, promote func(string, Request, func(pki.JoinRequest) (pki.JoinResponse, error)) (Reply, error)) []Reply {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(q)
	var out bytes.Buffer
	if err := Serve(home, exe, strings.NewReader(string(b)+"\n"+more), &out, promote); err != nil {
		t.Fatal(err)
	}
	var rs []Reply
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if l == "" {
			continue
		}
		var r Reply
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("%q: %v", l, err)
		}
		rs = append(rs, r)
	}
	return rs
}

func pidOf(t *testing.T, home string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(home, "rsapd.pid"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestGuestLife(t *testing.T) {
	m := newMesh(t)
	home := guestHome(t, m)
	t.Setenv("HOME", filepath.Dir(home)) // login files of other agents go there
	q := Request{Op: "start", CA: string(m.Self.CACert()), State: State{MeshID: m.Self.MeshID, Machine: "box", Sponsor: "alpha"}}

	// no guest: nothing to attach to, and the sponsor is told so on one line
	var out bytes.Buffer
	if err := Attach(home, strings.NewReader(""), &out); err == nil || !strings.Contains(out.String(), "\n"+sshhost.Attached+"there is no guest any more\n") {
		t.Errorf("attach without a guest: %v %q", err, out.String())
	}

	first := serve(t, home, q, "", nil)[0]
	if !first.Started || first.Error != "" || len(first.Pin) != 64 || !Running(home) {
		t.Fatalf("start: %+v", first)
	}
	if id, err := pki.LoadGuest(home, m.Self.MeshID, "box"); err != nil || id.Fingerprint() != first.Pin {
		t.Errorf("the pin is not that of the guest's certificate: %v", err)
	}
	pid := pidOf(t, home)
	if again := serve(t, home, q, "", nil)[0]; again.Started || again.Error != "" || again.Pin != first.Pin || pidOf(t, home) != pid {
		t.Errorf("a second start of the same guest: %+v", again)
	}
	changed := q
	changed.State.NoAuto = true
	if r := serve(t, home, changed, "", nil)[0]; !r.Started || r.Pin != first.Pin || pidOf(t, home) == pid {
		t.Errorf("a new setting must restart the daemon and keep the certificate: %+v", r)
	}
	if st, err := Load(home); err != nil || !st.NoAuto {
		t.Errorf("the state: %+v %v", st, err)
	}

	// Attach starts a daemon that has gone, and joins both directions
	if err := Stop(home); err != nil || Running(home) {
		t.Fatalf("stop: %v", err)
	}
	if err := Stop(home); err != nil {
		t.Errorf("stopping a guest that does not run: %v", err)
	}
	ir, iw := io.Pipe()
	or, ow := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- Attach(home, ir, ow); ow.Close() }()
	br := bufio.NewReader(or)
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(l, sshhost.Attached) {
			if strings.TrimSpace(strings.TrimPrefix(l, sshhost.Attached)) != "ok" {
				t.Fatalf("attach: %q", l)
			}
			break
		}
	}
	fmt.Fprintln(iw, "through the guest")
	if l, err := br.ReadString('\n'); err != nil || l != "through the guest\n" {
		t.Errorf("echo: %q %v", l, err)
	}
	iw.Close()
	go io.Copy(io.Discard, br)
	if err := <-done; err != nil {
		t.Errorf("attach ended with %v", err)
	}
}

func TestStartTrouble(t *testing.T) {
	m := newMesh(t)
	home := guestHome(t, m)
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	// a daemon that ends at once: its last words are in the error, on one line
	dying := filepath.Join(t.TempDir(), "rsap")
	if err := os.WriteFile(dying, []byte("#!/bin/sh\necho no; echo space left; exit 3\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := start(home, State{Bin: dying}); err == nil || !strings.Contains(err.Error(), "ended at once") || !strings.Contains(err.Error(), "exit status 3") || !strings.HasSuffix(err.Error(), ": no space left") {
		t.Errorf("a daemon that ends: %v", err)
	}
	if err := start(home, State{Bin: filepath.Join(home, "nosuch")}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a binary that is gone: %v", err)
	}
	if err := save(home, State{MeshID: m.Self.MeshID, Machine: "box", Sponsor: "alpha", Bin: dying}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Attach(home, strings.NewReader(""), &out); err == nil || !strings.Contains(out.String(), "no space left") || strings.Count(strings.TrimSpace(out.String()), "\n") != 0 {
		t.Errorf("attach to a guest that cannot start: %v %q", err, out.String())
	}
	// a pid file that names no process must never lead to a signal
	ln, err := net.Listen("unix", adminSocket(home))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := stop(home); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stop without a pid file: %v", err)
	}
	for _, pid := range []string{"", "1", "-1", "0", "x"} {
		os.WriteFile(filepath.Join(home, "rsapd.pid"), []byte(pid), 0o600)
		if err := stop(home); err == nil || err.Error() != "bad rsapd.pid" {
			t.Errorf("stop with the pid %q: %v", pid, err)
		}
	}
	// a broken state is not "no guest": the request is refused instead of making a second one
	os.WriteFile(statePath(home), []byte("{"), 0o600)
	q := Request{Op: "start", CA: string(m.Self.CACert()), State: State{MeshID: m.Self.MeshID, Machine: "box", Sponsor: "alpha"}}
	if r := serve(t, home, q, "", nil)[0]; r.Code != sshhost.CodeBootstrap || r.Error == "" {
		t.Errorf("a broken guest.json: %+v", r)
	}
	if WorkDir(home) == home || strings.HasPrefix(WorkDir(home), home+"/") {
		t.Errorf("the work directory %s is inside the guest's home, which a purge deletes", WorkDir(home))
	}
}

func TestPromoteAsksTheSponsor(t *testing.T) {
	m := newMesh(t)
	home := guestHome(t, m)
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	q := Request{Op: "promote", Token: "tok", State: State{MeshID: m.Self.MeshID, Machine: "box", Sponsor: "alpha"}}
	if r := serve(t, home, q, "", nil)[0]; r.Error == "" {
		t.Error("a promotion without a guest succeeded")
	}
	if err := save(home, q.State); err != nil {
		t.Fatal(err)
	}
	var admitted pki.JoinResponse
	promote := func(h string, got Request, send func(pki.JoinRequest) (pki.JoinResponse, error)) (Reply, error) {
		if h != home || got.Token != "tok" {
			t.Errorf("promote got %s %+v", h, got)
		}
		var err error
		admitted, err = send(pki.JoinRequest{Machine: "box"})
		return Reply{Port: 7777}, err
	}
	resp, _ := json.Marshal(pki.JoinResponse{CertPEM: []byte("cert")})
	rs := serve(t, home, q, string(resp)+"\n", promote)
	if len(rs) != 2 || rs[0].Join == nil || rs[0].Join.Machine != "box" || rs[1].Join != nil || rs[1].Port != 7777 || string(admitted.CertPEM) != "cert" {
		t.Errorf("answers %+v, admitted %q", rs, admitted.CertPEM)
	}
	// the sponsor goes away in the middle
	if rs := serve(t, home, q, "", promote); len(rs) != 2 || rs[1].Error == "" {
		t.Errorf("without the sponsor's answer: %+v", rs)
	}
	q.Op = "dance"
	if r := serve(t, home, q, "", nil)[0]; !strings.Contains(r.Error, `unknown request "dance"`) {
		t.Errorf("an unknown request: %+v", r)
	}
	for _, in := range []string{"", "no line end", "not json\n"} {
		var out bytes.Buffer
		if err := Serve(home, "/bin/false", strings.NewReader(in), &out, nil); err == nil || out.Len() != 0 {
			t.Errorf("request %q: %v %q", in, err, out.String())
		}
	}
	if err := Serve(filepath.Join(home, "no", "dir"), "/bin/false", strings.NewReader("{}\n"), io.Discard, nil); err != nil {
		t.Errorf("a home without a parent is told to the sponsor, not returned: %v", err)
	}
}
