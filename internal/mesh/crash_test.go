package mesh

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/spool"
)

// TestCrashHelper is not a test: it is the child process of TestKill9MidBurstLosesNothing. It
// opens the spool in dir, appends messages as fast as it can and prints "ACK <i>" to stdout
// ONLY after Append returned, which is the moment the mesh would report "queued" to a sender.
func TestCrashHelper(t *testing.T) {
	dir := os.Getenv("RSAP_CRASH_DIR")
	if dir == "" {
		t.Skip("helper process")
	}
	sp, err := spool.Open(dir, spool.Options{FreeDisk: func(string) (uint64, error) { return 1 << 40, nil }})
	if err != nil {
		fmt.Println("ERR", err)
		os.Exit(2)
	}
	to, _ := entity.MakeID("beta", "bbbbbbbb")
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	for i := 1; ; i++ {
		_, err := sp.Append(spool.Message{MsgID: fmt.Sprintf("k-%06d", i), Dest: to, From: from,
			Line: line(fmt.Sprintf("k-%06d", i), fmt.Sprintf("burst-%06d", i))})
		if err != nil {
			fmt.Println("ERR", err)
			os.Exit(2)
		}
		fmt.Println("ACK", i)
	}
}

// Kill -9 the origin daemon's spool in the middle of a burst (PRD-09 acceptance, PRD-20): after
// the restart, every message whose Append had returned is delivered to the owner exactly once and
// in order. A message that was never acknowledged may or may not exist; that is fine.
func TestKill9MidBurstLosesNothing(t *testing.T) {
	root, err := os.MkdirTemp("/root/.cache", "crash")
	if err != nil {
		root = t.TempDir()
	}
	defer os.RemoveAll(root)
	spoolDir := filepath.Join(root, "spool")

	cmd := exec.Command(os.Args[0], "-test.run=TestCrashHelper", "-test.v")
	cmd.Env = append(os.Environ(), "RSAP_CRASH_DIR="+spoolDir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	acked := 0
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && f[0] == "ACK" {
			acked, _ = strconv.Atoi(f[1])
		}
		if acked >= 400 {
			break // SIGKILL in the middle of the burst, with Appends in flight
		}
	}
	_ = cmd.Process.Signal(syscall.SIGKILL)
	// keep draining what the child had already printed before it died
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && f[0] == "ACK" {
			if n, _ := strconv.Atoi(f[1]); n > acked {
				acked = n
			}
		}
	}
	_ = cmd.Wait()
	if acked < 400 {
		t.Fatalf("the helper only acknowledged %d messages before it died", acked)
	}

	// restart: a fresh mesh over the same spool delivers to a real owner
	w := newWorld(t, "alpha", "beta")
	a := &node{name: "alpha", dir: filepath.Join(root, "alpha"), id: w.ids["alpha"]}
	a.reg = newReg("alpha")
	a.listenOn = ""
	b := w.start("beta", nil, true, nil)
	defer b.stop()
	b.reg.Put(ent("beta", "bbbbbbbb", "tester"))
	a.sp, err = spool.Open(spoolDir, spool.Options{FreeDisk: func(string) (uint64, error) { return 1 << 40, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer a.sp.Close()
	if a.sp.Stats().TotalDepth < acked {
		t.Fatalf("spool replay found %d messages, but %d were acknowledged before the kill: LOST", a.sp.Stats().TotalDepth, acked)
	}
	t.Logf("kill -9 after %d acknowledged appends; the reopened spool holds %d", acked, a.sp.Stats().TotalDepth)

	a.dd, err = spool.OpenDedup(filepath.Join(root, "alpha-dedup"), spool.DedupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.dd.Close()
	a.m = startOn(t, w, a, []Peer{{Machine: "beta", Addr: b.listenOn}})
	defer a.m.Close()
	b.reg.Put(ent("beta", "bbbbbbbb", "tester"))
	want := a.sp.Stats().TotalDepth
	eventually(t, 120*time.Second, "all spooled messages delivered after the restart", func() bool { return len(b.lines()) >= want })
	time.Sleep(300 * time.Millisecond)
	got := b.lines()
	if len(got) != want {
		t.Fatalf("delivered %d, spool held %d (duplicates or loss)", len(got), want)
	}
	seen := map[string]bool{}
	last := 0
	for _, l := range got {
		i := strings.Index(l, "burst-")
		n, _ := strconv.Atoi(l[i+6 : i+12])
		if seen[l] {
			t.Fatalf("duplicate delivery of burst-%06d", n)
		}
		seen[l] = true
		if n != last+1 {
			t.Fatalf("out of order or a gap: burst-%06d after burst-%06d", n, last)
		}
		last = n
	}
	if last < acked {
		t.Fatalf("highest delivered burst-%06d is below the last acknowledged %d", last, acked)
	}
}
