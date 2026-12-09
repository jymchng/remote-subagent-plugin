package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

func pct(d []time.Duration, p float64) time.Duration {
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[int(float64(len(s)-1)*p)]
}

// cpuNow is the process CPU time (user+system, all threads) so far. A benchmark reports the
// difference per operation: unlike wall clock it does not grow when the host is overloaded
// and the process merely waits for a core, so it is the figure that says what the code costs.
func cpuNow() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

const hookBody = `{"hook_event_name":"PreToolUse","tool_name":"Agent","tool_input":{"subagent_type":"general-purpose","description":"x","prompt":"t"}}`

// s1Client returns a function that makes one non-matching hook call and reports how long it
// took. The client keeps its connection alive, like Claude Code's.
func s1Client(t testing.TB, url, token string) func() time.Duration {
	cl := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 4}}
	return func() time.Duration {
		req, _ := http.NewRequest("POST", url, strings.NewReader(hookBody))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Content-Type", "application/json")
		t0 := time.Now()
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return time.Since(t0)
	}
}

// s2Sender returns a function that sends one line to a peer socket the way Claude's
// SendMessage does (dial, one line, close) and reports how long until the destination
// session's socket had read it.
//
// lines are used round robin. The router rate-limits each SENDER (200 messages/s, burst 400),
// so one sender going as fast as the path allows would see its messages dropped as busy; a
// benchmark of the path rather than of the limiter therefore rotates over many senders.
func s2Sender(t testing.TB, sock string, lines []string, got <-chan string) func() time.Duration {
	i := 0
	return func() time.Duration {
		line := lines[i%len(lines)]
		i++
		t0 := time.Now()
		sendNoWait(t, sock, line)
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("message lost")
		}
		return time.Since(t0)
	}
}

// floorSession is a bare listener that does what the fake session does and nothing else:
// the same dial+write+close, with RSAP out of the path. Its latency is the host's floor for
// the S2 pattern (two process-local handoffs through the kernel).
func floorSession(t testing.TB, path string) <-chan string {
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	lines := make(chan string, 64)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					lines <- sc.Text()
				}
			}()
		}
	}()
	return lines
}

// benchRig starts a daemon for a benchmark (newRig wants a *testing.T) and registers two
// idle background sessions directly in the registry, with the second one's messaging socket
// served by a bare listener. It returns the destination's peer socket, a line from the
// first session to it, and the channel the destination reads lines from.
func benchRig(tb testing.TB) (d *Daemon, peer string, lines []string, got <-chan string) {
	root, err := os.MkdirTemp("/tmp", "dmb")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { os.RemoveAll(root) })
	for _, p := range []string{"st", "ch", "w"} {
		os.MkdirAll(filepath.Join(root, p), 0o755)
	}
	d, err = New(Config{
		Machine: "mach1", Home: filepath.Join(root, "h"), ClaudeBin: fakeBin, ClaudeHome: filepath.Join(root, "ch"),
		WorkDir: filepath.Join(root, "w"), HookAddr: "127.0.0.1:0", NoDiscover: true,
		SpawnerConfig: func(c *spawn.Config) { c.Guard = func() error { return nil } },
	})
	if err != nil {
		tb.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(d.Close)
	mk := func(short string) entity.Entity {
		id, _ := entity.MakeID("mach1", short)
		e := entity.Entity{ID: id, Machine: "mach1", Alias: "lat-" + short, Role: entity.RoleBG,
			Status: entity.StatusIdle, Socket: filepath.Join(root, short+".sock"), SessionID: short + "-0000-0000-0000-000000000000"}
		if err := d.Registry.Put(e); err != nil {
			tb.Fatal(err)
		}
		return e
	}
	b := mk("bbbbbbbb")
	for i := 0; i < 256; i++ { // many senders: see s2Sender
		a := mk(fmt.Sprintf("%08x", 0xa0000000+i))
		lines = append(lines, crossLine("uds:"+a.Socket, "lat-a", "ping"))
	}
	got = floorSession(tb, b.Socket)
	peer = d.Peers.SocketFor(b)
	for dl := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(peer); err == nil {
			break
		}
		if time.Now().After(dl) {
			tb.Fatal("peer socket never appeared")
		}
	}
	return d, peer, lines, got
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil && v > 0 {
		return v
	}
	return def
}

