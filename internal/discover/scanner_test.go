//go:build linux

package discover

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

const selfShort = "aaaa1111"

func selfSess(e *env, sock string) sess {
	pid := os.Getpid()
	return sess{PID: pid, SessionID: "aaaa1111-0000-4000-8000-0000000000aa", Cwd: "/work/My Project", StartedAt: 1796608716893,
		ProcStart: ticksOf(e.t, pid), Kind: "interactive", Socket: sock, Name: "dev shell", Status: "busy",
		Version: "2.1.336", Extra: "ignored"}
}

func TestLiveSessionIsRegistered(t *testing.T) {
	e := newEnv(t)
	ls, sock := e.listen("self")
	e.write(selfSess(e, sock))
	e.scan()

	got, ok := e.get("m1/" + selfShort)
	if !ok {
		t.Fatalf("not registered; log:\n%s", e.log)
	}
	if got.Machine != "m1" || got.Role != entity.RoleFG || got.Status != entity.StatusBusy ||
		got.PID != os.Getpid() || got.Socket != sock || got.Cwd != "/work/My Project" ||
		got.Name != "dev shell" || got.SessionID != "aaaa1111-0000-4000-8000-0000000000aa" || got.Label != entity.LabelNone {
		t.Fatalf("%+v", got)
	}
	if want := "m1-my-project-aaaa"; got.Alias != want {
		t.Fatalf("alias %q, want %q", got.Alias, want)
	}
	if err := entity.ValidAlias(got.Alias); err != nil {
		t.Fatal(err)
	}
	if by, ok := e.reg.ByAlias(got.Alias); !ok || by.ID != got.ID {
		t.Fatal("alias does not resolve")
	}
	time.Sleep(50 * time.Millisecond)
	if conns, bytes := ls.stats(); conns != 1 || bytes != 0 {
		t.Fatalf("probe made %d connections and wrote %d bytes; want 1 and 0", conns, bytes)
	}
	if e.reg.Snapshot().Len() != 1 {
		t.Fatal("exactly one entity expected")
	}
}

func TestStatusFollowsTheFile(t *testing.T) {
	e := newEnv(t)
	_, sock := e.listen("self")
	s := selfSess(e, sock)
	e.write(s)
	e.scan()
	s.Status = "idle"
	e.write(s)
	e.scan()
	if got, _ := e.get("m1/" + selfShort); got.Status != entity.StatusIdle {
		t.Fatalf("%+v", got)
	}
}

func TestDeadPIDIsIgnored(t *testing.T) {
	e := newEnv(t)
	_, sock := e.listen("dead")
	pid := deadPID(t)
	e.write(sess{PID: pid, SessionID: uuid("dead0001"), Cwd: "/w", ProcStart: "1", Kind: "interactive", Socket: sock})
	e.scan()
	if e.reg.Snapshot().Len() != 0 {
		t.Fatal("dead pid registered")
	}
	if _, err := os.Stat(filepath.Join(e.dir, strconvItoa(pid)+".json")); err != nil {
		t.Fatal("a stale file must be ignored, never deleted")
	}
}

func TestReusedPIDWrongProcStartIsIgnored(t *testing.T) {
	e := newEnv(t)
	_, sock := e.listen("reuse")
	pid := startProc(t) // alive, but not the process that wrote the file
	s := sess{PID: pid, SessionID: uuid("beef0001"), Cwd: "/w", ProcStart: "12345", Kind: "interactive", Socket: sock}
	e.write(s)
	e.scan()
	if e.reg.Snapshot().Len() != 0 {
		t.Fatal("reused pid registered")
	}
	if !strings.Contains(e.log.String(), "pid reused") {
		t.Fatalf("expected a reason in the debug log:\n%s", e.log)
	}
	s.ProcStart = ticksOf(t, pid) // the right start time
	e.write(s)
	e.scan()
	if _, ok := e.get("m1/beef0001"); !ok {
		t.Fatalf("matching procStart must register; log:\n%s", e.log)
	}
}

