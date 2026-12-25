package peers

import (
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// A socket that could not be made is tried again by itself: no registry event comes to wake the loop (PRD-40).
func TestFailedSocketIsRetriedWithoutAnEvent(t *testing.T) {
	goroutineCheck(t)
	reg := registry.New("a")
	p := start(t, Config{}, reg, &fakeHandler{})
	e := ent("m1", 1)
	path := filepath.Join(filepath.Dir(p.SocketFor(e)), "m1-00000001.sock")
	other, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for {
			c, err := other.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	has := func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.socks[filepath.Base(path)] != nil
	}
	reg.Put(e)
	time.Sleep(50 * time.Millisecond) // the first attempt fails; if it has not run yet, the test only proves less
	if has() {
		t.Fatal("a socket of ours while another process serves it")
	}
	other.Close()
	<-gone
	waitFor(t, retryBackoff+5*time.Second, "the socket after a failure", func() bool { return has() })
}