func report(t *testing.T, name string, d []time.Duration, cpu time.Duration, target time.Duration) (p50, p99 time.Duration) {
	p50, p99 = pct(d, .5), pct(d, .99)
	t.Logf("%-34s n=%d p50=%v p90=%v p99=%v p99.9=%v max=%v  cpu/op=%v  (GOMAXPROCS=%d)",
		name, len(d), p50, pct(d, .9), p99, pct(d, .999), pct(d, 1), cpu/time.Duration(len(d)), runtime.GOMAXPROCS(0))
	return
}

// S1 (PRD-19): hook round trip for a call that is not ours, through the whole daemon over
// loopback HTTP. S2: same-machine message from ingress on a peer socket to the line landing
// in the destination session's socket. Both are LOGGED always; set RSAP_LATENCY_STRICT=1 to
// fail on a miss. This host is shared and heavily loaded, so a miss here does not by itself
// say the target is unreachable (prds/WAVE1.md). Each is reported next to a "floor": the
// same client and the same kind of server with RSAP's work taken out (a handler that writes
// "{}", a listener that reads one line). The floor is what the scheduler alone costs; RSAP's
// share is the difference. RSAP_LATENCY_N overrides the sample counts.
func TestLatencyS1S2(t *testing.T) {
	r := newRig(t, nil)
	strict := envBool("RSAP_LATENCY_STRICT")
	n1, n2 := envInt("RSAP_LATENCY_N", 3000), envInt("RSAP_LATENCY_N", 3000)/3

	// --- S1 ---------------------------------------------------------------------------
	run := func(one func() time.Duration, n int) ([]time.Duration, time.Duration) {
		for i := 0; i < 200; i++ {
			one() // warm up keep-alive
		}
		out := make([]time.Duration, n)
		c0 := cpuNow()
		for i := range out {
			out[i] = one()
		}
		return out, cpuNow() - c0
	}
	fl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, "{}")
	}))
	defer fl.Close()
	d, c := run(s1Client(t, fl.URL, ""), n1)
	report(t, "S1 floor (bare net/http handler)", d, c, 0)
	d, c = run(s1Client(t, r.d.HookURL(), string(r.d.Token())), n1)
	_, p99 := report(t, "S1 hook round trip (RSAP)", d, c, 5*time.Millisecond)
	if strict && p99 >= 5*time.Millisecond {
		t.Errorf("S1 missed: p99=%v", p99)
	}

	// --- S2 ---------------------------------------------------------------------------
	_, a := r.spawnVia("lat-a")
	_, b := r.spawnVia("lat-b")
	line := crossLine("uds:"+a.Socket, "lat-a", "ping")
	lines := []string{line}
	for i := 0; i < 255; i++ { // many senders, see s2Sender
		lines = append(lines, crossLine(fmt.Sprintf("uds:/nonexistent/sender-%d.sock", i), "x", "ping"))
	}
	floorSock := r.root + "/floor.sock"
	fgot := floorSession(t, floorSock)
	d, c = run(s2Sender(t, floorSock, lines, fgot), n2)
	report(t, "S2 floor (dial+write+close, no RSAP)", d, c, 0)
	os.Remove(b.Socket)
	bgot := floorSession(t, b.Socket) // not listenSession: that allocates a 1 MiB scan buffer per connection
	d, c = run(s2Sender(t, r.d.Peers.SocketFor(b), lines, bgot), n2)
	_, p99 = report(t, "S2 peer socket -> session socket", d, c, 2*time.Millisecond)
	if strict && p99 >= 2*time.Millisecond {
		t.Errorf("S2 missed: p99=%v", p99)
	}
}

