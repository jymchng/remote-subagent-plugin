package peers

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

type call struct {
	dest string
	line string
}

type fakeHandler struct {
	mu    sync.Mutex
	calls []call
}

func (f *fakeHandler) Handle(_ context.Context, dest string, line []byte) []byte {
	f.mu.Lock()
	f.calls = append(f.calls, call{dest, string(line)})
	f.mu.Unlock()
	return []byte(`{"ok":true,"dest":"` + dest + `"}`)
}

func (f *fakeHandler) got() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...)
}

func tmpDir(t testing.TB) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "pr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return filepath.Join(d, "p")
}

func ent(machine string, n int) entity.Entity {
	id, err := entity.MakeID(machine, fmt.Sprintf("%08x", n))
	if err != nil {
		panic(err)
	}
	return entity.Entity{ID: id, Machine: machine, Role: entity.RoleBG, Status: entity.StatusIdle}
}

func waitFor(t testing.TB, d time.Duration, what string, cond func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for time.Since(start) < d {
		if cond() {
			return time.Since(start)
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", d, what)
	return 0
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// baseline records the goroutine count and returns a check that it comes back.
// It runs as a t.Cleanup registered first, so it runs after every later cleanup (LIFO),
// including the Close registered by start.
func goroutineCheck(t testing.TB) {
	t.Helper()
	runtime.GC()
	base := runtime.NumGoroutine()
	t.Cleanup(func() {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			n := runtime.NumGoroutine()
			if n <= base {
				return
			}
			if time.Now().After(deadline) {
				buf := make([]byte, 1<<16)
				buf = buf[:runtime.Stack(buf, true)]
				t.Fatalf("goroutines: %d > baseline %d\n%s", n, base, buf)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

func start(t *testing.T, cfg Config, reg *registry.Registry, h Handler) *Peers {
	t.Helper()
	if cfg.Dir == "" {
		cfg.Dir = tmpDir(t)
	}
	if cfg.Machine == "" {
		cfg.Machine = "a"
	}
	cfg.NoRaiseNoFile = false
	p := New(cfg, reg, h)
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func roundTrip(t testing.TB, path, line string) string {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write([]byte(line + "\n")); err != nil {
		t.Fatal(err)
	}
	s, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(s)
}

func TestEntitySocketAppearsAndRoutes(t *testing.T) {
	goroutineCheck(t)
	reg := registry.New("a")
	h := &fakeHandler{}
	p := start(t, Config{}, reg, h)

	e := ent("m1", 0xaaaaaaaa)
	reg.Put(e)
	path := p.SocketFor(e)
	if filepath.Base(path) != "m1-aaaaaaaa.sock" {
		t.Fatalf("SocketFor = %s", path)
	}
	took := waitFor(t, 500*time.Millisecond, "socket", func() bool { return exists(path) })
	t.Logf("socket appeared after %v", took)

	reply := roundTrip(t, path, `{"msgV":1,"type":"user"}`)
	if reply != `{"ok":true,"dest":"m1/aaaaaaaa"}` {
		t.Fatalf("reply %q", reply)
	}
	if got := h.got(); len(got) != 1 || got[0].dest != "m1/aaaaaaaa" || got[0].line != `{"msgV":1,"type":"user"}` {
		t.Fatalf("calls %+v", got)
	}
	p.Close()
}

func TestPermissions(t *testing.T) {
	reg := registry.New("a")
	e := ent("m1", 1)
	e.Alias = "bob"
	reg.Put(e)
	p := start(t, Config{}, reg, &fakeHandler{})
	di, err := os.Stat(p.cfg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", di.Mode().Perm())
	}
	for _, n := range []string{"m1-00000001.sock", "@rsap.sock", "@all.sock", "@machine:m1.sock"} {
		fi, err := os.Lstat(filepath.Join(p.cfg.Dir, n))
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		if fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v", n, fi.Mode())
		}
	}
	fi, err := os.Lstat(filepath.Join(p.cfg.Dir, "@bob.sock"))
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("alias not a symlink: %v %v", fi, err)
	}
}

func TestPermissionsTightenedOnExistingDir(t *testing.T) {
	dir := tmpDir(t)
	os.MkdirAll(dir, 0o755)
	os.Chmod(dir, 0o755)
	start(t, Config{Dir: dir}, registry.New("a"), &fakeHandler{})
	fi, _ := os.Stat(dir)
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", fi.Mode().Perm())
	}
}

func TestWellKnownAndMachineSockets(t *testing.T) {
	reg := registry.New("a")
	h := &fakeHandler{}
	p := start(t, Config{}, reg, h)
	reg.Put(ent("m1", 1))
	reg.Put(ent("m2", 2))
	reg.Put(ent("m2", 3))
	for _, tc := range []struct{ file, dest string }{
		{"@rsap.sock", "@rsap"},
		{"@all.sock", "@all"},
		{"@machine:m1.sock", "@machine:m1"},
		{"@machine:m2.sock", "@machine:m2"},
		{"rsap.sock", "@rsap"},
		{"all.sock", "@all"},
		{"machine:m1.sock", "@machine:m1"},
		{"machine:m2.sock", "@machine:m2"},
	} {
		path := filepath.Join(p.cfg.Dir, tc.file)
		waitFor(t, 500*time.Millisecond, tc.file, func() bool { return exists(path) })
		if r := roundTrip(t, path, "{}"); r != `{"ok":true,"dest":"`+tc.dest+`"}` {
			t.Errorf("%s: %s", tc.file, r)
		}
	}
	// A machine socket disappears with its last entity; @rsap and @all stay.
	reg.Remove(ent("m1", 1).ID)
	waitFor(t, 2*time.Second, "machine socket gone", func() bool {
		return !exists(filepath.Join(p.cfg.Dir, "@machine:m1.sock")) && !exists(filepath.Join(p.cfg.Dir, "machine:m1.sock"))
	})
	reg.Remove(ent("m2", 2).ID)
	time.Sleep(600 * time.Millisecond)
	if !exists(filepath.Join(p.cfg.Dir, "@machine:m2.sock")) {
		t.Fatal("machine socket removed while an entity is left")
	}
	if !exists(filepath.Join(p.cfg.Dir, "@all.sock")) || !exists(filepath.Join(p.cfg.Dir, "@rsap.sock")) {
		t.Fatal("well-known socket removed")
	}
}

func TestMirrorLocalAndExt(t *testing.T) {
	reg := registry.New("a")
	local := ent("a", 1)
	remote := ent("m1", 2)
	ext := ent("m1", 3)
	ext.Role = entity.RoleExt
	reg.Put(local)
	reg.Put(remote)
	reg.Put(ext)

	p := start(t, Config{}, reg, &fakeHandler{})
	if exists(p.SocketFor(local)) || !exists(p.SocketFor(remote)) || exists(p.SocketFor(ext)) {
		t.Fatalf("default: local=%v remote=%v ext=%v", exists(p.SocketFor(local)), exists(p.SocketFor(remote)), exists(p.SocketFor(ext)))
	}
	p.Close()

	p = start(t, Config{MirrorLocal: true, MirrorExt: true}, reg, &fakeHandler{})
	for _, e := range []entity.Entity{local, remote, ext} {
		if !exists(p.SocketFor(e)) {
			t.Fatalf("missing %s", p.SocketFor(e))
		}
	}
}

func TestAliasFollows(t *testing.T) {
	reg := registry.New("a")
	h := &fakeHandler{}
	p := start(t, Config{}, reg, h)
	link := filepath.Join(p.cfg.Dir, "@builder.sock")
	e1, e2 := ent("m1", 1), ent("m1", 2)

	e1.Alias = "builder"
	reg.Put(e1)
	reg.Put(e2)
	waitFor(t, 500*time.Millisecond, "alias link", func() bool { return exists(link) })
	if tgt, _ := os.Readlink(link); tgt != "m1-00000001.sock" {
		t.Fatalf("target %q", tgt)
	}
	if r := roundTrip(t, link, "{}"); r != `{"ok":true,"dest":"m1/00000001"}` {
		t.Fatalf("reply via alias %s", r)
	}

	// Alias moves to another entity.
	reg.Update(e1.ID, func(e *entity.Entity) { e.Alias = "" })
	e2.Alias = "builder"
	if err := reg.Put(e2); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "alias moved", func() bool {
		tgt, err := os.Readlink(link)
		return err == nil && tgt == "m1-00000002.sock"
	})
	if r := roundTrip(t, link, "{}"); r != `{"ok":true,"dest":"m1/00000002"}` {
		t.Fatalf("reply via moved alias %s", r)
	}

	// Renamed.
	reg.Update(e2.ID, func(e *entity.Entity) { e.Alias = "other" })
	waitFor(t, 2*time.Second, "alias renamed", func() bool {
		return !exists(link) && exists(filepath.Join(p.cfg.Dir, "@other.sock"))
	})

	// Removed with the entity.
	reg.Remove(e2.ID)
	waitFor(t, 2*time.Second, "alias gone", func() bool { return !exists(filepath.Join(p.cfg.Dir, "@other.sock")) })
}

func TestAliasSwapIsAtomic(t *testing.T) {
	dir := tmpDir(t)
	p := New(Config{Dir: dir, Machine: "a"}, registry.New("a"), &fakeHandler{})
	os.MkdirAll(dir, 0o700)
	if err := p.makeLink("@x.sock", "m1-00000001.sock"); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			p.makeLink("@x.sock", fmt.Sprintf("m1-%08x.sock", i%2+1))
		}
	}()
	for i := 0; i < 20000; i++ {
		if _, err := os.Readlink(filepath.Join(dir, "@x.sock")); err != nil {
			close(stop)
			t.Fatalf("link vanished during swap: %v", err)
		}
	}
	close(stop)
	wg.Wait()
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("temp link left behind: %s", e.Name())
		}
	}
}

