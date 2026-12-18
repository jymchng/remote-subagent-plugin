package peers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// P22-R1: the destination of a line is the socket it was written to, never something the writer
// says. A line that names another entity, an alias or a broadcast in its content still goes to the
// socket's own entity, and the handler receives the line bytes unchanged (the router rewrites from).
func TestSecurityDestinationComesFromTheSocketNotTheLine(t *testing.T) {
	reg := registry.New("a")
	h := &fakeHandler{}
	p := start(t, Config{}, reg, h)
	target, other := ent("m1", 0xaaaaaaaa), ent("m1", 0xbbbbbbbb)
	target.Alias = "carol"
	reg.Put(target)
	reg.Put(other)
	path := p.SocketFor(target)
	waitFor(t, time.Second, "socket", func() bool { return exists(path) })
	spoof := `{"msgV":1,"type":"user","to":"m1/bbbbbbbb","dest":"@all","from":"uds:` + p.SocketFor(other) + `"}`
	roundTrip(t, path, spoof)
	got := h.got()
	if len(got) != 1 || got[0].dest != "m1/aaaaaaaa" || got[0].line != spoof {
		t.Fatalf("calls %+v", got)
	}
	// the alias name is a link to the entity's socket: same destination, whatever the line says
	alias := filepath.Join(filepath.Dir(path), "@carol.sock")
	waitFor(t, time.Second, "alias socket", func() bool { return exists(alias) })
	roundTrip(t, alias, spoof)
	if got := h.got(); len(got) != 2 || got[1].dest != "m1/aaaaaaaa" {
		t.Fatalf("calls %+v", got)
	}
}

// Every file the peers package creates stays inside its directory and is not reachable by other
// users: the directory is 0700 and each socket 0600 (trust boundary 2 of PRD-22).
func TestSecuritySocketsArePrivateAndInsideTheDirectory(t *testing.T) {
	reg := registry.New("a")
	p := start(t, Config{MirrorLocal: true}, reg, &fakeHandler{})
	for i := 0; i < 5; i++ {
		e := ent("m1", 0xcafe0000+i)
		e.Alias = "s" + string(rune('a'+i))
		reg.Put(e)
	}
	dir := filepath.Dir(p.SocketFor(ent("m1", 1)))
	waitFor(t, 2*time.Second, "sockets", func() bool { return exists(filepath.Join(dir, "@se.sock")) })
	st, err := os.Stat(dir)
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("peers dir %v %v", st, err)
	}
	ents, _ := os.ReadDir(dir)
	for _, de := range ents {
		fp := filepath.Join(dir, de.Name())
		fi, err := os.Lstat(fp)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			tgt, _ := os.Readlink(fp)
			if strings.ContainsAny(tgt, "/\\") {
				t.Fatalf("%s links outside the directory: %q", de.Name(), tgt)
			}
			continue
		}
		if fi.Mode()&os.ModeSocket != 0 && fi.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s has mode %04o", de.Name(), fi.Mode().Perm())
		}
	}
}
