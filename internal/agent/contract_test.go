package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What every driver must do, with prompts that a scripted model answers: "SAY x" answers x, "SLEEP n" waits first.
// TestLive runs it with the real programs: see RSAP_LIVE_AGENTS below.
func contract(t *testing.T, name string, d Driver) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	v, err := d.Version(ctx)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := Lookup(name)
	if err := info.CheckVersion(v); err != nil {
		t.Fatal(err)
	}
	dir := shortDir(t)
	cwd := filepath.Join(dir, "w")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	s := &Session{Agent: name, Dir: dir, Cwd: cwd, Name: "[LOCAL] a & b", Key: Secret(), Mode: "plan"}
	if err := d.Start(ctx, s, "SLEEP 1 SAY first"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background(), s) })
	if s.ID == "" {
		t.Fatal("no ID")
	}
	last := func() string {
		ts, err := d.Turns(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(ts); n > 0 && ts[n-1].Done {
			return ts[n-1].Text
		}
		return ""
	}
	settled := func(want string) {
		t.Helper()
		for end := time.Now().Add(25 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			st, err := d.Status(ctx, s)
			if err != nil {
				t.Fatal(err)
			}
			if !st.Busy && last() == want {
				return
			}
			if time.Now().After(end) {
				ts, _ := d.Turns(ctx, s)
				t.Fatalf("want %q, have %+v (%+v)", want, ts, st)
			}
		}
	}
	busy := func() {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if st, err := d.Status(ctx, s); err != nil {
				t.Fatal(err)
			} else if st.Busy {
				return
			}
			if time.Now().After(end) {
				t.Fatal("never busy")
			}
		}
	}
	settled("first")
	say := func(text string) bool {
		t.Helper()
		started, err := d.Deliver(ctx, s, Message{From: "uds:/tmp/x y.sock", Name: `m1/"cat"`, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		return started
	}
	if !say("SAY second") {
		t.Error("a message to an idle session begins a turn")
	}
	settled("second")
	if ts, _ := d.Turns(ctx, s); len(ts) != 2 {
		t.Errorf("turns %+v", ts)
	}
	say("SLEEP 2 SAY third")
	busy()
	if say("SAY fourth") {
		t.Error("a message during a turn does not begin one")
	}
	settled("fourth")

	if l, ok := d.(Lister); ok && name != "codex" && name != "opencode" { // these two list only what does not run on a server of RSAP
		fs, err := l.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, f := range fs {
			found = found || f.ID == s.ID && f.Cwd == cwd && f.Addr == s.Addr
		}
		if !found {
			t.Errorf("%s is not listed: %+v", s.ID, fs)
		}
	}
	if args, _ := d.Attach(s); len(args) < 2 || !strings.Contains(strings.Join(args, " "), s.ID) {
		t.Errorf("attach %q", args)
	}

	say("SLEEP 20 SAY never")
	busy()
	if err := d.Stop(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := d.Stop(ctx, s); err != nil {
		t.Errorf("stopping twice: %v", err)
	}
	_, err = d.Status(ctx, s)
	if own := s.PID != 0; own != errors.Is(err, ErrGone) {
		t.Errorf("status after stop: %v", err)
	}
	if err := d.Wake(ctx, s); err != nil {
		t.Fatal(err)
	}
	if !say("SAY fifth") {
		t.Error("a message after waking begins a turn")
	}
	settled("fifth")
	var all []string
	ts, _ := d.Turns(ctx, s)
	for _, x := range ts {
		all = append(all, x.Text)
	}
	if got := strings.Join(all, ","); !strings.HasPrefix(got, "first,second,") {
		t.Errorf("the conversation is gone: %s", got)
	}
}

// shortDir: a socket path has at most 104 bytes on macOS.
func shortDir(t *testing.T) string {
	d, err := os.MkdirTemp("/tmp", "rsa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	d, _ = filepath.EvalSymlinks(d)
	return d
}

// RSAP_LIVE_AGENTS="codex=/path/to/codex ..." runs the contract with real programs. The environment must point them at a
// model that understands the prompts (tests/stubmodel.py) and at a throwaway home.
func TestLive(t *testing.T) {
	for _, x := range strings.Fields(os.Getenv("RSAP_LIVE_AGENTS")) {
		name, bin, _ := strings.Cut(x, "=")
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := New(name, Host{Bin: bin, Dir: shortDir(t), Env: os.Environ()}, Secret())
			if c, ok := d.(interface{ Close(context.Context) error }); ok {
				t.Cleanup(func() { _ = c.Close(context.Background()) })
			}
			contract(t, name, d)
		})
	}
}