func TestRemovalWithin2s(t *testing.T) {
	reg := registry.New("a")
	p := start(t, Config{}, reg, &fakeHandler{})
	e := ent("m1", 7)
	e.Alias = "gone"
	reg.Put(e)
	path := p.SocketFor(e)
	link := filepath.Join(p.cfg.Dir, "@gone.sock")
	waitFor(t, 500*time.Millisecond, "socket+link", func() bool { return exists(path) && exists(link) })
	reg.Remove(e.ID)
	took := waitFor(t, 2*time.Second, "removal", func() bool { return !exists(path) && !exists(link) })
	t.Logf("removed after %v", took)
	if _, err := net.Dial("unix", path); err == nil {
		t.Fatal("dial to removed socket succeeded")
	}
}

func TestMultipleLinesPerConnection(t *testing.T) {
	reg := registry.New("a")
	h := &fakeHandler{}
	p := start(t, Config{}, reg, h)
	e := ent("m1", 1)
	reg.Put(e)
	waitFor(t, 500*time.Millisecond, "socket", func() bool { return exists(p.SocketFor(e)) })

	c, err := net.Dial("unix", p.SocketFor(e))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	// Three lines in one write, then a fourth later on the same connection.
	c.Write([]byte("{\"n\":1}\n{\"n\":2}\r\n\n{\"n\":3}\n"))
	br := bufio.NewReader(c)
	for i := 0; i < 3; i++ {
		if s, err := br.ReadString('\n'); err != nil || !strings.Contains(s, `"ok":true`) {
			t.Fatalf("reply %d: %q %v", i, s, err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	c.Write([]byte("{\"n\":4}\n"))
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	got := h.got()
	if len(got) != 4 {
		t.Fatalf("calls: %+v", got)
	}
	for i, g := range got {
		if want := fmt.Sprintf(`{"n":%d}`, i+1); g.line != want {
			t.Errorf("call %d = %q want %q", i, g.line, want)
		}
	}
}

func TestLineWithoutTrailingNewlineAtEOF(t *testing.T) {
	reg := registry.New("a")
	h := &fakeHandler{}
	p := start(t, Config{}, reg, h)
	e := ent("m1", 1)
	reg.Put(e)
	waitFor(t, 500*time.Millisecond, "socket", func() bool { return exists(p.SocketFor(e)) })
	c, _ := net.Dial("unix", p.SocketFor(e))
	defer c.Close()
	c.Write([]byte(`{"x":1}`))
	c.(*net.UnixConn).CloseWrite()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if s, err := bufio.NewReader(c).ReadString('\n'); err != nil || !strings.Contains(s, "ok") {
		t.Fatalf("%q %v", s, err)
	}
}

func TestOversizeLine(t *testing.T) {
	goroutineCheck(t)
	reg := registry.New("a")
	h := &fakeHandler{}
	p := start(t, Config{MaxLine: 1024}, reg, h)
	e := ent("m1", 1)
	reg.Put(e)
	waitFor(t, 500*time.Millisecond, "socket", func() bool { return exists(p.SocketFor(e)) })

	c, err := net.Dial("unix", p.SocketFor(e))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	c.Write([]byte("{\"ok\":1}\n"))
	br := bufio.NewReader(c)
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	go c.Write([]byte(strings.Repeat("x", 5000) + "\n"))
	// the connection is closed without a line written back (S-15)
	if s, err := br.ReadString('\n'); err == nil || s != "" {
		t.Fatalf("after an oversize line: read %q, err %v; want the connection closed with nothing written", s, err)
	}
	if n := len(h.got()); n != 1 {
		t.Fatalf("handler called %d times", n)
	}
	// Exactly at the limit is fine; the daemon is still serving.
	if r := roundTrip(t, p.SocketFor(e), strings.Repeat("y", 1024)); !strings.Contains(r, "ok") {
		t.Fatalf("exact-limit line: %q", r)
	}
	p.Close()
}

type panicHandler struct{}

func (panicHandler) Handle(context.Context, string, []byte) []byte { panic("boom") }

func TestHandlerPanicIsAnErrorLine(t *testing.T) {
	reg := registry.New("a")
	p := start(t, Config{}, reg, panicHandler{})
	e := ent("m1", 1)
	reg.Put(e)
	waitFor(t, 500*time.Millisecond, "socket", func() bool { return exists(p.SocketFor(e)) })
	if r := roundTrip(t, p.SocketFor(e), "{}"); !strings.Contains(r, `"internal"`) {
		t.Fatalf("%q", r)
	}
	if r := roundTrip(t, p.SocketFor(e), "{}"); !strings.Contains(r, `"internal"`) {
		t.Fatalf("second: %q", r)
	}
}

func TestStaleSocketReplaced(t *testing.T) {
	dir := tmpDir(t)
	os.MkdirAll(dir, 0o700)
	stale := filepath.Join(dir, "m1-00000001.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: stale, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false) // simulate a crash: the file stays behind
	ln.Close()
	if !exists(stale) {
		t.Fatal("setup: no stale file")
	}
	os.Symlink("nowhere", filepath.Join(dir, "@old.sock")) // stale alias link

	reg := registry.New("a")
	e := ent("m1", 1)
	reg.Put(e)
	h := &fakeHandler{}
	start(t, Config{Dir: dir}, reg, h)
	if r := roundTrip(t, stale, "{}"); !strings.Contains(r, "ok") {
		t.Fatalf("%q", r)
	}
	if exists(filepath.Join(dir, "@old.sock")) {
		t.Fatal("stale alias link survived")
	}
}

func TestLiveSocketOfAnotherProcessIsAnError(t *testing.T) {
	dir := tmpDir(t)
	os.MkdirAll(dir, 0o700)
	path := filepath.Join(dir, "m1-00000001.sock")
	other, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	go func() {
		for {
			c, err := other.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	reg := registry.New("a")
	reg.Put(ent("m1", 1))
	goroutineCheck(t)
	p := New(Config{Dir: dir, Machine: "a"}, reg, &fakeHandler{})
	err = p.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), ErrSocketInUse.Error()) {
		t.Fatalf("Start err = %v", err)
	}
	p.Close()
	if !exists(path) {
		t.Fatal("the other process's socket was removed")
	}
}

func TestNonSocketFileIsNotClobbered(t *testing.T) {
	dir := tmpDir(t)
	os.MkdirAll(dir, 0o700)
	path := filepath.Join(dir, "m1-00000001.sock")
	os.WriteFile(path, []byte("precious"), 0o600)
	reg := registry.New("a")
	reg.Put(ent("m1", 1))
	p := New(Config{Dir: dir, Machine: "a"}, reg, &fakeHandler{})
	if err := p.Start(context.Background()); err == nil {
		t.Log("start did not fail (non-fatal), checking contents only")
	}
	p.Close()
	if b, _ := os.ReadFile(path); string(b) != "precious" {
		t.Fatalf("file clobbered: %q", b)
	}
}

func TestCloseRemovesOnlyOwnFiles(t *testing.T) {
	dir := tmpDir(t)
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("k"), 0o600)
	os.Symlink("keep.txt", filepath.Join(dir, "@foreign.txt"))
	goroutineCheck(t)
	reg := registry.New("a")
	e := ent("m1", 1)
	e.Alias = "x"
	reg.Put(e)
	p := New(Config{Dir: dir, Machine: "a"}, reg, &fakeHandler{})
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	c, _ := net.Dial("unix", p.SocketFor(e)) // an open connection at Close time
	p.Close()
	p.Close() // idempotent
	if c != nil {
		c.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Fatal("connection still open after Close")
		}
		c.Close()
	}
	ents, _ := os.ReadDir(dir)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "@foreign.txt,keep.txt" {
		t.Fatalf("left in dir: %v", names)
	}
}

func TestContextCancelStops(t *testing.T) {
	goroutineCheck(t)
	dir := tmpDir(t)
	reg := registry.New("a")
	reg.Put(ent("m1", 1))
	ctx, cancel := context.WithCancel(context.Background())
	p := New(Config{Dir: dir, Machine: "a"}, reg, &fakeHandler{})
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	waitFor(t, 2*time.Second, "sockets removed", func() bool { return !exists(p.SocketFor(ent("m1", 1))) })
	p.Close()
}

func TestStartTwice(t *testing.T) {
	p := start(t, Config{}, registry.New("a"), &fakeHandler{})
	if err := p.Start(context.Background()); err == nil {
		t.Fatal("second Start succeeded")
	}
}

func TestThousandEntitiesCreatedAndRemoved(t *testing.T) {
	goroutineCheck(t)
	reg := registry.New("a")
	p := start(t, Config{}, reg, &fakeHandler{})
	const n = 1000
	ents := make([]entity.Entity, n)
	t0 := time.Now()
	for i := range ents {
		ents[i] = ent("m1", i+1)
		ents[i].Alias = fmt.Sprintf("s%d", i)
		if err := reg.Put(ents[i]); err != nil {
			t.Fatal(err)
		}
	}
	created := waitFor(t, 20*time.Second, "1000 sockets", func() bool {
		return exists(p.SocketFor(ents[n-1])) && exists(filepath.Join(p.cfg.Dir, "@s999.sock")) && exists(p.SocketFor(ents[0]))
	})
	// Confirm all of them, not only the last.
	for i, e := range ents {
		if !exists(p.SocketFor(e)) {
			t.Fatalf("socket %d missing", i)
		}
	}
	t.Logf("1000 entities Put + 1000 sockets and alias links live after %v (puts alone: %v)", time.Since(t0), time.Since(t0)-created)

	t1 := time.Now()
	for _, e := range ents {
		reg.Remove(e.ID)
	}
	waitFor(t, 2*time.Second, "all removed", func() bool {
		ents, _ := os.ReadDir(p.cfg.Dir)
		return len(ents) == 4 // @rsap and @all, with and without the @
	})
	t.Logf("1000 removed after %v", time.Since(t1))
}

func TestWatcherOverflowResyncs(t *testing.T) {
	goroutineCheck(t)
	reg := registry.New("a")
	gate := make(chan struct{})
	var once sync.Once
	cfg := Config{Dir: tmpDir(t), Machine: "a"}
	p := New(cfg, reg, &fakeHandler{})
	blocked := make(chan struct{})
	p.beforeSync = func() { once.Do(func() { close(blocked); <-gate }) }
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	reg.Put(ent("m1", 1)) // wakes the loop, which then blocks in beforeSync
	<-blocked
	// registry.Watch buffers 256 events; flood well past that while the loop is stuck.
	const n = 700
	for i := 2; i <= n; i++ {
		reg.Put(ent("m1", i))
	}
	for i := 2; i <= 100; i++ {
		reg.Remove(ent("m1", i).ID) // removals after the overflow must also be honoured
	}
	close(gate)
	waitFor(t, 10*time.Second, "resync", func() bool {
		for i := 2; i <= n; i++ {
			if exists(p.SocketFor(ent("m1", i))) != (i > 100) {
				return false
			}
		}
		return true
	})
	for i := 101; i <= n; i++ {
		if !exists(p.SocketFor(ent("m1", i))) {
			t.Fatalf("entity %d has no socket after overflow", i)
		}
	}
	for i := 2; i <= 100; i++ {
		if exists(p.SocketFor(ent("m1", i))) {
			t.Fatalf("entity %d still has a socket", i)
		}
	}
}

func TestInvalidEntitiesGetNoSocket(t *testing.T) {
	reg := registry.New("a")
	p := start(t, Config{}, reg, &fakeHandler{})
	bad := entity.Entity{ID: entity.ID("m1/../../etc"), Machine: "m1", Alias: "../x"}
	reg.Put(bad)
	bad2 := ent("m1", 5)
	bad2.Alias = "../../evil" // invalid alias: the socket exists, the link does not
	reg.Put(bad2)
	waitFor(t, time.Second, "socket", func() bool { return exists(p.SocketFor(bad2)) })
	if p.SocketFor(bad) != "" {
		t.Fatal("SocketFor returned a path for an invalid ID")
	}
	ents, _ := os.ReadDir(filepath.Dir(p.cfg.Dir))
	if len(ents) != 1 {
		t.Fatalf("something was created outside Dir: %v", ents)
	}
	ents, _ = os.ReadDir(p.cfg.Dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), "evil") || strings.Contains(e.Name(), "..") {
			t.Fatalf("unexpected %s", e.Name())
		}
	}
}

