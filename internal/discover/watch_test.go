//go:build linux

package discover

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func waitFor(t *testing.T, what string, limit time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// With the tick and the safety-net rescan an hour away, only the inotify watch can make Run
// see a new session file, a changed one and a removed one.
func TestWatchDrivesDiscovery(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.Interval, c.RescanEvery = time.Hour, time.Hour })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.sc.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	time.Sleep(50 * time.Millisecond) // the first scan has run and the watch is in place

	_, sock := e.listen("self")
	s := selfSess(e, sock)
	e.write(s)
	id := "m1/" + selfShort
	waitFor(t, "the new file to be registered", 2*time.Second, func() bool { _, ok := e.get(id); return ok })

	s.Status = "idle"
	e.write(s)
	waitFor(t, "the status change", 2*time.Second, func() bool { g, ok := e.get(id); return ok && g.Status == entity.StatusIdle })

	// A removed foreground file: missing from the next pass, removed after Grace.
	if err := os.Remove(filepath.Join(e.dir, strconv.Itoa(s.PID)+".json")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	e.clock.Advance(DefaultGrace + time.Second)
	other := startProc(t)
	_, sock2 := e.listen("two") // a second change wakes the scanner after the clock moved
	e.write(sess{PID: other, SessionID: "bbbb0000-0000-4000-8000-000000000001", Cwd: "/w", ProcStart: ticksOf(t, other), Kind: "interactive", Socket: sock2})
	waitFor(t, "the removed session to go", 2*time.Second, func() bool { _, ok := e.get(id); return !ok })
}

// A pass without a directory read sees only what it was told changed; a full scan sees all.
func TestIncrementalPassReadsOnlyNamedFiles(t *testing.T) {
	e := newEnv(t)
	e.scan()
	_, sock := e.listen("self")
	s := selfSess(e, sock)
	e.write(s)
	if err := e.sc.scan(context.Background(), false, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.get("m1/" + selfShort); ok {
		t.Fatal("a pass with no changed names read the directory")
	}
	if err := e.sc.scan(context.Background(), false, []string{strconv.Itoa(s.PID) + ".json"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.get("m1/" + selfShort); !ok {
		t.Fatalf("the named file was not read; log:\n%s", e.log)
	}
}

// Between full verifications (ProbeEvery an hour here) a session whose process died is
// noticed by the cheap pid check within AliveEvery.
func TestDeadProcessNoticedBetweenFullChecks(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.ProbeEvery, c.AliveEvery = time.Hour, 5*time.Second })
	cmd := exec.Command("sleep", "120")
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	pid := cmd.Process.Pid
	_, sock := e.listen("p")
	e.write(sess{PID: pid, SessionID: "cccc0000-0000-4000-8000-000000000001", Cwd: "/w", ProcStart: ticksOf(t, pid), Kind: "bg", Socket: sock, Status: "idle"})
	e.scan()
	id := "m1/cccc0000"
	if g, ok := e.get(id); !ok || g.Status != entity.StatusIdle {
		t.Fatalf("not registered: %+v; log:\n%s", g, e.log)
	}
	cmd.Process.Kill()
	cmd.Wait()
	e.clock.Advance(5 * time.Second)
	e.scan()
	if g, _ := e.get(id); g.Status != entity.StatusStopped {
		t.Fatalf("a dead process must be noticed within AliveEvery, got %+v", g)
	}
}