func TestSocketRefusingConnectionsIsIgnored(t *testing.T) {
	e := newEnv(t)
	e.write(selfSess(e, e.refusingSocket("refuse")))
	e.scan()
	if e.reg.Snapshot().Len() != 0 {
		t.Fatal("session with a dead socket registered")
	}
	// A missing socket path is the same.
	s := selfSess(e, filepath.Join(e.home, "nope.sock"))
	e.write(s)
	e.scan()
	if e.reg.Snapshot().Len() != 0 {
		t.Fatal("session with no socket file registered")
	}
}

func TestNotAClaudeProcessIsIgnored(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.IsClaude = func(int) bool { return false } })
	_, sock := e.listen("self")
	e.write(selfSess(e, sock))
	e.scan()
	if e.reg.Snapshot().Len() != 0 {
		t.Fatal("non-claude pid registered")
	}
}

// inotify on a regular .key file proves it is never opened or read; a FIFO .key would
// block an opener forever; mode 000 stops non-root openers.
func TestKeyFilesAreNeverOpened(t *testing.T) {
	e := newEnv(t)
	_, sock := e.listen("self")
	e.write(selfSess(e, sock))

	hex64 := strings.Repeat("ab", 32)
	const secret = "TOP-SECRET-KEY-MATERIAL"
	keyPath := filepath.Join(e.dir, "4242."+hex64+".key")
	if err := os.WriteFile(keyPath, []byte(secret), 0o000); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(e.dir, "4243."+strings.Repeat("cd", 32)+".key")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	// Also a key whose name tries to look like a session file.
	tricky := filepath.Join(e.dir, "4244.json.key")
	os.WriteFile(tricky, []byte(secret), 0o000)

	ino, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		t.Skipf("inotify: %v", err)
	}
	defer syscall.Close(ino)
	const mask = syscall.IN_OPEN | syscall.IN_ACCESS | syscall.IN_ATTRIB
	for _, p := range []string{keyPath, tricky} {
		if _, err := syscall.InotifyAddWatch(ino, p, mask); err != nil {
			t.Skipf("inotify watch: %v", err)
		}
	}

	done := make(chan struct{})
	go func() { e.scan(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("scan blocked: it opened the FIFO .key file")
	}
	buf := make([]byte, 4096)
	if n, _ := syscall.Read(ino, buf); n > 0 {
		ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[0]))
		t.Fatalf("a .key file was touched (inotify mask %#x)", ev.Mask)
	}
	if _, ok := e.get("m1/" + selfShort); !ok {
		t.Fatalf("the real session next to the keys must still register; log:\n%s", e.log)
	}
	if strings.Contains(e.log.String(), secret) || strings.Contains(e.log.String(), ".key") || strings.Contains(e.log.String(), hex64) {
		t.Fatalf("a key file name or content leaked into the log:\n%s", e.log)
	}
	for _, en := range e.reg.Snapshot().All() {
		if strings.Contains(en.Name+en.Alias+en.Cwd+en.Socket, secret) {
			t.Fatal("secret in registry")
		}
	}
}

func TestSessionFileNameMustMatchPID(t *testing.T) {
	e := newEnv(t)
	_, sock := e.listen("self")
	s := selfSess(e, sock)
	b := []byte(`{"pid":1,"sessionId":"` + s.SessionID + `","messagingSocketPath":"` + sock + `"}`)
	os.WriteFile(filepath.Join(e.dir, "99999.json"), b, 0o600)
	os.WriteFile(filepath.Join(e.dir, "garbage.json"), []byte("{"), 0o600)
	os.WriteFile(filepath.Join(e.dir, "77777.json"), []byte("{not json"), 0o600)
	e.scan()
	e.scan() // warnings are logged once, not on every poll
	if e.reg.Snapshot().Len() != 0 {
		t.Fatal("bad files registered something")
	}
	if n := strings.Count(e.log.String(), "ignoring unreadable"); n != 2 {
		t.Fatalf("want 2 warnings (pid mismatch, bad json) once each, got %d:\n%s", n, e.log)
	}
}