func TestLatency(t *testing.T) {
	reg := registry.New("a")
	p := start(t, Config{}, reg, &fakeHandler{})
	e := ent("m1", 1)
	reg.Put(e)
	waitFor(t, 500*time.Millisecond, "socket", func() bool { return exists(p.SocketFor(e)) })
	const n = 2000
	d := make([]time.Duration, n)
	for i := range d {
		t0 := time.Now()
		roundTrip(t, p.SocketFor(e), `{"msgV":1}`)
		d[i] = time.Since(t0)
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	t.Logf("dial+write+read over %d runs: p50=%v p99=%v max=%v", n, d[n/2], d[n*99/100], d[n-1])
}

func TestCreate1000Timing(t *testing.T) {
	reg := registry.New("a")
	for i := 1; i <= 1000; i++ {
		reg.Put(ent("m1", i))
	}
	dir := tmpDir(t)
	p := New(Config{Dir: dir, Machine: "a"}, reg, &fakeHandler{})
	t0 := time.Now()
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Logf("Start with 1000 entities (initial sync, 16 workers): %v", time.Since(t0))
	t1 := time.Now()
	p.Close()
	t.Logf("Close with 1000 sockets: %v", time.Since(t1))
}

// The handler's line may point into the connection's read buffer: a line longer than the
// buffer (4096) and a burst of lines on one connection must each arrive intact.
func TestLinesIntactAcrossBufferReuse(t *testing.T) {
	reg := registry.New("a")
	h := &fakeHandler{}
	p := start(t, Config{}, reg, h)
	e := ent("m1", 1)
	reg.Put(e)
	waitFor(t, 500*time.Millisecond, "socket", func() bool { return exists(p.SocketFor(e)) })
	c, err := net.Dial("unix", p.SocketFor(e))
	if err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, c) // the fake handler replies to every line; nobody may stall on that
	var want []string
	var out strings.Builder
	for i := 0; i < 300; i++ {
		l := fmt.Sprintf(`{"i":%d,"pad":"%s"}`, i, strings.Repeat("x", (i*37)%9000))
		want = append(want, l)
		out.WriteString(l + "\n")
	}
	if _, err := c.Write([]byte(out.String())); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	waitFor(t, 3*time.Second, "all lines", func() bool { return len(h.got()) == len(want) })
	for i, g := range h.got() {
		if g.line != want[i] {
			t.Fatalf("line %d corrupted (%d vs %d bytes)", i, len(g.line), len(want[i]))
		}
	}
}

