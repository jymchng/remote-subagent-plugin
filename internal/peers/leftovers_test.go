package peers

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// A daemon that was killed leaves links and sockets. The next one removes those, and nothing else in the directory.
func TestLeftoversOfAKilledDaemon(t *testing.T) {
	dir := tmpDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dead := func(name string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: p, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		ln.SetUnlinkOnClose(false)
		ln.Close()
		return p
	}
	gone := []string{dead("a-0000dead.sock"), dead("@old.sock"), dead("alias:old.sock"), dead("group:old.sock"), dead("machine:old.sock"), dead("all.sock"), dead(".tmp-1-2")}
	for _, l := range []string{"@cat.sock", ".tmp-1-1"} {
		p := filepath.Join(dir, l)
		if err := os.Symlink("a-0000dead.sock", p); err != nil {
			t.Fatal(err)
		}
		gone = append(gone, p)
	}
	kept := []string{filepath.Join(dir, "@notes.sock"), filepath.Join(dir, "alias:notes.sock"), filepath.Join(dir, ".tmp-file"), filepath.Join(dir, "a-0000beef.sock")}
	for _, p := range kept {
		if err := os.WriteFile(p, []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	start(t, Config{Dir: dir}, registry.New("a"), &fakeHandler{})
	for _, p := range gone {
		if filepath.Base(p) == "all.sock" {
			continue // the new daemon has one, and it must have replaced the dead one to start
		}
		if exists(p) {
			t.Errorf("%s is left", filepath.Base(p))
		}
	}
	for _, p := range kept {
		if b, err := os.ReadFile(p); err != nil || string(b) != "mine" {
			t.Errorf("a file that is no socket was touched: %v", err)
		}
	}
}

func TestStartWhereNoSocketCanBe(t *testing.T) {
	base := filepath.Dir(tmpDir(t))
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(Config{Dir: filepath.Join(file, "p"), Machine: "a"}, registry.New("a"), &fakeHandler{})
	if err := p.Start(context.Background()); err == nil {
		t.Error("the directory is under a file: started")
	}
	p.Close()

	// one socket that cannot be made does not stop the daemon: it says why, and tries again later
	reg := registry.New("a")
	e := ent("a", 7)
	if err := reg.Put(e); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var log strings.Builder
	q := start(t, Config{Dir: filepath.Join(base, strings.Repeat("d", 120)), Logf: func(f string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(&log, f+"\n", a...)
	}}, reg, &fakeHandler{})
	if q.Ensure(e) {
		t.Error("a socket that is not there is promised")
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(log.String(), "socket path too long") {
		t.Errorf("log: %q", log.String())
	}
}