func TestRSAPLabelledSessionMergesWithoutOverwriting(t *testing.T) {
	e := newEnv(t)
	_, sock := e.listen("self")
	s := selfSess(e, sock)
	s.Name, s.Kind = "[LOCAL] builder", "bg"

	// The spawner registered it first (PRD-11): alias, parent, label are its to set.
	pre := entity.Entity{ID: "m1/" + selfShort, Machine: "m1", Alias: "builder", Role: entity.RoleBG,
		Label: entity.LabelLocal, Parent: "m1/00000001", SessionID: s.SessionID, Cwd: "/spawn/cwd",
		Name: "[LOCAL] builder", Status: entity.StatusStarting}
	if err := e.reg.Put(pre); err != nil {
		t.Fatal(err)
	}
	e.write(s)
	e.scan()

	got, _ := e.get("m1/" + selfShort)
	if got.Alias != "builder" || got.Parent != "m1/00000001" || got.Label != entity.LabelLocal || got.Cwd != "/spawn/cwd" {
		t.Fatalf("spawner fields overwritten: %+v", got)
	}
	if got.PID != os.Getpid() || got.Socket != sock || got.Status != entity.StatusBusy {
		t.Fatalf("status/pid/socket not merged: %+v", got)
	}
	if e.reg.Snapshot().Len() != 1 {
		t.Fatal("must stay one entity")
	}
	if by, ok := e.reg.ByAlias("builder"); !ok || by.ID != got.ID {
		t.Fatal("alias lost")
	}
}

func TestRSAPLabelWithoutSpawnerRecord(t *testing.T) {
	e := newEnv(t)
	_, sock := e.listen("self")
	s := selfSess(e, sock)
	s.Name, s.Kind = "[REMOTE] worker", "bg"
	e.write(s)
	e.scan()
	got, _ := e.get("m1/" + selfShort)
	if got == nil || got.Label != entity.LabelRemote || got.Role != entity.RoleBG {
		t.Fatalf("%+v", got)
	}
}

func TestAliasCollisionRetriesWithAnotherSuffix(t *testing.T) {
	e := newEnv(t)
	_, sock1 := e.listen("one")
	_, sock2 := e.listen("two")
	other := startProc(t)

	a := selfSess(e, sock1)
	a.Cwd = "/w/app"
	b := sess{PID: other, SessionID: "aaaa2222-0000-4000-8000-0000000000bb", Cwd: "/elsewhere/app", ProcStart: ticksOf(t, other),
		Kind: "interactive", Socket: sock2, Status: "idle", Version: "2.1.336"}
	e.write(a)
	e.write(b)
	e.scan()

	ea, _ := e.get("m1/aaaa1111")
	eb, _ := e.get("m1/aaaa2222")
	if ea == nil || eb == nil {
		t.Fatalf("both must register; log:\n%s", e.log)
	}
	// Both want m1-app-aaaa. Exactly one gets it; the other uses the next 4-hex window.
	if ea.Alias == eb.Alias || ea.Alias == "" || eb.Alias == "" {
		t.Fatalf("aliases %q %q", ea.Alias, eb.Alias)
	}
	for _, al := range []string{ea.Alias, eb.Alias} {
		if err := entity.ValidAlias(al); err != nil || !strings.HasPrefix(al, "m1-app-") {
			t.Fatalf("%q: %v", al, err)
		}
	}
	// A third session whose preferred alias is taken by a spawner reservation.
	first, second := ea.Alias, eb.Alias
	// Never changed once assigned, even if the cwd changes or a rescan happens.
	a.Cwd = "/w/renamed"
	e.write(a)
	e.scan()
	e.scan()
	ea2, _ := e.get("m1/aaaa1111")
	eb2, _ := e.get("m1/aaaa2222")
	if ea2.Alias != first || eb2.Alias != second {
		t.Fatalf("alias changed: %q->%q, %q->%q", first, ea2.Alias, second, eb2.Alias)
	}
}

