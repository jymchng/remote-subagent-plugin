//go:build unix

package daemon

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// In a child process whose soft limit is lowered to 256 first (Go itself raises the soft limit
// to the hard one at start, so the child lowers it after start), RaiseNoFile lifts the soft
// limit to WantNoFile (or the hard limit), never lowers anything, and is idempotent.
func TestRaiseNoFile(t *testing.T) {
	if os.Getenv("RSAP_RLIMIT_CHILD") == "1" {
		before := getNoFile(t)
		before.Cur = 256
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &before); err != nil {
			fmt.Println("ERR lower", err)
			os.Exit(1)
		}
		l, err := RaiseNoFile()
		if err != nil {
			fmt.Println("ERR", err)
			os.Exit(1)
		}
		l2, err := RaiseNoFile()
		if err != nil || l2.Soft != l.Soft || l2.Raised {
			fmt.Println("ERR not idempotent", l, l2, err)
			os.Exit(1)
		}
		fmt.Println("OK", before.Cur, l.Soft, l.Hard, l.Raised)
		os.Exit(0)
	}
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		t.Fatal(err)
	}
	if rl.Max < 1024 {
		t.Skipf("hard limit %d too low to test", rl.Max)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRaiseNoFile$")
	cmd.Env = append(os.Environ(), "RSAP_RLIMIT_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	var f []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "OK ") {
			f = strings.Fields(line)
		}
	}
	if len(f) != 5 {
		t.Fatalf("child output: %s", out)
	}
	soft, _ := strconv.ParseUint(f[2], 10, 64)
	hard, _ := strconv.ParseUint(f[3], 10, 64)
	want := uint64(WantNoFile)
	if hard < want {
		want = hard
	}
	if f[1] != "256" || f[4] != "true" {
		t.Fatalf("child did not start low or did not raise: %s", out)
	}
	if soft < want && soft != darwinOpenMax {
		t.Fatalf("soft limit %s after raise, want >= %d (hard %d); child: %s", f[2], want, hard, out)
	}
	t.Logf("child: soft before %s, after %d, hard %d, raised %s", f[1], soft, hard, f[4])
}

func getNoFile(t *testing.T) syscall.Rlimit {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		t.Fatal(err)
	}
	return rl
}

func TestIsResourceExhausted(t *testing.T) {
	for _, err := range []error{syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM,
		&os.PathError{Op: "open", Path: "x", Err: syscall.EMFILE}, fmt.Errorf("wrap: %w", ErrResourceExhausted)} {
		if !IsResourceExhausted(err) {
			t.Errorf("%v not classified", err)
		}
	}
	for _, err := range []error{nil, syscall.ECONNREFUSED, errors.New("x")} {
		if IsResourceExhausted(err) {
			t.Errorf("%v wrongly classified", err)
		}
	}
}
