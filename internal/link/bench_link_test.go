package link

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// benchInject returns the injected extra work in percent for the named benchmark, from
// RSAP_BENCH_INJECT="<name>=<percent>". It exists only so CI can prove that the benchmark
// gate fails on a real regression (P19 acceptance: an injected 20% slowdown must fail).
func benchInject(name string) int {
	v := os.Getenv("RSAP_BENCH_INJECT")
	if len(v) <= len(name) || v[:len(name)] != name || v[len(name)] != '=' {
		return 0
	}
	n, _ := strconv.Atoi(v[len(name)+1:])
	return n
}

// BenchmarkFrameEncode is the writer-side cost of one 1 KiB MSG frame: encode into a pooled
// buffer and return it to the pool, as the writer does after the socket write. Hot path
// (P02-R5): 0 allocs/op.
func BenchmarkFrameEncode(b *testing.B) {
	body := make([]byte, 1024)
	extra := benchInject("FrameEncode")
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for i := 0; i < b.N; i++ {
		bp, err := encodeFrame(meshproto.ClassMsg, 0, uint64(i), "msg.deliver", body)
		if err != nil {
			b.Fatal(err)
		}
		putBuf(bp)
		if extra > 0 && i%100 < extra { // CI self-test only: extra% more encodes
			bp, _ = encodeFrame(meshproto.ClassMsg, 0, uint64(i), "msg.deliver", body)
			putBuf(bp)
		}
	}
}

// BenchmarkFrameDecode is the reader-side cost of one 1 KiB frame with a link's persistent
// decoder. One allocation per frame is the contract: the payload belongs to the receiver
// (Frame.Body may be kept by a handler), so it cannot come from a pool.
func BenchmarkFrameDecode(b *testing.B) {
	body := make([]byte, 1024)
	bp, _ := encodeFrame(meshproto.ClassMsg, 0, 7, "msg.deliver", body)
	one := append([]byte(nil), *bp...)
	const batch = 256
	stream := bytes.Repeat(one, batch)
	r := bytes.NewReader(stream)
	var d frameDecoder
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for i := 0; i < b.N; i++ {
		if i%batch == 0 {
			r.Reset(stream)
		}
		f, err := d.decode(r)
		if err != nil || len(f.Body) != len(body) {
			b.Fatal(err)
		}
	}
}

// BenchmarkLinkMsg1KiB is P19-R2: a loopback link pair carrying 1 KiB MSG frames from 4
// senders, reporting msgs/s and one-way latency percentiles (send to handler start). The
// bulk10 variants add a BULK sender of 64 KiB frames paced to about 10% of the bytes.
// "max" sends as fast as the link takes frames (throughput; latency there is queueing in the
// 8,192-frame class queue). "paced" offers 20,000 msgs/s, below saturation, so its latency
// is the link's own.
func BenchmarkLinkMsg1KiB(b *testing.B) {
	b.Run("max/bulk0", func(b *testing.B) { benchLinkMsg(b, false, 0) })
	b.Run("max/bulk10", func(b *testing.B) { benchLinkMsg(b, true, 0) })
	b.Run("paced/bulk0", func(b *testing.B) { benchLinkMsg(b, false, 20000) })
	b.Run("paced/bulk10", func(b *testing.B) { benchLinkMsg(b, true, 20000) })
}

func benchLinkMsg(b *testing.B, bulk bool, rate int) {
	p := newPair(b)
	a, srv := p.connect(b, optsFor("alpha"), optsFor("bravo"))
	var got atomic.Int64
	n := b.N
	lat := make([]int64, n)
	srv.Handle("m", func(_ context.Context, body []byte) ([]byte, error) {
		i := got.Add(1) - 1
		if i < int64(len(lat)) {
			lat[i] = time.Now().UnixNano() - int64(binary.BigEndian.Uint64(body))
		}
		return nil, nil
	})
	srv.Handle("bulk", func(context.Context, []byte) ([]byte, error) { return nil, nil })
	var msgBytes, bulkBytes atomic.Int64
	stop := make(chan struct{})
	var bwg sync.WaitGroup
	if bulk {
		bwg.Add(1)
		go func() {
			defer bwg.Done()
			big := make([]byte, 64<<10)
			for {
				select {
				case <-stop:
					return
				default:
				}
				// keep BULK at about 10% of all bytes sent
				if bulkBytes.Load()*9 > msgBytes.Load() {
					time.Sleep(100 * time.Microsecond)
					continue
				}
				if a.Send(meshproto.ClassBulk, "bulk", big) == nil {
					bulkBytes.Add(int64(len(big)))
				}
			}
		}()
	}
	b.ResetTimer()
	var wg sync.WaitGroup
	const senders = 4
	for w := 0; w < senders; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			body := make([]byte, 1024)
			start := time.Now()
			for k, i := 0, w; i < n; k, i = k+1, i+senders {
				if rate > 0 { // each sender offers rate/senders msgs/s on a fixed schedule
					due := start.Add(time.Duration(k) * time.Second * senders / time.Duration(rate))
					if d := time.Until(due); d > 0 {
						time.Sleep(d)
					}
				}
				binary.BigEndian.PutUint64(body, uint64(time.Now().UnixNano()))
				for {
					err := a.Send(meshproto.ClassMsg, "m", body)
					if err == nil {
						msgBytes.Add(int64(len(body)))
						break
					}
					if !errors.Is(err, ErrBusy) {
						b.Error(err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	deadline := time.Now().Add(30 * time.Second)
	for got.Load() < int64(n) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Microsecond)
	}
	b.StopTimer()
	close(stop)
	bwg.Wait()
	if got.Load() < int64(n) {
		b.Fatalf("handled %d of %d", got.Load(), n)
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	b.ReportMetric(float64(n)/b.Elapsed().Seconds(), "msgs/s")
	b.ReportMetric(float64(lat[n/2])/1e3, "p50-us")
	b.ReportMetric(float64(lat[n*99/100])/1e3, "p99-us")
	if bulk && msgBytes.Load() > 0 {
		b.ReportMetric(100*float64(bulkBytes.Load())/float64(bulkBytes.Load()+msgBytes.Load()), "bulk-%")
	}
}