func TestAliasTakenByAnotherEntityIsRetried(t *testing.T) {
	e := newEnv(t)
	_, sock := e.listen("self")
	// Someone (another machine's entity, a reservation) already holds the preferred alias.
	if err := e.reg.Put(entity.Entity{ID: "m2/00000001", Machine: "m2", Alias: "m1-app-aaaa"}); err != nil {
		t.Fatal(err)
	}
	s := selfSess(e, sock)
	s.Cwd = "/w/app"
	e.write(s)
	e.scan()
	got, _ := e.get("m1/" + selfShort)
	// The session UUID's hex is aaaa1111..., so the 2nd 4-hex window is "1111".
	if got == nil || got.Alias != "m1-app-1111" {
		t.Fatalf("%+v", got)
	}
}

func TestBackgroundSessionGoesStoppedAndStaysThenResumes(t *testing.T) {
	e := newEnv(t)
	ls, sock := e.listen("self")
	s := selfSess(e, sock)
	s.Kind, s.Name = "bg", "[LOCAL] w"
	e.write(s)
	e.scan()
	id := "m1/" + selfShort
	if got, _ := e.get(id); got == nil || got.Role != entity.RoleBG || got.Status != entity.StatusBusy {
		t.Fatalf("%+v", got)
	}
	ls.close()
	os.Remove(sock)
	e.scan()
	got, ok := e.get(id)
	if !ok || got.Status != entity.StatusStopped {
		t.Fatalf("a bg session that is no longer live must be stopped and kept: %+v %v", got, ok)
	}
	e.clock.Advance(time.Hour)
	e.scan()
	if got, ok := e.get(id); !ok || got.Status != entity.StatusStopped {
		t.Fatal("a stopped bg session is never removed by the scanner")
	}
	alias := got.Alias
	// It comes back (claude --resume).
	_, _ = e.listen("self")
	e.scan()
	if got, _ := e.get(id); got.Status != entity.StatusBusy || got.Alias != alias {
		t.Fatalf("resume: %+v", got)
	}
}

func TestForegroundSessionRemovedAfterGrace(t *testing.T) {
	e := newEnv(t)
	ls, sock := e.listen("self")
	e.write(selfSess(e, sock))
	e.scan()
	id := "m1/" + selfShort
	alias := mustGet(t, e, id).Alias
	watch, cancel := e.reg.Watch()
	defer cancel()

	ls.close()
	os.Remove(sock)
	e.scan()
	if _, ok := e.get(id); !ok {
		t.Fatal("removed at once; the 30 s grace was skipped")
	}
	e.clock.Advance(29 * time.Second)
	e.scan()
	if _, ok := e.get(id); !ok {
		t.Fatal("removed before the grace ran out")
	}
	e.clock.Advance(2 * time.Second) // 31 s since first seen missing
	e.scan()
	if _, ok := e.get(id); ok {
		t.Fatal("still registered after the grace")
	}
	if _, ok := e.reg.ByAlias(alias); ok {
		t.Fatal("alias not released")
	}
	var removed bool
	for len(watch) > 0 {
		if ev := <-watch; ev.Kind == registry.Removed && string(ev.Entity.ID) == id {
			removed = true
		}
	}
	if !removed {
		t.Fatal("no Removed event")
	}
}

