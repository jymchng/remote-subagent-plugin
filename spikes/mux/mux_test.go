// Spike W0-3: yamux vs a minimal in-tree multiplexer (PRD-06).
//
// The decisive question is not raw throughput but head-of-line behaviour: when a BULK
// stream saturates the link, does a small CTRL round trip stay fast (PRD-06 P06-R5:
// CTRL p99 < 20 ms)? yamux has no stream priorities, so we measure it as shipped.
package mux

import (
	"io"
	"net"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

func pipePair(t testing.TB) (net.Conn, net.Conn) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ch := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); ch <- c }()
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return c1, <-ch
}

func pct(d []time.Duration, p float64) time.Duration {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	return d[int(float64(len(d)-1)*p)]
}

// echo server: every stream echoes what it reads.
func serve(s *yamux.Session) {
	for {
		st, err := s.Accept()
		if err != nil {
			return
		}
		go func() { io.Copy(st, st); st.Close() }()
	}
}

func TestYamuxSmallRoundTripUnderBulk(t *testing.T) {
	c1, c2 := pipePair(t)
	cfg := yamux.DefaultConfig()
	cfg.MaxStreamWindowSize = 4 << 20
	cfg.LogOutput = io.Discard
	cli, err := yamux.Client(c1, cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := yamux.Server(c2, cfg)
	if err != nil {
		t.Fatal(err)
	}
	go serve(srv)
	defer cli.Close()

	measure := func(label string, bulk bool) {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		if bulk {
			// 4 parallel bulk writers saturating the link, readers drain the echo
			for i := 0; i < 4; i++ {
				st, err := cli.Open()
				if err != nil {
					t.Fatal(err)
				}
				wg.Add(2)
				go func() { defer wg.Done(); io.Copy(io.Discard, st) }()
				go func() {
					defer wg.Done()
					buf := make([]byte, 64<<10)
					for {
						select {
						case <-stop:
							st.Close()
							return
						default:
						}
						if _, err := st.Write(buf); err != nil {
							return
						}
					}
				}()
			}
			time.Sleep(200 * time.Millisecond)
		}
		ctl, err := cli.Open()
		if err != nil {
			t.Fatal(err)
		}
		msg := []byte("ping\n")
		rb := make([]byte, len(msg))
		var lat []time.Duration
		for i := 0; i < 2000; i++ {
			t0 := time.Now()
			ctl.Write(msg)
			if _, err := io.ReadFull(ctl, rb); err != nil {
				t.Fatal(err)
			}
			lat = append(lat, time.Since(t0))
		}
		close(stop)
		ctl.Close()
		wg.Wait()
		t.Logf("%-14s small RTT p50=%v p99=%v p99.9=%v max=%v", label, pct(lat, .5), pct(lat, .99), pct(lat, .999), pct(lat, 1))
	}
	measure("idle link", false)
	measure("bulk-saturated", true)
}

func BenchmarkYamuxSmallMessages(b *testing.B) {
	c1, c2 := pipePair(b)
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cli, _ := yamux.Client(c1, cfg)
	srv, _ := yamux.Server(c2, cfg)
	go serve(srv)
	defer cli.Close()
	st, _ := cli.Open()
	msg := make([]byte, 1024)
	rb := make([]byte, 1024)
	b.SetBytes(1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st.Write(msg)
		io.ReadFull(st, rb)
	}
}
