package main

// The in-process network shaper (P19-R4). A daemon process started by the load test dials
// every mesh link through Shaper.Dial (link.Options.Dialer), which wraps the TCP connection in
// two delay lines, one per direction. Each line applies:
//
//   - one-way delay RTT/2 plus uniform jitter in [-J, +J] (never reordering bytes: a chunk is
//     never released before the one in front of it);
//   - bandwidth: a chunk occupies the line for len/bandwidth, so a burst queues;
//   - loss: TCP never loses bytes, it retransmits, so a "lost" chunk arrives one RTO late
//     (max(200 ms, 3 x RTT), the Linux minimum RTO is 200 ms);
//   - partition: while the dialled machine is on the other side of a partition, dials fail and
//     established shaped connections are closed.
//
// The shape is read from a JSON file the orchestrator rewrites (polled every 200 ms), so one
// file drives every daemon process. Both directions of a link are shaped on the dialling side;
// every link has exactly one dialler, so every byte is shaped once.

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Shape is the network condition. Zero means a plain loopback.
type Shape struct {
	RTT       time.Duration     `json:"rtt"`
	Jitter    time.Duration     `json:"jitter"`
	Loss      float64           `json:"loss"`      // 0..1
	Bandwidth int64             `json:"bandwidth"` // bytes/s per direction per link, 0 = unlimited
	Group     map[string]int    `json:"group"`     // machine -> partition side
	Split     bool              `json:"split"`     // true: machines in different groups cannot talk
	Addrs     map[string]string `json:"addrs"`     // mesh listen address -> machine
}

// Shaper applies the current Shape to the connections it dials.
type Shaper struct {
	self string
	file string
	cur  atomic.Pointer[Shape]

	mu    sync.Mutex
	conns map[*shapedConn]string // conn -> peer machine
}

func NewShaper(self, file string) *Shaper {
	s := &Shaper{self: self, file: file, conns: map[*shapedConn]string{}}
	s.cur.Store(&Shape{})
	s.reload()
	return s
}

func (s *Shaper) shape() *Shape { return s.cur.Load() }

func (s *Shaper) reload() {
	if s.file == "" {
		return
	}
	b, err := os.ReadFile(s.file)
	if err != nil {
		return
	}
	var sh Shape
	if json.Unmarshal(b, &sh) != nil {
		return
	}
	s.cur.Store(&sh)
	if sh.Split {
		s.mu.Lock()
		var cut []*shapedConn
		for c, peer := range s.conns {
			if sh.blocked(s.self, peer) {
				cut = append(cut, c)
			}
		}
		s.mu.Unlock()
		for _, c := range cut {
			c.Close()
		}
	}
}

// Run polls the shape file until ctx ends.
func (s *Shaper) Run(ctx context.Context) {
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.reload()
		}
	}
}

func (sh *Shape) blocked(a, b string) bool {
	if !sh.Split || sh.Group == nil {
		return false
	}
	ga, oka := sh.Group[a]
	gb, okb := sh.Group[b]
	return oka && okb && ga != gb
}

var errPartitioned = errors.New("shaper: partitioned")

// Dial is a link.Options.Dialer.
func (s *Shaper) Dial(ctx context.Context, addr string) (net.Conn, error) {
	sh := s.shape()
	peer := sh.Addrs[addr]
	if sh.blocked(s.self, peer) {
		return nil, errPartitioned
	}
	var d net.Dialer
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if sh.RTT == 0 && sh.Jitter == 0 && sh.Loss == 0 && sh.Bandwidth == 0 && !sh.Split {
		return raw, nil // unshaped: keep the plain TCP connection (and its tuning)
	}
	if tc, ok := raw.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	c, err := newShapedConn(s, raw)
	if err != nil {
		raw.Close()
		return nil, err
	}
	s.mu.Lock()
	s.conns[c] = peer
	s.mu.Unlock()
	return c, nil
}

func (s *Shaper) forget(c *shapedConn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

// shapedConn is the application's end of a unix socketpair; the other end is joined to the TCP
// connection by two delay lines.
type shapedConn struct {
	net.Conn // app side of the socketpair
	inner    net.Conn
	raw      net.Conn
	s        *Shaper
	once     sync.Once
}

func newShapedConn(s *Shaper, raw net.Conn) (*shapedConn, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}
	app, err := fdConn(fds[0])
	if err != nil {
		syscall.Close(fds[1])
		return nil, err
	}
	inner, err := fdConn(fds[1])
	if err != nil {
		app.Close()
		return nil, err
	}
	c := &shapedConn{Conn: app, inner: inner, raw: raw, s: s}
	go c.line(inner, raw) // app -> network
	go c.line(raw, inner) // network -> app
	return c, nil
}

func fdConn(fd int) (net.Conn, error) {
	f := os.NewFile(uintptr(fd), "socketpair")
	defer f.Close()
	return net.FileConn(f)
}

func (c *shapedConn) RemoteAddr() net.Addr { return c.raw.RemoteAddr() }

func (c *shapedConn) Close() error {
	c.once.Do(func() {
		c.s.forget(c)
		c.Conn.Close()
		c.inner.Close()
		c.raw.Close()
	})
	return nil
}

type chunk struct {
	b   []byte
	due time.Time
}

// line copies src to dst, holding every chunk until its due time.
func (c *shapedConn) line(src, dst net.Conn) {
	q := make(chan chunk, 4096)
	go func() {
		defer close(q)
		var last time.Time // when the previous chunk finished occupying the line
		for {
			buf := make([]byte, 32<<10)
			n, err := src.Read(buf)
			if n > 0 {
				sh := c.s.shape()
				now := time.Now()
				start := now
				if last.After(start) {
					start = last
				}
				if sh.Bandwidth > 0 {
					start = start.Add(time.Duration(int64(n) * int64(time.Second) / sh.Bandwidth))
				}
				last = start
				d := sh.RTT / 2
				if sh.Jitter > 0 {
					d += time.Duration(rand.Int64N(int64(2*sh.Jitter)+1)) - sh.Jitter
				}
				if sh.Loss > 0 && rand.Float64() < sh.Loss {
					rto := 3 * sh.RTT
					if rto < 200*time.Millisecond {
						rto = 200 * time.Millisecond
					}
					d += rto
				}
				if d < 0 {
					d = 0
				}
				q <- chunk{b: buf[:n], due: start.Add(d)}
			}
			if err != nil {
				return
			}
		}
	}()
	var prev time.Time
	for ch := range q {
		due := ch.due
		if due.Before(prev) {
			due = prev // keep the byte order: never overtake the chunk in front
		}
		prev = due
		if w := time.Until(due); w > 0 {
			time.Sleep(w)
		}
		if _, err := dst.Write(ch.b); err != nil {
			break
		}
	}
	c.Close()
	for range q { // let the reader goroutine finish
	}
}