func TestForegroundReturningInsideGraceResetsTheTimer(t *testing.T) {
	e := newEnv(t)
	ls, sock := e.listen("self")
	e.write(selfSess(e, sock))
	e.scan()
	id := "m1/" + selfShort
	ls.close()
	os.Remove(sock)
	e.scan() // missing since t0
	e.clock.Advance(20 * time.Second)
	e.listen("self") // back at t0+20
	e.scan()
	if _, ok := e.get(id); !ok {
		t.Fatal("removed although it came back")
	}
	e.clock.Advance(20 * time.Second) // t0+40: past 30 s from the FIRST miss
	e.scan()
	if _, ok := e.get(id); !ok {
		t.Fatal("grace timer was not reset when the session came back")
	}
}

func TestConfigurableGrace(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.Grace = 5 * time.Second })
	ls, sock := e.listen("self")
	e.write(selfSess(e, sock))
	e.scan()
	ls.close()
	os.Remove(sock)
	e.scan()
	e.clock.Advance(6 * time.Second)
	e.scan()
	if _, ok := e.get("m1/" + selfShort); ok {
		t.Fatal("custom grace ignored")
	}
}

func TestStaleFilesNeverDeleted(t *testing.T) {
	e := newEnv(t)
	pid := deadPID(t)
	e.write(sess{PID: pid, SessionID: uuid("dead0002"), ProcStart: "1", Kind: "bg", Socket: "/nonexistent"})
	for i := 0; i < 3; i++ {
		e.clock.Advance(time.Minute)
		e.scan()
	}
	ents, _ := os.ReadDir(e.dir)
	if len(ents) != 1 {
		t.Fatalf("files in sessions dir: %d", len(ents))
	}
}

func TestUnknownKindTreatedAsBackgroundAndLoggedOnce(t *testing.T) {
	e := newEnv(t)
	_, sock := e.listen("self")
	s := selfSess(e, sock)
	s.Kind = "daemon-worker"
	e.write(s)
	e.scan()
	e.scan()
	got, _ := e.get("m1/" + selfShort)
	if got == nil || got.Role != entity.RoleBG {
		t.Fatalf("%+v", got)
	}
	if n := strings.Count(e.log.String(), "unknown session kind"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, e.log)
	}
}

func TestExcludeCwd(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.ExcludeCwd = []string{"/secret/*"} })
	_, sock := e.listen("self")
	s := selfSess(e, sock)
	s.Cwd = "/secret/proj"
	e.write(s)
	e.scan()
	if e.reg.Snapshot().Len() != 0 {
		t.Fatal("excluded cwd registered")
	}
}

func TestMissingSessionsDirIsFine(t *testing.T) {
	e := newEnv(t)
	os.RemoveAll(e.dir)
	e.scan()
	if e.reg.Snapshot().Len() != 0 {
		t.Fatal("?")
	}
}

func TestUnreadableDirKeepsExistingEntities(t *testing.T) {
	e := newEnv(t)
	_, sock := e.listen("self")
	e.write(selfSess(e, sock))
	e.scan()
	// ClaudeHome/sessions becomes a regular file: ReadDir fails with something other than
	// "not exist". Nothing may be marked stopped or removed on a read error.
	os.RemoveAll(e.dir)
	os.WriteFile(e.dir, []byte("x"), 0o600)
	if err := e.sc.ScanOnce(context.Background()); err == nil {
		t.Fatal("expected an error")
	}
	e.clock.Advance(time.Hour)
	e.sc.ScanOnce(context.Background())
	if _, ok := e.get("m1/" + selfShort); !ok {
		t.Fatal("entity dropped because the directory could not be read")
	}
}