// BenchmarkS1Hook is S1 as a benchmark: ns/op is wall clock per call, cpu-ns/op is the
// process CPU time per call (client included, since both live in this process), and p50-ns
// and p99-ns are latency percentiles over the b.N calls.
func BenchmarkS1Hook(b *testing.B) {
	d, _, _, _ := benchRig(b)
	one := s1Client(b, d.HookURL(), string(d.Token()))
	for i := 0; i < 200; i++ {
		one()
	}
	ds := make([]time.Duration, 0, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	c0 := cpuNow()
	for i := 0; i < b.N; i++ {
		ds = append(ds, one())
	}
	cpu := cpuNow() - c0
	b.StopTimer()
	b.ReportMetric(float64(cpu.Nanoseconds())/float64(b.N), "cpu-ns/op")
	b.ReportMetric(float64(pct(ds, .5).Nanoseconds()), "p50-ns")
	b.ReportMetric(float64(pct(ds, .99).Nanoseconds()), "p99-ns")
}

// BenchmarkS2Peer is S2 as a benchmark; see BenchmarkS1Hook for the metrics. Its allocs/op
// include the sender and the receiving socket of this test, which are not RSAP's.
func BenchmarkS2Peer(b *testing.B) {
	_, peer, lines, got := benchRig(b)
	one := s2Sender(b, peer, lines, got)
	for i := 0; i < 200; i++ {
		one()
	}
	ds := make([]time.Duration, 0, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	c0 := cpuNow()
	for i := 0; i < b.N; i++ {
		ds = append(ds, one())
	}
	cpu := cpuNow() - c0
	b.StopTimer()
	b.ReportMetric(float64(cpu.Nanoseconds())/float64(b.N), "cpu-ns/op")
	b.ReportMetric(float64(pct(ds, .5).Nanoseconds()), "p50-ns")
	b.ReportMetric(float64(pct(ds, .99).Nanoseconds()), "p99-ns")
}

// An unsolicited message from a background session to a foreground one it was not asked
// anything by (D7: background -> foreground), where the foreground session was NOT spawned
// by RSAP: it is only known because discovery registered it.
func TestUnsolicitedBackgroundToForeground(t *testing.T) {
	r := newRig(t, nil)
	_, bg := r.spawnVia("reporter")

	// A foreground session that RSAP did not spawn, as discovery would register it.
	id, _ := entity.MakeID("mach1", "f00dcafe")
	sockDir := r.root + "/fgsock"
	fg := entity.Entity{ID: id, Machine: "mach1", Alias: "mach1-proj-f00d", Role: entity.RoleFG,
		Status: entity.StatusBusy, Socket: sockDir + ".sock", SessionID: "f00dcafe-0000-0000-0000-000000000000"}
	if err := r.d.Registry.Put(fg); err != nil {
		t.Fatal(err)
	}
	sfg := listenSession(t, fg)

	// the background session writes to the foreground's peer socket, found in `rsap ls` / SessionStart
	peerFG := r.d.Peers.SocketFor(fg)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := statSock(peerFG); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	sendNoWait(t, peerFG, crossLine("uds:"+bg.Socket, "reporter", "task finished: 42 tests pass"))
	var m struct {
		From    string `json:"from"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(sfg.next(t)), &m); err != nil {
		t.Fatal(err) // decode first: the line is JSON, so "<" may be escaped as \u003c
	}
	want := "uds:" + r.d.Peers.SocketFor(bg)
	if m.From != want || !strings.Contains(m.Message.Content, `from="`+want+`"`) ||
		!strings.Contains(m.Message.Content, "task finished: 42 tests pass") {
		t.Fatalf("foreground got from=%q content=%q, want from %q", m.From, m.Message.Content, want)
	}
}

func envBool(k string) bool { return os.Getenv(k) == "1" }

func statSock(p string) (os.FileInfo, error) { return os.Stat(p) }

// sendNoWait writes one line to a peer socket and closes, like Claude's own SendMessage.
func sendNoWait(t testing.TB, sock, line string) {
	t.Helper()
	c, err := net.DialTimeout("unix", sock, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", sock, err)
	}
	if _, err := c.Write([]byte(line + "\n")); err != nil {
		t.Fatal(err)
	}
	c.Close()
}
