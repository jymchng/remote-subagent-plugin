package main

// `loadtest daemon`: one real RSAP daemon (internal/daemon, the code `rsap serve` runs) in its
// own process, with two additions for the load test: every mesh link is dialled through the
// network shaper, and the process writes CPU, heap, mutex and block profiles when it stops
// (P19-R7).

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"sync"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/mesh"
)

func runDaemon(args []string) error {
	fs := newFlags("daemon")
	machine := fs.String("machine", "", "machine name")
	home := fs.String("home", "", "RSAP_HOME")
	claudeHome := fs.String("claude-home", "", "the machine's ~/.claude")
	claudeBin := fs.String("claude", "", "stub claude binary")
	shape := fs.String("shape", "", "shape file (JSON), polled")
	prof := fs.String("profiles", "", "directory for profiles written at exit")
	traces := fs.String("trace", "", "directory for an execution trace of the idle sample (SIGUSR1 starts and ends it); without profiles")
	discover := fs.Duration("discover", time.Second, "discovery interval")
	maxEnt := fs.Int("max-entities", 1000000, "registry limit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if l, err := daemon.RaiseNoFile(); err != nil || !l.Enough() {
		fmt.Fprintf(os.Stderr, "loadtest daemon %s: %v %v\n", *machine, l, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sh := NewShaper(*machine, *shape)
	if *prof != "" { // polling wakes the daemon: not while wake-ups are counted
		go sh.Run(ctx)
	}

	var cpuFile *os.File
	if *prof != "" {
		_ = os.MkdirAll(*prof, 0o755)
		runtime.SetMutexProfileFraction(100)
		runtime.SetBlockProfileRate(int(100 * time.Microsecond))
		f, err := os.Create(filepath.Join(*prof, *machine+".cpu.pprof"))
		if err == nil && pprof.StartCPUProfile(f) == nil {
			cpuFile = f
		}
	}
	lf, err := os.OpenFile(filepath.Join(*home, "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	cfg := daemon.Config{
		Machine: *machine, Home: *home,
		ClaudeBin: *claudeBin, ClaudeHome: *claudeHome,
		HookAddr:      "127.0.0.1:0",
		MaxEntities:   *maxEnt,
		DiscoverEvery: *discover,
		Logger:        slog.New(readyAndWarn{slog.NewTextHandler(lf, &slog.HandlerOptions{Level: slog.LevelInfo})}),
		MeshLink: func(c *mesh.Config) {
			c.LinkOptions.Dialer = sh.Dial
		},
	}
	d, err := daemon.New(cfg)
	if err != nil {
		return err
	}
	if err := d.Start(context.Background()); err != nil {
		d.Close()
		return err
	}
	go serveDebug(filepath.Join(*home, "lt-debug.sock"))
	var mu sync.Mutex // guards cpuFile once the rotation goroutine runs
	if *traces != "" {
		_ = os.MkdirAll(*traces, 0o755)
		go traceOnSignal(filepath.Join(*traces, *machine+".trace"))
	} else if cpuFile == nil {
		signal.Ignore(syscall.SIGUSR1)
	}
	if cpuFile != nil {
		// SIGUSR1 starts the next CPU profile segment, so a scenario (idle) gets a profile of
		// its own window: <machine>.cpu.pprof, then .cpu.idle.pprof, then .cpu.after-idle.pprof.
		usr := make(chan os.Signal, 1)
		signal.Notify(usr, syscall.SIGUSR1)
		segs := []string{"idle", "after-idle"}
		go func() {
			for range usr {
				mu.Lock()
				if len(segs) > 0 {
					f, err := os.Create(filepath.Join(*prof, *machine+".cpu."+segs[0]+".pprof"))
					segs = segs[1:]
					if err == nil {
						pprof.StopCPUProfile()
						cpuFile.Close()
						cpuFile = f
						_ = pprof.StartCPUProfile(f)
					}
				}
				mu.Unlock()
			}
		}()
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	done := make(chan struct{})
	go func() { d.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
	mu.Lock() // no rotation while the final profile is written
	defer mu.Unlock()
	if cpuFile != nil {
		pprof.StopCPUProfile()
		cpuFile.Close()
		for _, p := range []string{"heap", "mutex", "block", "goroutine"} {
			if f, err := os.Create(filepath.Join(*prof, *machine+"."+p+".pprof")); err == nil {
				_ = pprof.Lookup(p).WriteTo(f, 0)
				f.Close()
			}
		}
	}
	return nil
}

// traceOnSignal records what runs between two SIGUSR1: every goroutine that wakes, and why.
func traceOnSignal(path string) {
	usr := make(chan os.Signal, 1)
	signal.Notify(usr, syscall.SIGUSR1)
	<-usr
	f, err := os.Create(path)
	if err != nil {
		return
	}
	defer f.Close()
	if trace.Start(f) == nil {
		<-usr
		trace.Stop()
	}
}

// serveDebug answers every connection with one JSON line: goroutines and Go heap figures, so
// the soak can watch for goroutine growth in the daemon process.
func serveDebug(path string) {
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		b, _ := json.Marshal(debugInfo{Goroutines: runtime.NumGoroutine(), HeapInuse: ms.HeapInuse, Sys: ms.Sys})
		c.Write(append(b, '\n'))
		c.Close()
	}
}

type debugInfo struct {
	Goroutines int    `json:"goroutines"`
	HeapInuse  uint64 `json:"heap_inuse"`
	Sys        uint64 `json:"sys"`
}

// readyAndWarn passes warnings and errors, and the one "daemon ready" line with the start
// phases (S11), but not the daemon's other informational lines.
type readyAndWarn struct{ slog.Handler }

func (h readyAndWarn) Handle(ctx context.Context, r slog.Record) error {
	if r.Level < slog.LevelWarn && r.Message != "daemon ready" && r.Message != "discovery settled" {
		return nil
	}
	return h.Handler.Handle(ctx, r)
}

func (h readyAndWarn) WithAttrs(as []slog.Attr) slog.Handler {
	return readyAndWarn{h.Handler.WithAttrs(as)}
}

func (h readyAndWarn) WithGroup(n string) slog.Handler { return readyAndWarn{h.Handler.WithGroup(n)} }
