package sim

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// simDir is a fresh directory for one run. Tests never touch the real ~/.rsap: nodes keep their
// files under the test's temp dir.
func simDir(t testing.TB, name string) string {
	d := filepath.Join(baseDir(t), name)
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

// baseDir is where the seeds keep their files. The nodes fsync every message (the real spool), so a
// RAM-backed /dev/shm makes the PR tier several times faster; RSAP_SIM_DIR overrides, and without
// /dev/shm the test's temp dir is used. Every directory is removed when the test ends.
func baseDir(t testing.TB) string {
	root := os.Getenv("RSAP_SIM_DIR")
	if root == "" {
		if st, err := os.Stat("/dev/shm"); err == nil && st.IsDir() {
			root = "/dev/shm"
		}
	}
	if root == "" {
		return t.TempDir()
	}
	d, err := os.MkdirTemp(root, "rsap-sim-")
	if err != nil {
		return t.TempDir()
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// TestSimSeeds is the PR tier of P20-R9: 200 seeds (RSAP_SIM_SEEDS overrides; the nightly workflow
// runs 10,000). Every seed must pass every property, and the PRD-05 bound must hold at p99.
func TestSimSeeds(t *testing.T) {
	seeds := envInt("RSAP_SIM_SEEDS", 200)
	first := int64(envInt("RSAP_SIM_FIRST", 1))
	if testing.Short() {
		seeds = min(seeds, 20)
	}
	par := envInt("RSAP_SIM_PAR", 2*max(2, runtime.GOMAXPROCS(0))) // the runs wait on fsync far more than they compute
	var (
		mu       sync.Mutex
		failures []string
		joins    []time.Duration
		heals    []time.Duration
		known    []time.Duration
		next     atomic.Int64
		events   atomic.Int64
		acked    atomic.Int64
		dups     atomic.Int64
		cwins    atomic.Int64
		wg       sync.WaitGroup
	)
	base := baseDir(t)
	start := time.Now()
	for range par {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := next.Add(1) - 1
				if i >= int64(seeds) {
					return
				}
				seed := first + i
				dir := filepath.Join(base, fmt.Sprint(seed))
				r := Run(Config{Seed: seed, Dir: dir})
				_ = os.RemoveAll(dir)
				events.Add(int64(r.Events))
				acked.Add(int64(r.Stats.Acked))
				dups.Add(int64(r.Stats.Duplicates))
				cwins.Add(int64(r.Stats.CrashWindows))
				mu.Lock()
				if err := r.Err(); err != nil {
					failures = append(failures, err.Error())
				}
				joins = append(joins, r.Stats.JoinConverge)
				heals = append(heals, r.Stats.HealConverge)
				known = append(known, r.Stats.FailKnown)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	sort.Strings(failures)
	for i, f := range failures {
		if i == 5 {
			t.Errorf("... and %d more failing seeds", len(failures)-5)
			break
		}
		t.Error(f)
	}
	pj, ph, pk := p99(joins), p99(heals), p99(known)
	t.Logf("%d seeds from %d in %v: %d events, %d acknowledged messages, %d duplicates (all in %d crash windows); "+
		"membership p99/max: join %v/%v, heal %v/%v, failure known %v/%v",
		seeds, first, time.Since(start).Round(time.Millisecond), events.Load(), acked.Load(), dups.Load(), cwins.Load(),
		pj, maxD(joins), ph, maxD(heals), pk, maxD(known))
	for name, v := range map[string]time.Duration{"join": pj, "heal": ph, "failure known": pk} {
		if v > MembershipBound {
			t.Errorf("membership: p99 %s convergence %v is over the P05-R7 bound %v", name, v, MembershipBound)
		}
	}
}

func p99(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[(len(s)*99+99)/100-1]
}

func maxD(ds []time.Duration) time.Duration {
	var m time.Duration
	for _, d := range ds {
		m = max(m, d)
	}
	return m
}

// TestSimReplayBitForBit: one seed run twice gives the same trace, line for line, and the same hash.
func TestSimReplayBitForBit(t *testing.T) {
	for _, seed := range []int64{3, 17, 4242} {
		var a, b bytes.Buffer
		r1 := Run(Config{Seed: seed, Dir: simDir(t, "a"), Trace: &a})
		r2 := Run(Config{Seed: seed, Dir: simDir(t, "b"), Trace: &b})
		if r1.Hash != r2.Hash || a.String() != b.String() {
			t.Fatalf("seed %d does not replay: %s vs %s\n%s", seed, r1.Hash, r2.Hash, firstDiff(a.String(), b.String()))
		}
		if r1.Events < 1000 {
			t.Fatalf("seed %d ran only %d events", seed, r1.Events)
		}
		if err := r1.Err(); err != nil {
			t.Fatal(err)
		}
	}
	// and a different seed is a different run
	r3 := Run(Config{Seed: 4, Dir: simDir(t, "c")})
	r4 := Run(Config{Seed: 5, Dir: simDir(t, "d")})
	if r3.Hash == r4.Hash {
		t.Fatal("two seeds gave the same trace")
	}
}

func firstDiff(a, b string) string {
	la, lb := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := 0; i < len(la) && i < len(lb); i++ {
		if la[i] != lb[i] {
			return fmt.Sprintf("line %d:\n  %s\n  %s", i+1, la[i], lb[i])
		}
	}
	return fmt.Sprintf("lengths %d and %d", len(la), len(lb))
}

// TestSimCatchesBugs proves the checker: with a rule deliberately broken, some seed fails, the
// error names that seed, and the failing run replays bit-for-bit with the same violations.
func TestSimCatchesBugs(t *testing.T) {
	for _, bug := range []string{"no-dedup", "ack-early", "no-frame-order"} {
		t.Run(bug, func(t *testing.T) {
			cfg := func(seed int64, dir string) Config {
				return Config{Seed: seed, Dir: dir, Bug: bug, Nodes: 4, Drop: 0.1, Dup: 0.3, Msgs: 40,
					Partitions: 1, Crashes: 0, Stalls: 0, DiskFull: 0, HandlerCrashes: 0}
			}
			const n = 24
			results := make([]Result, n+1)
			var wg sync.WaitGroup
			sem := make(chan struct{}, envInt("RSAP_SIM_PAR", 2*max(2, runtime.GOMAXPROCS(0))))
			for seed := int64(1); seed <= n; seed++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					results[seed] = Run(cfg(seed, simDir(t, fmt.Sprint(seed))))
				}()
			}
			wg.Wait()
			for seed := int64(1); seed <= n; seed++ {
				r := results[seed]
				err := r.Err()
				if err == nil {
					continue
				}
				if !strings.Contains(err.Error(), fmt.Sprintf("seed=%d ", seed)) || !strings.Contains(err.Error(), "RSAP_SIM_SEED=") {
					t.Fatalf("failure does not name its seed: %v", err)
				}
				again := Run(cfg(seed, simDir(t, fmt.Sprint(seed, "-again"))))
				if again.Hash != r.Hash || fmt.Sprint(again.Violations) != fmt.Sprint(r.Violations) {
					t.Fatalf("failing seed %d does not replay: %s vs %s", seed, r.Hash, again.Hash)
				}
				t.Logf("bug %q caught by seed %d: %s", bug, seed, r.Violations[0])
				return
			}
			t.Fatalf("no seed in 1..%d caught bug %q", n, bug)
		})
	}
}

// TestSimReplaySeed replays one seed with its full trace: RSAP_SIM_SEED=<n>.
func TestSimReplaySeed(t *testing.T) {
	s := os.Getenv("RSAP_SIM_SEED")
	if s == "" {
		t.Skip("set RSAP_SIM_SEED to replay a seed")
	}
	seed, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	r := Run(Config{Seed: seed, Dir: simDir(t, "replay"), Trace: os.Stdout})
	t.Logf("seed %d: %d events, trace %s, stats %+v", seed, r.Events, r.Hash, r.Stats)
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
}

// Clock jumps (P20-R3): every run moves two nodes' wall clocks by 1 min to 2 h, forward or back,
// on top of the usual faults. The registry's claim order, the spool's timestamps and the dedup
// table all read that clock; every property must still hold.
func TestSimClockJumps(t *testing.T) {
	seeds := envInt("RSAP_SIM_JUMP_SEEDS", 40)
	if testing.Short() {
		seeds = min(seeds, 8)
	}
	base := baseDir(t)
	var mu sync.Mutex
	var failures []string
	var wg sync.WaitGroup
	sem := make(chan struct{}, envInt("RSAP_SIM_PAR", 2*max(2, runtime.GOMAXPROCS(0))))
	for i := range seeds {
		seed := int64(500_000 + i)
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			dir := filepath.Join(base, fmt.Sprint(seed))
			var tr strings.Builder
			r := Run(Config{Seed: seed, Dir: dir, Drop: -1, Dup: -1, Partitions: -1, Crashes: -1, Stalls: -1,
				DiskFull: -1, HandlerCrashes: -1, Msgs: -1, ClockJumps: 2, Trace: &tr})
			_ = os.RemoveAll(dir)
			mu.Lock()
			defer mu.Unlock()
			if err := r.Err(); err != nil {
				failures = append(failures, err.Error())
			}
			if !strings.Contains(tr.String(), "clock jump") {
				failures = append(failures, fmt.Sprintf("seed %d: no clock jump was injected", seed))
			}
		}()
	}
	wg.Wait()
	for _, f := range failures {
		t.Error(f)
	}
	t.Logf("%d seeds with 2 clock jumps each: %d failures", seeds, len(failures))
}
