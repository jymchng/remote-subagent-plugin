// Package leakcheck finds goroutines a test leaves behind (P19-R8), with the standard library
// only: it reads runtime.Stack(all) and compares goroutine IDs.
//
//	func TestX(t *testing.T) {
//		leakcheck.Check(t) // first line: its cleanup runs after every other cleanup
//		...
//	}
//
// or, for a whole package:
//
//	func TestMain(m *testing.M) { os.Exit(leakcheck.Main(m)) }
package leakcheck

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Settle is how long a check waits for goroutines that are still winding down.
var Settle = 5 * time.Second

// ignored are stack substrings of goroutines that belong to the runtime or the test framework.
var ignored = []string{
	"testing.(*T).Run(",
	"testing.(*M).",
	"testing.tRunner(",
	"testing.runTests",
	"testing.(*F).",
	"testing.runFuzzing",
	"os/signal.signal_recv",
	"os/signal.loop",
	"runtime.ensureSigM",
	"runtime/trace.",
	"runtime.ReadTrace",
}

// Goroutine is one goroutine of a stack dump.
type Goroutine struct {
	ID    uint64
	State string
	Stack string
}

// Snapshot parses runtime.Stack(all) into goroutines, excluding the caller's own.
func Snapshot() []Goroutine {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	var out []Goroutine
	blocks := bytes.Split(buf, []byte("\n\n"))
	for i, b := range blocks {
		if i == 0 {
			continue // the first block is the calling goroutine
		}
		if g, ok := parse(string(b)); ok {
			out = append(out, g)
		}
	}
	return out
}

func parse(block string) (Goroutine, bool) {
	// "goroutine 17 [chan receive, 2 minutes]:\n..."
	line, rest, _ := strings.Cut(block, "\n")
	if !strings.HasPrefix(line, "goroutine ") {
		return Goroutine{}, false
	}
	f := strings.SplitN(strings.TrimPrefix(line, "goroutine "), " ", 2)
	id, err := strconv.ParseUint(f[0], 10, 64)
	if err != nil {
		return Goroutine{}, false
	}
	state := ""
	if len(f) == 2 {
		state = strings.Trim(f[1], "[]:")
	}
	return Goroutine{ID: id, State: state, Stack: rest}, true
}

func isIgnored(g Goroutine, extra []string) bool {
	for _, s := range extra {
		if strings.Contains(g.Stack, s) {
			return true
		}
	}
	for _, s := range ignored {
		if strings.Contains(g.Stack, s) {
			return true
		}
	}
	return false
}

// Leaked returns the goroutines that are not in before (by ID) and not ignored, waiting up to
// Settle for them to finish.
func Leaked(before []Goroutine, extra ...string) []Goroutine {
	had := make(map[uint64]bool, len(before))
	for _, g := range before {
		had[g.ID] = true
	}
	deadline := time.Now().Add(Settle)
	delay := time.Millisecond
	for {
		var leaked []Goroutine
		for _, g := range Snapshot() {
			if !had[g.ID] && !isIgnored(g, extra) {
				leaked = append(leaked, g)
			}
		}
		if len(leaked) == 0 || time.Now().After(deadline) {
			return leaked
		}
		time.Sleep(delay)
		if delay < 100*time.Millisecond {
			delay *= 2
		}
	}
}

// Format renders leaked goroutines for a failure message.
func Format(gs []Goroutine) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d leaked goroutine(s):\n", len(gs))
	for _, g := range gs {
		fmt.Fprintf(&b, "\ngoroutine %d [%s]:\n%s\n", g.ID, g.State, g.Stack)
	}
	return b.String()
}

// Check records the goroutines alive now and, when the test ends (after every cleanup
// registered later), fails the test if new ones are still running after Settle. extra adds
// stack substrings to ignore.
func Check(t testing.TB, extra ...string) {
	t.Helper()
	before := Snapshot()
	t.Cleanup(func() {
		if t.Failed() {
			return // the failure is reported already; a half-torn-down test leaks by design
		}
		if l := Leaked(before, extra...); len(l) > 0 {
			t.Errorf("leakcheck: %s", Format(l))
		}
	})
}

// Main runs the package's tests and then checks that no goroutine started during them is
// still running. It returns the exit code for os.Exit: m.Run's, or 1 on a leak.
func Main(m *testing.M, extra ...string) int {
	before := Snapshot()
	code := m.Run()
	if code != 0 {
		return code
	}
	if l := Leaked(before, extra...); len(l) > 0 {
		fmt.Fprintf(os.Stderr, "leakcheck: goroutines still running after all tests: %s", Format(l))
		return 1
	}
	return 0
}
