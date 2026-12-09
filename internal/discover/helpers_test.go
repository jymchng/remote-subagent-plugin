//go:build linux

package discover

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// fakeClock is the scanner's injectable clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Unix(1_800_000_000, 0)} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) Advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// logBuf captures slog output.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logBuf) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }
func (l *logBuf) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// env is a fake ClaudeHome plus a scanner wired to a registry and a fake clock. The home
// is under /tmp so unix socket paths stay below the 108-byte limit.
type env struct {
	t     testing.TB
	home  string
	dir   string // <home>/sessions
	reg   *registry.Registry
	clock *fakeClock
	log   *logBuf
	sc    *Scanner
}

func newEnv(t *testing.T, mut ...func(*Config)) *env {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "rsd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	return newEnvAt(t, home, mut...)
}

func newEnvAt(t testing.TB, home string, mut ...func(*Config)) *env {
	t.Helper()
	var err error
	e := &env{t: t, home: home, dir: filepath.Join(home, "sessions"), reg: registry.New("m1"), clock: newClock(), log: &logBuf{}}
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Registry: e.reg, ClaudeHome: home, Now: e.clock.Now, Logger: e.log.logger(),
		ProbeEvery: -1, // probe on every scan, so tests see socket changes at once
		IsClaude:   func(int) bool { return true }}
	for _, m := range mut {
		m(&cfg)
	}
	e.sc, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) scan() {
	e.t.Helper()
	if err := e.sc.ScanOnce(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

// sess describes one <pid>.json.
type sess struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	StartedAt int64  `json:"startedAt"`
	ProcStart string `json:"procStart"`
	Kind      string `json:"kind"`
	Socket    string `json:"messagingSocketPath"`
	Name      string `json:"name,omitempty"`
	Status    string `json:"status"`
	Version   string `json:"version"`
	Extra     string `json:"somethingNew"` // an unknown field must be ignored
}

func (e *env) write(s sess) {
	e.t.Helper()
	b, _ := json.Marshal(s)
	if err := os.WriteFile(filepath.Join(e.dir, strconv.Itoa(s.PID)+".json"), b, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) remove(pid int) { os.Remove(filepath.Join(e.dir, strconv.Itoa(pid)+".json")) }

// ticksOf reads the real field 22 of /proc/<pid>/stat.
func ticksOf(t testing.TB, pid int) string {
	t.Helper()
	n, err := procStartTicks("/proc", pid)
	if err != nil {
		t.Fatal(err)
	}
	return strconv.FormatUint(n, 10)
}

// startProc runs a real child process (sleep) so there is a second live pid.
func startProc(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "120")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start sleep: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd.Process.Pid
}

// deadPID returns a pid that existed a moment ago and is gone now.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Skipf("cannot run true: %v", err)
	}
	return cmd.ProcessState.Pid()
}

// listener is a UDS server that accepts and drops connections, counting bytes received.
type listener struct {
	l     net.Listener
	mu    sync.Mutex
	conns int
	bytes int
}

func (e *env) listen(name string) (*listener, string) {
	e.t.Helper()
	return listenNamed(e.t, e.home, name)
}

func listenNamed(t testing.TB, home, name string) (*listener, string) {
	t.Helper()
	path := filepath.Join(home, name+".sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ls := &listener{l: l}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				n, _ := c.Read(make([]byte, 1024)) // returns 0 at EOF
				ls.mu.Lock()
				ls.conns++
				ls.bytes += n
				ls.mu.Unlock()
				c.Close()
			}()
		}
	}()
	t.Cleanup(func() { l.Close() })
	return ls, path
}

func (l *listener) stats() (conns, bytes int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.conns, l.bytes
}
func (l *listener) close() { l.l.Close() }

// refusingSocket creates a socket file nobody listens on (a crashed session's leftover).
func (e *env) refusingSocket(name string) string {
	e.t.Helper()
	path := filepath.Join(e.home, name+".sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		e.t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	if _, err := os.Stat(path); err != nil {
		e.t.Fatal("socket file should remain after close")
	}
	return path
}

func (e *env) get(id string) (*entity.Entity, bool) { return e.reg.Get(entity.ID(id)) }

func uuid(prefix string) string { return fmt.Sprintf("%s-0000-4000-8000-000000000001", prefix) }
