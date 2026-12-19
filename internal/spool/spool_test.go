package spool

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"github.com/jymchng/remote-subagent-plugin/internal/leakcheck"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

const (
	dA  = entity.ID("b/aaaaaaa1")
	dB  = entity.ID("b/aaaaaaa2")
	fA  = entity.ID("a/11111111")
	fB  = entity.ID("a/22222222")
	big = 1 << 40 // FreeDisk stub value
)

// tmpDir returns a fresh directory. RSAP_TEST_DISK_DIR names a real-disk directory to use instead of
// the default temp dir, for runs where the temp dir is a RAM disk and fsync cost should be realistic.
func tmpDir(t testing.TB) string {
	t.Helper()
	base := os.Getenv("RSAP_TEST_DISK_DIR")
	if base != "" {
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Skipf("RSAP_TEST_DISK_DIR unusable: %v", err)
		}
	}
	d, err := os.MkdirTemp(base, "t-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func opts() Options {
	return Options{FreeDisk: func(string) (uint64, error) { return big, nil }}
}

func open(t testing.TB, dir string, o Options) *Spool {
	t.Helper()
	s, err := Open(dir, o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func msg(id string, from, dest entity.ID) Message {
	return Message{MsgID: id, From: from, Dest: dest, Line: []byte("line-" + id), Hops: 1}
}

func TestRoundTrip(t *testing.T) {
	s := open(t, tmpDir(t), opts())
	defer s.Close()
	if _, ok := s.Next(dA); ok {
		t.Fatal("empty spool has a message")
	}
	for i := 1; i <= 3; i++ {
		seq, err := s.Append(msg(fmt.Sprint("m", i), fA, dA))
		if err != nil || seq != uint64(i) {
			t.Fatalf("append %d: seq=%d err=%v", i, seq, err)
		}
	}
	m, ok := s.Next(dA)
	if !ok || m.MsgID != "m1" || m.Seq != 1 || m.From != fA || m.Dest != dA || string(m.Line) != "line-m1" || m.Hops != 1 || m.Enqueued.IsZero() {
		t.Fatalf("bad next: %+v ok=%v", m, ok)
	}
	// Next does not remove.
	if m2, _ := s.Next(dA); m2.MsgID != "m1" {
		t.Fatal("Next removed")
	}
	if err := s.Ack(dA, "m1"); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.Next(dA); m.MsgID != "m2" {
		t.Fatalf("after ack: %s", m.MsgID)
	}
	st := s.Stats()
	if st.Appends != 3 || st.Acks != 1 || st.TotalDepth != 2 || st.Dests[dA].Depth != 2 || st.Dests[dA].Bytes <= 0 {
		t.Fatalf("stats %+v", st)
	}
}

func TestAppendDuplicateMsgIDIsIdempotent(t *testing.T) {
	s := open(t, tmpDir(t), opts())
	defer s.Close()
	a, _ := s.Append(msg("x", fA, dA))
	b, err := s.Append(msg("x", fA, dA))
	if err != nil || a != b || len(s.Pending(dA, 0)) != 1 {
		t.Fatalf("dup: %d %d %v", a, b, err)
	}
}

func TestSeqPerPairSurvivesReopen(t *testing.T) {
	dir := tmpDir(t)
	s := open(t, dir, opts())
	want := map[[2]entity.ID]uint64{}
	for i := 0; i < 5; i++ {
		for _, p := range [][2]entity.ID{{fA, dA}, {fA, dB}, {fB, dA}} {
			seq, err := s.Append(msg(fmt.Sprintf("%s-%s-%d", p[0], p[1], i), p[0], p[1]))
			if err != nil {
				t.Fatal(err)
			}
			want[p]++
			if seq != want[p] {
				t.Fatalf("pair %v: got %d want %d", p, seq, want[p])
			}
		}
	}
	// Ack everything for (fA,dA): the counter must still not restart.
	for _, m := range s.Pending(dA, 0) {
		if m.From == fA {
			s.Ack(dA, m.MsgID)
		}
	}
	s.Close()
	s = open(t, dir, opts())
	defer s.Close()
	for p := range want {
		seq, err := s.Append(msg("after-"+string(p[0])+string(p[1]), p[0], p[1]))
		if err != nil || seq != want[p]+1 {
			t.Fatalf("after reopen pair %v: seq=%d want %d err=%v", p, seq, want[p]+1, err)
		}
	}
}

func TestQueueFullCount(t *testing.T) {
	o := opts()
	o.MaxPerDest = 5
	s := open(t, tmpDir(t), o)
	defer s.Close()
	for i := 0; i < 5; i++ {
		if _, err := s.Append(msg(fmt.Sprint(i), fA, dA)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Append(msg("over", fA, dA)); err != ErrQueueFull {
		t.Fatalf("got %v", err)
	}
	if _, err := s.Append(msg("other", fA, dB)); err != nil {
		t.Fatalf("other dest must not be blocked: %v", err)
	}
	s.Ack(dA, "0")
	if _, err := s.Append(msg("fits", fA, dA)); err != nil {
		t.Fatal(err)
	}
	if s.Stats().Rejected != 1 {
		t.Fatalf("rejected=%d", s.Stats().Rejected)
	}
}

func TestQueueFullBytes(t *testing.T) {
	o := opts()
	o.MaxBytesPerDest = 1000
	s := open(t, tmpDir(t), o)
	defer s.Close()
	m := msg("a", fA, dA)
	m.Line = make([]byte, 600)
	if _, err := s.Append(m); err != nil {
		t.Fatal(err)
	}
	m.MsgID = "b"
	if _, err := s.Append(m); err != ErrQueueFull {
		t.Fatalf("got %v", err)
	}
}

func TestDiskGuard(t *testing.T) {
	free := uint64(big)
	var mu sync.Mutex
	o := Options{MinFreeDisk: 1000, FreeDisk: func(string) (uint64, error) { mu.Lock(); defer mu.Unlock(); return free, nil }}
	s := open(t, tmpDir(t), o)
	defer s.Close()
	if _, err := s.Append(msg("ok", fA, dA)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	free = 999
	mu.Unlock()
	if _, err := s.Append(msg("no", fA, dA)); err != ErrDiskLow {
		t.Fatalf("got %v", err)
	}
	mu.Lock()
	free = 1000
	mu.Unlock()
	if _, err := s.Append(msg("yes", fA, dA)); err != nil {
		t.Fatal(err)
	}
	if got := len(s.Pending(dA, 0)); got != 2 {
		t.Fatalf("pending %d", got)
	}
}

func TestDefaultFreeDiskWorks(t *testing.T) {
	s := open(t, tmpDir(t), Options{MinFreeDisk: 1}) // real statfs
	defer s.Close()
	if _, err := s.Append(msg("a", fA, dA)); err != nil {
		t.Fatal(err)
	}
}

func TestExpire(t *testing.T) {
	now := time.Now()
	o := opts()
	o.TTL = time.Hour
	s := open(t, tmpDir(t), o)
	defer s.Close()
	old := msg("old", fA, dA)
	old.Enqueued = now.Add(-2 * time.Hour)
	fresh := msg("fresh", fA, dA)
	fresh.Enqueued = now
	old2 := msg("old2", fB, dB)
	old2.Enqueued = now.Add(-90 * time.Minute)
	for _, m := range []Message{old, fresh, old2} {
		if _, err := s.Append(m); err != nil {
			t.Fatal(err)
		}
	}
	got := s.Expire(now)
	ids := map[string]bool{}
	for _, m := range got {
		ids[m.MsgID] = true
		if m.From == "" || len(m.Line) == 0 {
			t.Fatalf("expired message must carry sender and body: %+v", m)
		}
	}
	if len(got) != 2 || !ids["old"] || !ids["old2"] {
		t.Fatalf("expired %+v", got)
	}
	if p := s.Pending(dA, 0); len(p) != 1 || p[0].MsgID != "fresh" {
		t.Fatalf("pending %+v", p)
	}
	if len(s.Dests()) != 1 || s.Stats().Expired != 2 {
		t.Fatalf("dests=%v stats=%+v", s.Dests(), s.Stats())
	}
	if len(s.Expire(now)) != 0 {
		t.Fatal("second expire not empty")
	}
}

func TestAckIdempotentAndPurge(t *testing.T) {
	s := open(t, tmpDir(t), opts())
	defer s.Close()
	s.Append(msg("a", fA, dA))
	s.Append(msg("b", fA, dA))
	s.Append(msg("c", fA, dB))
	for i := 0; i < 3; i++ {
		if err := s.Ack(dA, "a"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Ack(dA, "never"); err != nil {
		t.Fatal(err)
	}
	if s.Stats().Acks != 1 || s.Stats().Dests[dA].Depth != 1 {
		t.Fatalf("%+v", s.Stats())
	}
	n, err := s.Purge(dA)
	if err != nil || n != 1 {
		t.Fatalf("purge %d %v", n, err)
	}
	if len(s.Pending(dA, 0)) != 0 || len(s.Pending(dB, 0)) != 1 {
		t.Fatal("purge hit wrong dest")
	}
	if d := s.Dests(); len(d) != 1 || d[0] != dB {
		t.Fatalf("dests %v", d)
	}
	// A purged msgid can be appended again.
	if _, err := s.Append(msg("b", fA, dA)); err != nil {
		t.Fatal(err)
	}
	if len(s.Pending(dA, 0)) != 1 {
		t.Fatal("re-append after purge failed")
	}
}

func TestDestsPendingOrdering(t *testing.T) {
	s := open(t, tmpDir(t), opts())
	defer s.Close()
	base := time.Now().Add(-time.Minute)
	order := []struct {
		id   string
		from entity.ID
	}{{"1", fA}, {"2", fB}, {"3", fA}, {"4", fB}, {"5", fA}}
	for i, o := range order {
		m := msg(o.id, o.from, dA)
		m.Enqueued = base.Add(time.Duration(i) * time.Second)
		if _, err := s.Append(m); err != nil {
			t.Fatal(err)
		}
	}
	s.Append(msg("z", fA, dB))
	if d := s.Dests(); len(d) != 2 || d[0] != dA || d[1] != dB {
		t.Fatalf("dests %v", d)
	}
	p := s.Pending(dA, 0)
	var ids []string
	last := map[entity.ID]uint64{}
	for _, m := range p {
		ids = append(ids, m.MsgID)
		if m.Seq != last[m.From]+1 {
			t.Fatalf("per-pair order broken: %+v", p)
		}
		last[m.From] = m.Seq
	}
	if strings.Join(ids, "") != "12345" {
		t.Fatalf("order %v", ids)
	}
	if lim := s.Pending(dA, 2); len(lim) != 2 || lim[1].MsgID != "2" {
		t.Fatalf("limit %v", lim)
	}
	if st := s.Stats(); st.Dests[dA].OldestAge < 59*time.Second {
		t.Fatalf("oldest age %v", st.Dests[dA].OldestAge)
	}
}

func TestClosed(t *testing.T) {
	s := open(t, tmpDir(t), opts())
	s.Close()
	if _, err := s.Append(msg("a", fA, dA)); err != ErrClosed {
		t.Fatalf("got %v", err)
	}
	if err := s.Ack(dA, "a"); err != ErrClosed {
		t.Fatalf("got %v", err)
	}
	if s.Pending(dA, 0) != nil {
		t.Fatal("pending after close")
	}
	if err := s.Close(); err != ErrClosed {
		t.Fatalf("double close: %v", err)
	}
}

func TestBadMessage(t *testing.T) {
	s := open(t, tmpDir(t), opts())
	defer s.Close()
	if _, err := s.Append(Message{Dest: dA, From: fA}); err != ErrBadMessage {
		t.Fatalf("got %v", err)
	}
}

// --- kill-style durability ---------------------------------------------------

func TestMain(m *testing.M) {
	if dir := os.Getenv("RSAP_SPOOL_CHILD"); dir != "" {
		childAppend(dir)
		return
	}
	os.Exit(leakcheck.Main(m))
}

// childAppend appends from 8 goroutines forever, printing "<from-index> <seq>" after Append returns.
func childAppend(dir string) {
	s, err := Open(dir, opts())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	var out sync.Mutex
	w := bufio.NewWriter(os.Stdout)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			from := entity.ID(fmt.Sprintf("a/%08x", g+1))
			for i := 0; ; i++ {
				id := fmt.Sprintf("c%d-%d", g, i)
				seq, err := s.Append(msg(id, from, dA))
				if err != nil {
					return
				}
				out.Lock()
				fmt.Fprintf(w, "%d %d %s\n", g, seq, id)
				w.Flush()
				out.Unlock()
			}
		}(g)
	}
	wg.Wait()
}

func TestKillDurability(t *testing.T) {
	dir := tmpDir(t)
	cmd := exec.Command(os.Args[0], "-test.run=NONE")
	cmd.Env = append(os.Environ(), "RSAP_SPOOL_CHILD="+dir)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	type ack struct {
		g   int
		seq uint64
		id  string
	}
	var acked []ack
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 3 {
			continue
		}
		g, _ := strconv.Atoi(f[0])
		seq, _ := strconv.ParseUint(f[1], 10, 64)
		acked = append(acked, ack{g, seq, f[2]})
		if len(acked) == 1500 {
			cmd.Process.Signal(syscall.SIGKILL) // mid-burst; keep draining the pipe
		}
	}
	cmd.Wait()
	if len(acked) < 1500 {
		t.Fatalf("child produced only %d acks", len(acked))
	}
	s := open(t, dir, opts())
	defer s.Close()
	have := map[string]Message{}
	perFrom := map[entity.ID]uint64{}
	for _, m := range s.Pending(dA, 0) {
		if _, dup := have[m.MsgID]; dup {
			t.Fatalf("duplicate %s", m.MsgID)
		}
		have[m.MsgID] = m
		if m.Seq != perFrom[m.From]+1 {
			t.Fatalf("seq gap/disorder for %s: got %d after %d", m.From, m.Seq, perFrom[m.From])
		}
		perFrom[m.From] = m.Seq
	}
	for _, a := range acked {
		m, ok := have[a.id]
		if !ok {
			t.Fatalf("lost acknowledged message %s (seq %d)", a.id, a.seq)
		}
		if m.Seq != a.seq {
			t.Fatalf("%s: seq %d, child saw %d", a.id, m.Seq, a.seq)
		}
	}
	t.Logf("killed child after %d returned appends; %d on disk (extra = in flight at kill)", len(acked), len(have))
	// And the counter continues after the crash.
	seq, err := s.Append(msg("post", entity.ID("a/00000001"), dA))
	if err != nil || seq != perFrom["a/00000001"]+1 {
		t.Fatalf("post-crash seq %d err %v want %d", seq, err, perFrom["a/00000001"]+1)
	}
}

// --- concurrency -------------------------------------------------------------

func TestConcurrent(t *testing.T) {
	base := runtime.NumGoroutine()
	dir := tmpDir(t)
	s := open(t, dir, opts())
	dests := make([]entity.ID, 8)
	for i := range dests {
		dests[i] = entity.ID(fmt.Sprintf("b/%08x", i+1))
	}
	const G, N = 64, 100
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var rwg sync.WaitGroup
	for r := 0; r < 4; r++ {
		rwg.Add(1)
		go func(r int) {
			defer rwg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				d := dests[r%len(dests)]
				for _, m := range s.Pending(d, 20) {
					s.Ack(d, m.MsgID)
				}
				s.Dests()
				s.Stats()
			}
		}(r)
	}
	for g := 0; g < G; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			from := entity.ID(fmt.Sprintf("a/%08x", g+1))
			d := dests[g%len(dests)]
			var last uint64
			for i := 0; i < N; i++ {
				seq, err := s.Append(msg(fmt.Sprintf("g%d-%d", g, i), from, d))
				if err != nil {
					t.Error(err)
					return
				}
				if seq != last+1 {
					t.Errorf("g%d seq %d after %d", g, seq, last)
					return
				}
				last = seq
			}
		}(g)
	}
	wg.Wait()
	close(stop)
	rwg.Wait()
	st := s.Stats()
	if st.Appends != G*N {
		t.Fatalf("appends %d", st.Appends)
	}
	if int(st.Appends-st.Acks) != st.TotalDepth {
		t.Fatalf("appends %d - acks %d != depth %d", st.Appends, st.Acks, st.TotalDepth)
	}
	rem := 0
	for _, d := range dests {
		rem += len(s.Pending(d, 0))
	}
	if rem != st.TotalDepth {
		t.Fatalf("pending %d depth %d", rem, st.TotalDepth)
	}
	s.Close()
	// counters rebuilt on reopen match
	s = open(t, dir, opts())
	if got := s.Stats().TotalDepth; got != rem {
		t.Fatalf("reopen depth %d want %d", got, rem)
	}
	s.Close()
	waitGoroutines(t, base)
}

func waitGoroutines(t *testing.T, base int) {
	t.Helper()
	var n int
	for i := 0; i < 100; i++ {
		runtime.GC()
		if n = runtime.NumGoroutine(); n <= base {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	buf := make([]byte, 1<<16)
	buf = buf[:runtime.Stack(buf, true)]
	t.Fatalf("goroutines %d > baseline %d after Close\n%s", n, base, buf)
}

func TestGoroutinesReturnToBaseline(t *testing.T) {
	base := runtime.NumGoroutine()
	dir := tmpDir(t)
	for i := 0; i < 3; i++ {
		s := open(t, dir, opts())
		s.Append(msg(fmt.Sprint("m", i), fA, dA))
		s.Close()
		d, err := OpenDedup(filepath.Join(dir, "dedup"), DedupOptions{})
		if err != nil {
			t.Fatal(err)
		}
		d.Begin("a", "x")
		d.Close()
	}
	waitGoroutines(t, base)
}

// --- dedup ---------------------------------------------------------------------

func openDedup(t testing.TB, dir string, o DedupOptions) *Dedup {
	t.Helper()
	d, err := OpenDedup(dir, o)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDedupReplay1000(t *testing.T) {
	d := openDedup(t, tmpDir(t), DedupOptions{})
	defer d.Close()
	news := 0
	for i := 0; i < 1000; i++ {
		st, err := d.Begin("a", "msg-1")
		if err != nil {
			t.Fatal(err)
		}
		if st == DedupNew {
			news++
		} else if st != DedupSeen {
			t.Fatalf("unexpected %v", st)
		}
	}
	if news != 1 {
		t.Fatalf("DedupNew %d times", news)
	}
	if err := d.Done("a", "msg-1"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		if st, _ := d.Begin("a", "msg-1"); st != DedupDelivered {
			t.Fatalf("after Done: %v", st)
		}
	}
	if st, _ := d.Begin("b", "msg-1"); st != DedupNew {
		t.Fatalf("other sender must be independent: %v", st)
	}
}

func TestDedupConcurrentSingleNew(t *testing.T) {
	d := openDedup(t, tmpDir(t), DedupOptions{})
	defer d.Close()
	var wg sync.WaitGroup
	var mu sync.Mutex
	news := 0
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if st, _ := d.Begin("a", "same"); st == DedupNew {
					mu.Lock()
					news++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if news != 1 {
		t.Fatalf("news=%d", news)
	}
}

func TestDedupPersistsAndCrashWindow(t *testing.T) {
	dir := tmpDir(t)
	d := openDedup(t, dir, DedupOptions{})
	d.Begin("a", "delivered-one")
	d.Done("a", "delivered-one")
	if st, _ := d.Begin("a", "crashed-before-done"); st != DedupNew {
		t.Fatal(st)
	}
	d.Close() // "crash" before Done
	d = openDedup(t, dir, DedupOptions{})
	defer d.Close()
	if st, _ := d.Begin("a", "delivered-one"); st != DedupDelivered {
		t.Fatalf("Done lost across reopen: %v", st)
	}
	if st, _ := d.Begin("a", "crashed-before-done"); st != DedupSeen {
		t.Fatalf("crash window must give DedupSeen (redeliver), got %v", st)
	}
	d.Done("a", "crashed-before-done")
	if st, _ := d.Begin("a", "crashed-before-done"); st != DedupDelivered {
		t.Fatal(st)
	}
}

func TestDedupPrune(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cur := now
	o := DedupOptions{Window: time.Hour, MaxPerSender: 5, Now: func() time.Time { return cur }}
	d := openDedup(t, tmpDir(t), o)
	defer d.Close()
	// window
	cur = now.Add(-2 * time.Hour)
	d.Begin("a", "old")
	d.Done("a", "old")
	cur = now.Add(-10 * time.Minute)
	d.Begin("a", "recent")
	d.Done("a", "recent")
	cur = now
	d.Prune(now)
	if st, _ := d.Begin("a", "old"); st != DedupNew {
		t.Fatalf("old should be pruned: %v", st)
	}
	if st, _ := d.Begin("a", "recent"); st != DedupDelivered {
		t.Fatalf("recent must stay: %v", st)
	}
	// per-sender cap: 8 for "s", 3 for "t"; all within the window
	for i := 0; i < 8; i++ {
		cur = now.Add(time.Duration(i-30) * time.Second)
		d.Done("s", fmt.Sprint("m", i))
	}
	for i := 0; i < 3; i++ {
		cur = now.Add(time.Duration(i-30) * time.Second)
		d.Done("t", fmt.Sprint("m", i))
	}
	cur = now
	d.Prune(now)
	for i := 0; i < 8; i++ {
		// pre-check without mutating: Begin on a missing id would record it, so query the newest only
		_ = i
	}
	kept := 0
	for i := 0; i < 8; i++ {
		if st, _ := d.Begin("s", fmt.Sprint("m", i)); st == DedupDelivered {
			kept++
			if i < 3 {
				t.Fatalf("oldest m%d kept over newer", i)
			}
		}
	}
	if kept != 5 {
		t.Fatalf("kept %d for s, want 5", kept)
	}
	for i := 0; i < 3; i++ {
		if st, _ := d.Begin("t", fmt.Sprint("m", i)); st != DedupDelivered {
			t.Fatalf("t m%d pruned under the cap: %v", i, st)
		}
	}
}

func TestDedupClosed(t *testing.T) {
	d := openDedup(t, tmpDir(t), DedupOptions{})
	d.Close()
	if _, err := d.Begin("a", "x"); err != ErrDedupClosed {
		t.Fatal(err)
	}
}

// --- throughput / recovery (informational) ------------------------------------------

func TestBigReplay(t *testing.T) {
	if os.Getenv("RSAP_SPOOL_BIG") != "1" {
		t.Skip("set RSAP_SPOOL_BIG=1")
	}
	dir := tmpDir(t)
	s := open(t, dir, opts())
	const n = 1_000_000
	line := make([]byte, 256)
	t0 := time.Now()
	if os.Getenv("RSAP_SPOOL_BIG_VIA_APPEND") == "1" {
		// Slow path (about 9 min on this host): every message through Append with 256 writers.
		var wg sync.WaitGroup
		const W = 256
		for w := 0; w < W; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				from := entity.ID(fmt.Sprintf("a/%08x", w+1))
				for i := w; i < n; i += W {
					m := Message{MsgID: fmt.Sprintf("%d", i), From: from, Dest: entity.ID(fmt.Sprintf("b/%08x", i%100+1)), Line: line}
					if _, err := s.Append(m); err != nil {
						t.Error(err)
						return
					}
				}
			}(w)
		}
		wg.Wait()
	} else {
		// Fast path: same key layout and record encoding, written in big unsynced batches.
		now := time.Now()
		b := s.db.NewBatch()
		for i := 0; i < n; i++ {
			d := entity.ID(fmt.Sprintf("b/%08x", i%100+1))
			m := Message{MsgID: fmt.Sprintf("%d", i), From: entity.ID(fmt.Sprintf("a/%08x", i%256+1)), Dest: d, Seq: uint64(i/256 + 1), Line: line, Enqueued: now}
			var gb [8]byte
			binary.BigEndian.PutUint64(gb[:], uint64(i+1))
			b.Set(mKey(d, uint64(i+1)), encode(&m), nil)
			b.Set(iKey(d, m.MsgID), gb[:], nil)
			if b.Len() > 16<<20 {
				if err := s.db.Apply(b, pebble.NoSync); err != nil {
					t.Fatal(err)
				}
				b = s.db.NewBatch()
			}
		}
		if err := s.db.Apply(b, pebble.Sync); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("built %d messages in %v", n, time.Since(t0))
	s.Close()
	t0 = time.Now()
	s = open(t, dir, opts())
	el := time.Since(t0)
	st := s.Stats()
	s.Close()
	t.Logf("REPLAY of %d messages (256-byte lines): Open took %v (reported %v), depth=%d bytes=%d", n, el, st.ReplayDuration, st.TotalDepth, st.TotalBytes)
	if st.TotalDepth != n {
		t.Fatalf("depth %d", st.TotalDepth)
	}
	if el > 10*time.Second {
		t.Fatalf("replay %v exceeds 10 s target", el)
	}
}

func TestThroughput(t *testing.T) {
	if os.Getenv("RSAP_SPOOL_BENCH") != "1" {
		t.Skip("set RSAP_SPOOL_BENCH=1")
	}
	for _, w := range []int{256, 1024} {
		dir := tmpDir(t)
		s := open(t, dir, opts())
		per := 20000 / w * 4
		if per < 20 {
			per = 20
		}
		lat := make([]time.Duration, w*per)
		line := make([]byte, 256)
		var wg sync.WaitGroup
		t0 := time.Now()
		for g := 0; g < w; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				from := entity.ID(fmt.Sprintf("a/%08x", g+1))
				d := entity.ID(fmt.Sprintf("b/%08x", g%16+1))
				for i := 0; i < per; i++ {
					a := time.Now()
					if _, err := s.Append(Message{MsgID: fmt.Sprintf("%d-%d", g, i), From: from, Dest: d, Line: line}); err != nil {
						t.Error(err)
						return
					}
					lat[g*per+i] = time.Since(a)
				}
			}(g)
		}
		wg.Wait()
		el := time.Since(t0)
		s.Close()
		sortDurations(lat)
		n := len(lat)
		t.Logf("dir=%s in-flight=%d appends=%d in %v = %.0f/s p50=%v p99=%v max=%v", dir, w, n, el.Round(time.Millisecond), float64(n)/el.Seconds(), lat[n/2], lat[n*99/100], lat[n-1])
	}
}

func sortDurations(d []time.Duration) {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
}

// AckMany removes every named message in one commit; unknown ids and repeats are not errors.
func TestAckMany(t *testing.T) {
	s := open(t, tmpDir(t), opts())
	defer s.Close()
	for _, id := range []string{"a", "b", "c"} {
		s.Append(msg(id, fA, dA))
	}
	s.Append(msg("d", fA, dB))
	refs := []AckRef{{Dest: dA, MsgID: "a"}, {Dest: dA, MsgID: "c"}, {Dest: dB, MsgID: "d"}, {Dest: dA, MsgID: "never"}, {Dest: dA, MsgID: "a"}}
	if err := s.AckMany(refs); err != nil {
		t.Fatal(err)
	}
	if err := s.AckMany(nil); err != nil {
		t.Fatal(err)
	}
	st := s.Stats()
	if st.Acks != 3 || st.TotalDepth != 1 || st.Dests[dA].Depth != 1 {
		t.Fatalf("%+v", st)
	}
	if p := s.Pending(dA, 0); len(p) != 1 || p[0].MsgID != "b" {
		t.Fatalf("left: %+v", p)
	}
	if d := s.Dests(); len(d) != 1 || d[0] != dA {
		t.Fatalf("dests %v", d)
	}
}

// Refs from Pending let AckMany delete without reading the records back; the counters and what is
// left must be exactly as with a lookup, also when index hashes collide (then the lookup decides).
func TestAckManyByPendingRefs(t *testing.T) {
	for _, collide := range []bool{false, true} {
		if collide {
			hashFor = func([]byte) uint64 { return 7 }
		}
		s := open(t, tmpDir(t), opts())
		for i := 0; i < 6; i++ {
			s.Append(msg(fmt.Sprintf("m%d", i), fA, dA))
		}
		p := s.Pending(dA, 0)
		var refs []AckRef
		for _, m := range p[:4] {
			if m.gseq == 0 || m.size == 0 {
				t.Fatalf("Pending did not record the position: %+v", m)
			}
			refs = append(refs, m.Ref())
		}
		if err := s.AckMany(refs); err != nil {
			t.Fatal(err)
		}
		st := s.Stats()
		left := s.Pending(dA, 0)
		if st.Acks != 4 || st.Dests[dA].Depth != 2 || len(left) != 2 || left[0].MsgID != "m4" || left[1].MsgID != "m5" {
			t.Fatalf("collide=%v: %+v left %v", collide, st, left)
		}
		var want int64
		for _, m := range left {
			want += m.size
		}
		if st.Dests[dA].Bytes != want {
			t.Fatalf("collide=%v: bytes %d, want %d", collide, st.Dests[dA].Bytes, want)
		}
		// acking the same refs again changes nothing
		if err := s.AckMany(refs); err != nil || s.Stats().Acks != 4 {
			t.Fatalf("second AckMany: %v %+v", err, s.Stats())
		}
		s.Close()
		hashFor = nil
	}
}

// A ref for a message already acked must not touch another message that now holds the same index
// hash: the lookup decides, and finds nothing.
func TestAckManyStaleRefUnderCollision(t *testing.T) {
	hashFor = func([]byte) uint64 { return 7 }
	defer func() { hashFor = nil }()
	s := open(t, tmpDir(t), opts())
	defer s.Close()
	s.Append(msg("old", fA, dA))
	stale := s.Pending(dA, 0)[0].Ref()
	if err := s.AckMany([]AckRef{stale}); err != nil {
		t.Fatal(err)
	}
	s.Append(msg("new", fA, dA)) // the only live message with hash 7, at a new position
	if err := s.AckMany([]AckRef{stale}); err != nil {
		t.Fatal(err)
	}
	if st := s.Stats(); st.Acks != 1 || st.Dests[dA].Depth != 1 {
		t.Fatalf("a stale ref changed the queue: %+v", st)
	}
	if err := s.AckMany([]AckRef{s.Pending(dA, 0)[0].Ref()}); err != nil || s.Stats().TotalDepth != 0 {
		t.Fatalf("the live message could not be acked: %v %+v", err, s.Stats())
	}
}

func TestDestsWhere(t *testing.T) {
	s := open(t, tmpDir(t), opts())
	defer s.Close()
	s.Append(msg("a", fA, dA))
	s.Append(msg("b", fA, dB))
	s.Ack(dB, "b")
	got := s.DestsWhere(func(entity.ID) bool { return true })
	if len(got) != 1 || got[0] != dA {
		t.Fatalf("all with pending: %v", got)
	}
	if got := s.DestsWhere(func(d entity.ID) bool { return d != dA }); len(got) != 0 {
		t.Fatalf("filtered: %v", got)
	}
}

// SetMinFreeDisk changes the floor of a running spool (`rsap config reload`, spool.min_free).
func TestSetMinFreeDisk(t *testing.T) {
	o := Options{MinFreeDisk: 1000, FreeDisk: func(string) (uint64, error) { return 5000, nil }}
	s := open(t, tmpDir(t), o)
	defer s.Close()
	if _, err := s.Append(msg("a", fA, dA)); err != nil {
		t.Fatal(err)
	}
	s.SetMinFreeDisk(6000)
	if got := s.MinFreeDisk(); got != 6000 {
		t.Fatalf("floor = %d", got)
	}
	if _, err := s.Append(msg("b", fA, dA)); err != ErrDiskLow {
		t.Fatalf("append under the raised floor: %v", err)
	}
	s.SetMinFreeDisk(0) // the default, 512 MiB
	if got := s.MinFreeDisk(); got != 512<<20 {
		t.Fatalf("default floor = %d", got)
	}
}
