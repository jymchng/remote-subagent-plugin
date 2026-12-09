package mux

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// Minimal in-tree multiplexer prototype (PRD-06 design): one conn, frames
// [class u8][len u32][payload], strict-priority writer, bulk chunked to 16 KiB.
// No per-stream flow control (a spike; the real one needs windows, P06-R3).
const (
	clsCtrl = iota
	clsMsg
	clsBulk
	nCls
	chunk = 16 << 10
)

type frame struct {
	cls byte
	b   []byte
}

type m struct {
	c    net.Conn
	q    [nCls]chan frame
	wake chan struct{}
	on   func(frame)
	once sync.Once
	done chan struct{}
}

func newM(c net.Conn, qdepth int, on func(frame)) *m {
	x := &m{c: c, wake: make(chan struct{}, 1), on: on, done: make(chan struct{})}
	for i := range x.q {
		x.q[i] = make(chan frame, qdepth)
	}
	go x.writer()
	go x.reader()
	return x
}

func (x *m) send(f frame) {
	select {
	case x.q[f.cls] <- f:
	case <-x.done:
		return
	}
	select {
	case x.wake <- struct{}{}:
	default:
	}
}

func (x *m) next() (frame, bool) {
	for i := 0; i < nCls; i++ { // strict priority
		select {
		case f := <-x.q[i]:
			return f, true
		default:
		}
	}
	return frame{}, false
}

func (x *m) writer() {
	w := bufio.NewWriterSize(x.c, 64<<10)
	var hdr [5]byte
	for {
		f, ok := x.next()
		if !ok {
			w.Flush()
			select {
			case <-x.wake:
				continue
			case <-x.done:
				return
			}
		}
		hdr[0] = f.cls
		binary.BigEndian.PutUint32(hdr[1:], uint32(len(f.b)))
		w.Write(hdr[:])
		w.Write(f.b)
		if w.Buffered() >= 32<<10 { // keep batches small so ctrl waits for little
			w.Flush()
		}
	}
}

func (x *m) reader() {
	r := bufio.NewReaderSize(x.c, 64<<10)
	var hdr [5]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			x.once.Do(func() { close(x.done) })
			return
		}
		b := make([]byte, binary.BigEndian.Uint32(hdr[1:]))
		if _, err := io.ReadFull(r, b); err != nil {
			return
		}
		x.on(frame{cls: hdr[0], b: b})
	}
}

func runInTree(t *testing.T, sndbuf int) {
	c1, c2 := pipePair(t)
	if sndbuf > 0 {
		for _, c := range []net.Conn{c1, c2} {
			tc := c.(*net.TCPConn)
			tc.SetWriteBuffer(sndbuf)
			tc.SetReadBuffer(sndbuf)
		}
	}
	var srv *m
	srv = newM(c2, 64, func(f frame) { srv.send(f) }) // echo
	pong := make(chan struct{}, 1)
	cli := newM(c1, 64, func(f frame) {
		if f.cls == clsCtrl {
			pong <- struct{}{}
		}
	})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, chunk)
			for {
				select {
				case <-stop:
					return
				default:
					cli.send(frame{cls: clsBulk, b: buf})
				}
			}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	var lat []time.Duration
	for i := 0; i < 300; i++ {
		t0 := time.Now()
		cli.send(frame{cls: clsCtrl, b: []byte("ping")})
		<-pong
		lat = append(lat, time.Since(t0))
	}
	close(stop)
	wg.Wait()
	t.Logf("in-tree sndbuf=%-7d bulk-saturated ctrl RTT p50=%v p99=%v p99.9=%v max=%v",
		sndbuf, pct(lat, .5), pct(lat, .99), pct(lat, .999), pct(lat, 1))
}

func TestInTreeCtrlUnderBulk(t *testing.T) {
	for _, sz := range []int{0, 64 << 10, 256 << 10} {
		sz := sz
		t.Run(fmt.Sprint(sz), func(t *testing.T) { runInTree(t, sz) })
	}
}
