package leakcheck

import (
	"os"
	"strings"
	"testing"
	"time"
)

func leakyWorker(stop chan struct{}) { <-stop }

func TestLeakedFindsAndForgets(t *testing.T) {
	old := Settle
	Settle = 200 * time.Millisecond
	defer func() { Settle = old }()
	before := Snapshot()
	stop := make(chan struct{})
	go leakyWorker(stop)
	l := Leaked(before)
	if len(l) != 1 || !strings.Contains(l[0].Stack, "leakyWorker") {
		t.Fatalf("want the one leaked worker, got %s", Format(l))
	}
	if got := Leaked(before, "leakyWorker"); len(got) != 0 {
		t.Fatalf("ignore did not apply: %s", Format(got))
	}
	close(stop)
	if got := Leaked(before); len(got) != 0 {
		t.Fatalf("worker ended but still reported: %s", Format(got))
	}
}

// A goroutine that ends within Settle is not a leak.
func TestLeakedWaitsForWindDown(t *testing.T) {
	before := Snapshot()
	go func() { time.Sleep(50 * time.Millisecond) }()
	if got := Leaked(before); len(got) != 0 {
		t.Fatalf("%s", Format(got))
	}
}

type fakeTB struct {
	testing.TB
	cleanups []func()
	errs     []string
}

func (f *fakeTB) Helper()                   {}
func (f *fakeTB) Failed() bool              { return len(f.errs) > 0 }
func (f *fakeTB) Cleanup(fn func())         { f.cleanups = append(f.cleanups, fn) }
func (f *fakeTB) Errorf(s string, a ...any) { f.errs = append(f.errs, s) }

func TestCheckReportsThroughCleanup(t *testing.T) {
	old := Settle
	Settle = 100 * time.Millisecond
	defer func() { Settle = old }()
	f := &fakeTB{}
	Check(f)
	stop := make(chan struct{})
	defer close(stop)
	go leakyWorker(stop)
	for _, c := range f.cleanups {
		c()
	}
	if len(f.errs) != 1 {
		t.Fatalf("Check reported %d errors, want 1", len(f.errs))
	}
}

func TestMain(m *testing.M) { os.Exit(Main(m)) }