func TestVersionGuardWarnsNeverFails(t *testing.T) {
	for _, c := range []struct {
		v    string
		err  error
		warn bool
	}{
		{"2.1.336 (Claude Code)", nil, false}, {"2.1.332", nil, false}, {"2.1.339", nil, false},
		{"2.1.340", nil, false}, {"2.1.358", nil, false},
		{"2.1.331", nil, true}, {"2.1.359", nil, true}, {"2.2.0", nil, true}, {"3.0.0", nil, true},
		{"garbage", nil, true}, {"", syscall.ENOENT, true},
	} {
		e := newEnv(t, func(cfg *Config) {
			cfg.ClaudeVersion = func() (string, error) { return c.v, c.err }
		})
		e.sc.CheckVersion()
		if got := strings.Contains(e.log.String(), "level=WARN"); got != c.warn {
			t.Errorf("%q: warned=%v want %v\n%s", c.v, got, c.warn, e.log)
		}
		if c.warn && c.err == nil && !strings.Contains(e.log.String(), c.v) && c.v != "" {
			t.Errorf("%q: warning does not name the version:\n%s", c.v, e.log)
		}
		e.scan() // never fails
	}
}

func TestVersionGuardOnSessionFile(t *testing.T) {
	e := newEnv(t)
	_, sock := e.listen("self")
	s := selfSess(e, sock)
	s.Version = "2.2.5"
	e.write(s)
	e.scan()
	e.scan()
	if _, ok := e.get("m1/" + selfShort); !ok {
		t.Fatal("must still register (fail soft)")
	}
	if n := strings.Count(e.log.String(), "outside the tested range"); n != 1 {
		t.Fatalf("warned %d times:\n%s", n, e.log)
	}
}

func TestRunScansImmediatelyAndOnTicks(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.Interval = 20 * time.Millisecond })
	_, sock := e.listen("self")
	e.write(selfSess(e, sock))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.sc.Run(ctx); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := e.get("m1/" + selfShort); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run did not register the session")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// A session that appears later is picked up on a later tick.
	other := startProc(t)
	_, sock2 := e.listen("two")
	e.write(sess{PID: other, SessionID: "bbbb0000-0000-4000-8000-000000000001", Cwd: "/w", ProcStart: ticksOf(t, other), Kind: "interactive", Socket: sock2})
	for {
		if _, ok := e.get("m1/bbbb0000"); ok {
			break
		}
		if time.Now().After(deadline.Add(2 * time.Second)) {
			t.Fatal("second session not picked up")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run ignored ctx")
	}
}

func TestWorkerPoolIsBounded(t *testing.T) {
	var cur, peak int32
	e := newEnv(t, func(c *Config) {
		c.Workers = 4
		c.IsClaude = func(int) bool {
			n := atomic.AddInt32(&cur, 1)
			for {
				p := atomic.LoadInt32(&peak)
				if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
					break
				}
			}
			time.Sleep(2 * time.Millisecond)
			atomic.AddInt32(&cur, -1)
			return true
		}
	})
	_, sock := e.listen("self")
	// Many files that all pass the pid check: reuse own pid via a fake /proc tree.
	proc := fakeProc(t, 40, 1000)
	e.sc.cfg.ProcRoot = proc
	for i := 0; i < 40; i++ {
		e.write(sess{PID: 1000 + i, SessionID: hexID(i), Cwd: "/w", ProcStart: "777", Kind: "bg", Socket: sock})
	}
	e.scan()
	if e.reg.Snapshot().Len() != 40 {
		t.Fatalf("registered %d of 40; log:\n%s", e.reg.Snapshot().Len(), e.log)
	}
	if p := atomic.LoadInt32(&peak); p > 4 || p < 2 {
		t.Fatalf("peak concurrency %d, want 2..4", p)
	}
}

func TestParallelScanOnceIsSafe(t *testing.T) {
	e := newEnv(t)
	_, sock := e.listen("self")
	e.write(selfSess(e, sock))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); e.sc.ScanOnce(context.Background()) }()
	}
	wg.Wait()
	if e.reg.Snapshot().Len() != 1 {
		t.Fatal("?")
	}
}

func mustGet(t *testing.T, e *env, id string) *entity.Entity {
	t.Helper()
	got, ok := e.get(id)
	if !ok {
		t.Fatalf("%s not registered", id)
	}
	return got
}
