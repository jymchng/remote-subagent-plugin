//go:build linux

package discover

import (
	"context"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// 1000 session files, all live (fake /proc tree, one real listening socket). P10-R9 wants
// a scan of 1,000 files under 50 ms.
func benchEnv(tb testing.TB, n int) *env {
	home, err := os.MkdirTemp("/tmp", "rsb")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { os.RemoveAll(home) })
	e := newEnvAt(tb, home)
	// Sockets are served by another process. One socket per session would be 1000 listeners;
	// 250 are shared four ways, which costs the scanner exactly the same per probe.
	socks := startHelper(tb, home, 250)
	proc := fakeProc(tb, n, 100000)
	e.sc.cfg.ProcRoot = proc
	for i := 0; i < n; i++ {
		b := []byte(`{"pid":` + strconv.Itoa(100000+i) + `,"sessionId":"` + hexID(i) + `","cwd":"/work/proj` + strconv.Itoa(i) +
			`","startedAt":1796608716893,"procStart":"777","version":"2.1.336","peerProtocol":1,"peerFeatures":["notify_idle","reply_across_default_dirs","artifact_yield"],"kind":"bg","entrypoint":"cli","pidDomain":"linux:770934f37dd987353b64d80bc7b5034f:pid:[4026531836]","messagingSocketPath":"` + socks[i%250] + `","name":"s` + strconv.Itoa(i) + `","status":"idle","updatedAt":1796724623695}`)
		if err := os.WriteFile(filepath.Join(e.dir, strconv.Itoa(100000+i)+".json"), b, 0o600); err != nil {
			tb.Fatal(err)
		}
	}
	return e
}

// BenchmarkScan1000Cold is the first scan: every file is read and parsed, every socket
// probed, 1000 entities registered.
func BenchmarkScan1000Cold(b *testing.B) {
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		e := benchEnv(b, 1000)
		b.StartTimer()
		if err := e.sc.ScanOnce(context.Background()); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		if e.reg.Snapshot().Len() != 1000 {
			b.Fatalf("registered %d", e.reg.Snapshot().Len())
		}
	}
}

// BenchmarkScan1000Poll is a steady-state poll (what the 1 s loop costs): nothing changed,
// files are served from the (mtime,size) cache, sockets re-probed every scan (worst case).
func BenchmarkScan1000Poll(b *testing.B) {
	e := benchEnv(b, 1000)
	e.sc.ScanOnce(context.Background())
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.clock.Advance(time.Second)
		if err := e.sc.ScanOnce(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkScan1000PollDefaultProbe is the same with the default 5 s probe interval.
func BenchmarkScan1000PollDefaultProbe(b *testing.B) {
	e := benchEnv(b, 1000)
	e.sc.cfg.ProbeEvery = DefaultProbeEvery
	e.sc.ScanOnce(context.Background())
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.clock.Advance(time.Second)
		if err := e.sc.ScanOnce(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkScan1000NoProbe isolates the file-system cost: no socket is probed after the
// first scan (ProbeEvery is an hour).
func BenchmarkScan1000NoProbe(b *testing.B) {
	e := benchEnv(b, 1000)
	e.sc.cfg.ProbeEvery = time.Hour
	e.sc.ScanOnce(context.Background())
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.clock.Advance(time.Second)
		if err := e.sc.ScanOnce(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkScan1000NoProbeWorkers(b *testing.B) {
	for _, w := range []int{1, 4, 8, 16, 32, 64} {
		b.Run(strconv.Itoa(w), func(b *testing.B) {
			e := benchEnv(b, 1000)
			e.sc.cfg.ProbeEvery = time.Hour
			e.sc.cfg.Workers = w
			e.sc.ScanOnce(context.Background())
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				e.clock.Advance(time.Second)
				e.sc.ScanOnce(context.Background())
			}
		})
	}
}

// BenchmarkScan1000ColdReuse is the cold scan (new Scanner, empty registry, nothing
// cached) over a fixture built once, so setup does not dominate the profile.
func BenchmarkScan1000ColdReuse(b *testing.B) {
	e := benchEnv(b, 1000)
	cfg := e.sc.cfg
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cfg.Registry = registry.New("m1")
		sc, _ := New(cfg)
		if err := sc.ScanOnce(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkTick1000Idle is what the 1 s tick costs with the watch active and nothing
// changed: no directory read, a pid check per session every AliveEvery, a full check every
// ProbeEvery (both staggered). Compare with BenchmarkScan1000PollDefaultProbe, the tick
// before the watch.
func BenchmarkTick1000Idle(b *testing.B) {
	e := benchEnv(b, 1000)
	e.sc.cfg.ProbeEvery, e.sc.cfg.AliveEvery = DefaultProbeEvery, DefaultAliveEvery
	e.sc.ScanOnce(context.Background())
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.clock.Advance(time.Second)
		if err := e.sc.scan(context.Background(), false, nil); err != nil {
			b.Fatal(err)
		}
	}
}