// A spawn reply names the entity's peer socket. Ensure must have created it by the time it
// returns, not leave it to the watch loop (which is how TestW1EndToEnd once saw "no such file").
func TestEnsureCreatesTheSocketBeforeReturning(t *testing.T) {
	reg := registry.New("a")
	p := start(t, Config{}, reg, &fakeHandler{})
	for i := 0; i < 50; i++ {
		e := ent("m1", 0xbb000000+i)
		if err := reg.Put(e); err != nil {
			t.Fatal(err)
		}
		if !p.Ensure(e) {
			t.Fatalf("Ensure(%d) = false", i)
		}
		if !exists(p.SocketFor(e)) {
			t.Fatalf("socket %d missing right after Ensure", i)
		}
	}
	if p.Ensure(ent("m1", 0xdeadbeef)) { // never registered
		t.Fatal("Ensure reported a socket for an unregistered entity")
	}
}

// A group's socket (PRD-30) is there as long as a machine says something about the group, and its record gets none.
func TestGroupSocket(t *testing.T) {
	reg := registry.New("m1")
	p := start(t, Config{}, reg, &fakeHandler{})
	reg.Put(ent("m1", 1))
	if err := reg.GroupAdd("review", string(ent("m1", 1).ID)); err != nil {
		t.Fatal(err)
	}
	path := p.GroupSocket("review")
	waitFor(t, 2*time.Second, "group socket", func() bool { return exists(path) })
	if r := roundTrip(t, path, "{}"); r != `{"ok":true,"dest":"@group:review"}` {
		t.Error(r)
	}
	for _, e := range reg.Snapshot().All() {
		if registry.GroupName(e) != "" && exists(p.SocketFor(*e)) {
			t.Error("the record of the group has a socket")
		}
	}
	if err := reg.GroupWithdraw("review", string(ent("m1", 1).ID)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "group socket gone", func() bool { return !exists(path) })
}

