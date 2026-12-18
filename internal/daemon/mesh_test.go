package daemon

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// A founder must accept a join the moment Start returns (that is when `rsap up` reports the daemon
// is up). The first live run of tests/w2_e2e.sh failed with "connection refused" because the join
// listener was started in a goroutine and `rsap mesh join` ran straight after `rsap up`.
func TestFounderAcceptsJoinImmediatelyAfterStart(t *testing.T) {
	root, err := osMkdirTemp()
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "h")
	m, err := pki.Init(home, "alpha", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveMeshConfig(filepath.Join(home, "mesh.json"), MeshConfig{Listen: "127.0.0.1:0"}); err != nil {
		t.Fatal(err)
	}
	d, err := New(Config{Machine: "alpha", Home: home, ClaudeBin: fakeBin, ClaudeHome: filepath.Join(root, "c"),
		HookAddr: "127.0.0.1:0", NoDiscover: true, MeshListen: "127.0.0.1:0",
		SpawnerConfig: func(c *spawn.Config) { c.Guard = func() error { return nil } }})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// no sleep: connect at once
	addr := d.JoinListenAddr()
	if addr == "" {
		t.Fatal("a founder must have a join listener as soon as Start returns")
	}
	tokStr, err := m.NewToken(time.Hour, 1, []string{"127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := pki.ParseToken(tokStr)
	raw, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("join port refused right after Start: %v", err)
	}
	c := tls.Client(raw, pki.JoinClientTLS(tok))
	defer c.Close()
	id, err := pki.Join(tok, "beta", pki.JoinOverConn(c))
	if err != nil || id.Machine != "beta" {
		t.Fatalf("join: %v %v", id, err)
	}
}

func osMkdirTemp() (string, error) {
	return os.MkdirTemp("", "dmn")
}

// "Ready" means ready: the moment the admin socket answers (which is what `rsap up` waits for),
// every other listener the daemon owns must already accept connections. Probe from a goroutine
// that starts the instant the admin socket is connectable, over many starts, so an ordering bug
// shows up as a refused connection and not as a flaky pass.
func TestAdminSocketAnswersOnlyAfterEveryListenerIsUp(t *testing.T) {
	for round := 0; round < 15; round++ {
		root, err := osMkdirTemp()
		if err != nil {
			t.Fatal(err)
		}
		home := filepath.Join(root, "h")
		if _, err := pki.Init(home, "alpha", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := SaveMeshConfig(filepath.Join(home, "mesh.json"), MeshConfig{Listen: "127.0.0.1:0"}); err != nil {
			t.Fatal(err)
		}
		meshAddr := freeAddr(t)
		d, err := New(Config{Machine: "alpha", Home: home, ClaudeBin: fakeBin, ClaudeHome: filepath.Join(root, "c"),
			HookAddr: "127.0.0.1:0", NoDiscover: true, MeshListen: meshAddr,
			SpawnerConfig: func(c *spawn.Config) { c.Guard = func() error { return nil } }})
		if err != nil {
			t.Fatal(err)
		}
		// The probe goroutine runs while Start writes the daemon's fields, so it must not read
		// them. It learns every address from files and from a fixed config instead: the hook port
		// file Start writes, and fixed mesh and join ports chosen up front.
		type probe struct {
			hook, join, mesh error
		}
		res := make(chan probe, 1)
		adminSock := d.cfg.AdminSocket()
		portFile := d.cfg.PortFile()
		go func() {
			// the instant the admin socket is connectable, try every other listener
			for {
				c, err := net.DialTimeout("unix", adminSock, 50*time.Millisecond)
				if err == nil {
					c.Close()
					break
				}
				time.Sleep(200 * time.Microsecond)
			}
			var p probe
			try := func(addr string) error {
				c, err := net.DialTimeout("tcp", addr, time.Second)
				if err == nil {
					c.Close()
				}
				return err
			}
			if b, err := os.ReadFile(portFile); err != nil {
				p.hook = err
			} else {
				p.hook = try("127.0.0.1:" + strings.TrimSpace(string(b)))
			}
			p.mesh = try(meshAddr)
			ja, _ := JoinAddr(meshAddr)
			p.join = try(ja)
			res <- p
		}()
		if err := d.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		select {
		case p := <-res:
			if p.hook != nil || p.join != nil || p.mesh != nil {
				d.Close()
				t.Fatalf("round %d: admin socket answered before every listener was up: hook=%v join=%v mesh=%v", round, p.hook, p.join, p.mesh)
			}
		case <-time.After(5 * time.Second):
			d.Close()
			t.Fatal("admin socket never answered")
		}
		d.Close()
		os.RemoveAll(root)
	}
}

// Mesh test ports come from a band BELOW the kernel's ephemeral range (32768-60999). Every link
// a daemon dials takes an ephemeral source port, so a port picked from that range and released
// until the daemon binds it could be handed to somebody's outgoing connection in between (seen as
// "join listener: address already in use"). Each test process starts at its own offset in the band
// (test packages run as parallel processes) and never hands the same port out twice.
var (
	portMu    sync.Mutex
	portNext  = 20000 + (os.Getpid()%2000)*5
	portGiven = map[int]bool{}
)

// freeAddr returns a 127.0.0.1 address whose port AND port+1 (the join listener uses the mesh port
// plus one) are free, outside the ephemeral range, and not given out before in this process.
func freeAddr(t *testing.T) string {
	t.Helper()
	portMu.Lock()
	defer portMu.Unlock()
	for i := 0; i < 5000; i++ {
		p := portNext
		portNext += 2
		if portNext >= 32000 {
			portNext = 20000
		}
		if portGiven[p] || portGiven[p+1] {
			continue
		}
		l1, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
		if err != nil {
			continue
		}
		l2, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p+1)))
		l1.Close()
		if err != nil {
			continue
		}
		l2.Close()
		portGiven[p], portGiven[p+1] = true, true
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(p))
	}
	t.Fatal("no free port pair")
	return ""
}
