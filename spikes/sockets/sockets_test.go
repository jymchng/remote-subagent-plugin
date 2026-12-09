// Spike W0-2: can one daemon hold 10,000 eager peer sockets? (PRD-03 P03-R8, PRD-19)
//
// Each socket is a unix listener with one accept goroutine. We measure creation time,
// RSS growth, fd use, and the latency of a message to a random socket once all exist.
package sockets

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func rssKiB() int {
	b, _ := os.ReadFile("/proc/self/status")
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "VmRSS:") {
			f := strings.Fields(l)
			n, _ := strconv.Atoi(f[1])
			return n
		}
	}
	return 0
}

func raiseNoFile(t *testing.T) uint64 {
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	lim.Cur = lim.Max
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	return lim.Cur
}

func TestEagerPeerSockets(t *testing.T) {
	cur := raiseNoFile(t)
	t.Logf("RLIMIT_NOFILE=%d", cur)
	for _, n := range []int{1000, 10000} {
		n := n
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			if uint64(n)+200 > cur {
				t.Skipf("fd limit %d too low", cur)
			}
			dir, err := os.MkdirTemp("/tmp", "peers")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			runtime.GC()
			rss0 := rssKiB()
			g0 := runtime.NumGoroutine()

			lns := make([]net.Listener, n)
			var wg sync.WaitGroup
			got := make(chan string, 4096)
			start := time.Now()
			for i := 0; i < n; i++ {
				p := filepath.Join(dir, fmt.Sprintf("m%02d-%08x.sock", i%50, i))
				ln, err := net.Listen("unix", p)
				if err != nil {
					t.Fatalf("listen #%d: %v", i, err)
				}
				lns[i] = ln
				wg.Add(1)
				go func(ln net.Listener) {
					defer wg.Done()
					for {
						c, err := ln.Accept()
						if err != nil {
							return
						}
						go func() {
							defer c.Close()
							line, _ := bufio.NewReader(c).ReadString('\n')
							got <- line
						}()
					}
				}(ln)
			}
			create := time.Since(start)
			runtime.GC()
			rss1 := rssKiB()
			t.Logf("create %d sockets: %v (%.1f us each)", n, create, float64(create.Microseconds())/float64(n))
			t.Logf("RSS +%d KiB (%.2f KiB/socket), goroutines +%d", rss1-rss0, float64(rss1-rss0)/float64(n), runtime.NumGoroutine()-g0)

			// latency: dial a socket, write a line, wait for the accept goroutine to read it
			const probes = 2000
			lat := make([]time.Duration, 0, probes)
			for i := 0; i < probes; i++ {
				p := lns[(i*7919)%n].Addr().String()
				t0 := time.Now()
				c, err := net.Dial("unix", p)
				if err != nil {
					t.Fatal(err)
				}
				c.Write([]byte("hello\n"))
				c.Close()
				<-got
				lat = append(lat, time.Since(t0))
			}
			sort.Slice(lat, func(a, b int) bool { return lat[a] < lat[b] })
			t.Logf("dial+write+read latency p50=%v p99=%v max=%v", lat[probes/2], lat[probes*99/100], lat[probes-1])

			// teardown time (entity removal must complete within 2 s, P03-R6)
			t0 := time.Now()
			for _, ln := range lns {
				ln.Close()
			}
			wg.Wait()
			t.Logf("close %d sockets: %v", n, time.Since(t0))
		})
	}
}

// Lazy alternative: only the path exists (bound, not yet accepted by a goroutine).
// With net.Listen the netpoller registers the fd, but no goroutine is parked until
// Accept. This measures the cost of NOT having accept goroutines.
func TestBoundWithoutAcceptGoroutines(t *testing.T) {
	cur := raiseNoFile(t)
	n := 10000
	if uint64(n)+200 > cur {
		t.Skip("fd limit too low")
	}
	dir, _ := os.MkdirTemp("/tmp", "peers")
	defer os.RemoveAll(dir)
	runtime.GC()
	rss0 := rssKiB()
	g0 := runtime.NumGoroutine()
	lns := make([]net.Listener, n)
	for i := range lns {
		ln, err := net.Listen("unix", filepath.Join(dir, fmt.Sprintf("%08x.sock", i)))
		if err != nil {
			t.Fatal(err)
		}
		lns[i] = ln
	}
	runtime.GC()
	t.Logf("bound-only: RSS +%d KiB, goroutines +%d", rssKiB()-rss0, runtime.NumGoroutine()-g0)
	for _, ln := range lns {
		ln.Close()
	}
}