// sendable is what SendMessage of Claude Code 2.1.358 asks of an address: no "@", and a socket that is no symlink.
func sendable(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil || strings.Contains(path, "@") || fi.Mode()&os.ModeSocket == 0 {
		t.Errorf("SendMessage refuses %s: %v %v", path, fi, err)
	}
}

func TestNamesForSendMessage(t *testing.T) {
	for _, noHard := range []bool{false, true} {
		t.Run(fmt.Sprintf("noHard=%v", noHard), func(t *testing.T) {
			goroutineCheck(t)
			reg := registry.New("m1")
			p := start(t, Config{}, reg, &fakeHandler{})
			if p.noHard {
				t.Fatal("no hard links here")
			}
			if noHard { // as on a file system without them
				p.syncMu.Lock()
				p.noHard = true
				p.syncMu.Unlock()
			}
			a, b := ent("m1", 1), ent("m1", 2)
			a.Alias, b.Alias = "bob", "eve"
			reg.Put(a)
			reg.Put(b)
			if err := reg.GroupAdd("g", string(a.ID)); err != nil {
				t.Fatal(err)
			}
			if !p.Ensure(a) {
				t.Fatal("not there")
			}
			// Right after Ensure: a reply names them now.
			for path, dest := range map[string]string{p.AliasSocket("bob"): string(a.ID), p.AliasSocket("eve"): string(b.ID), p.GroupSocket("g"): "@group:g",
				filepath.Join(p.cfg.Dir, "machine:m1.sock"): "@machine:m1", filepath.Join(p.cfg.Dir, "all.sock"): "@all", filepath.Join(p.cfg.Dir, "rsap.sock"): "@rsap"} {
				sendable(t, path)
				if r := roundTrip(t, path, "{}"); r != `{"ok":true,"dest":"`+dest+`"}` {
					t.Errorf("%s: %s", path, r)
				}
				if d := Destination(filepath.Base(path)); d != dest && d != "@bob" && d != "@eve" {
					t.Errorf("Destination(%s) = %s", path, d)
				}
			}
			if n := len(p.socks); !noHard && n != 6 { // two sessions, @rsap, @all, a machine, a group
				t.Errorf("%d listeners", n)
			}

			// the alias goes to another session, and then away
			_ = reg.Update(a.ID, func(e *entity.Entity) { e.Alias = "" })
			_ = reg.Update(b.ID, func(e *entity.Entity) { e.Alias = "bob" })
			p.Ensure(b)
			if r := roundTrip(t, p.AliasSocket("bob"), "{}"); r != `{"ok":true,"dest":"`+string(b.ID)+`"}` {
				t.Error(r)
			}
			if exists(p.AliasSocket("eve")) {
				t.Error("a name that nobody has is left")
			}
			reg.Remove(b.ID)
			p.Ensure(a)
			if exists(p.AliasSocket("bob")) || exists(filepath.Join(p.cfg.Dir, "@bob.sock")) {
				t.Error("the alias of a session that is gone is left")
			}
			ents, _ := os.ReadDir(p.cfg.Dir)
			for _, e := range ents {
				if strings.HasPrefix(e.Name(), ".tmp-") {
					t.Errorf("left %s", e.Name())
				}
			}
			dir := p.cfg.Dir
			p.Close()
			if ents, _ := os.ReadDir(dir); len(ents) != 0 {
				t.Errorf("left after Close: %v", ents)
			}
		})
	}
	if s := New(Config{Dir: "/" + strings.Repeat("d", 90)}, registry.New("a"), nil).AliasSocket("bob"); s != "" {
		t.Errorf("a path that nobody can connect to is named: %s", s)
	}
}
