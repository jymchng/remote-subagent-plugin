//go:build linux

package daemon

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// The hardening runs in a child process (this test binary again): PR_SET_DUMPABLE is per process
// and the test process must stay debuggable.
func TestHardenSetsNotDumpableAndChildrenAreUnaffected(t *testing.T) {
	if os.Getenv("RSAP_HARDEN_CHILD") == "1" {
		t.Skip("child mode is run by the parent test")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHardenChild$", "-test.v")
	cmd.Env = append(os.Environ(), "RSAP_HARDEN_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	s := string(out)
	for _, want := range []string{"steps=[PR_SET_DUMPABLE=0", "before=1", "after=0", "grandchild-dumpable=1"} {
		if !strings.Contains(s, want) {
			t.Fatalf("child output lacks %q:\n%s", want, s)
		}
	}
}

func TestHardenChild(t *testing.T) {
	if os.Getenv("RSAP_HARDEN_CHILD") != "1" {
		t.Skip("run by TestHardenSetsNotDumpableAndChildrenAreUnaffected")
	}
	before, _ := dumpable()
	steps := harden()
	after, _ := dumpable()
	t.Logf("steps=%v before=%d after=%d", steps, before, after)
	// a process the daemon starts (claude) is dumpable again after execve: its /proc files are its
	// own, so `claude agents` and the session's tools work as before
	gc := exec.Command("/bin/sh", "-c", "grep -c . /proc/self/status >/dev/null && echo ok")
	b, err := gc.CombinedOutput()
	if err != nil || strings.TrimSpace(string(b)) != "ok" {
		t.Fatalf("grandchild: %v %s", err, b)
	}
	// /proc/<pid>/status of the grandchild is readable by us only if it is dumpable (owned by us)
	gc2 := exec.Command("/bin/sleep", "2")
	if err := gc2.Start(); err != nil {
		t.Fatal(err)
	}
	defer gc2.Process.Kill()
	st, err := os.Stat("/proc/" + itoa(gc2.Process.Pid) + "/mem")
	if err == nil && st.Sys() != nil {
		if fi, ok := statUID(st); ok && fi == uint32(os.Getuid()) {
			t.Logf("grandchild-dumpable=1")
		} else {
			t.Logf("grandchild-dumpable=0 uid=%d", fi)
		}
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func statUID(fi os.FileInfo) (uint32, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}
