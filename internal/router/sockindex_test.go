package router

import (
	"path/filepath"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// The socket-path index follows the registry: a session registered after the index was built
// is found, a path no session has is not (it becomes an ext sender), and the path cache never
// answers for a socket that changed hands.
func TestSenderIndexFollowsRegistry(t *testing.T) {
	e := newEnv(t, nil)
	a := e.add(t, "aaaaaaaa", nil)
	if got, code, _ := e.r.senderFor("uds:" + a.Socket); code != "" || got.ID != a.ID {
		t.Fatalf("a: %v %v", got.ID, code)
	}
	c := e.add(t, "cccccccc", nil) // new snapshot after the index was built
	if got, code, _ := e.r.senderFor("uds:" + c.Socket); code != "" || got.ID != c.ID {
		t.Fatalf("c after rebuild: %v %v", got.ID, code)
	}
	unknown := filepath.Join(e.dir, "nobody.sock")
	got, code, _ := e.r.senderFor("uds:" + unknown)
	if code != "" || got.Role != entity.RoleExt {
		t.Fatalf("unknown path: %+v %v, want an ext sender", got, code)
	}
	// a's socket moves to a new session d: the cached path must not keep answering a.
	if err := e.reg.Remove(a.ID); err != nil {
		t.Fatal(err)
	}
	d := e.add(t, "dddddddd", func(en *entity.Entity) { en.Socket = a.Socket })
	if got, code, _ := e.r.senderFor("uds:" + a.Socket); code != "" || got.ID != d.ID {
		t.Fatalf("moved socket: got %v %v, want %v", got.ID, code, d.ID)
	}
}
