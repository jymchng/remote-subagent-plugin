package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func setShape(t *testing.T, file string, sh Shape) {
	t.Helper()
	b, _ := json.Marshal(sh)
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// echoServer answers every connection with what it gets.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	return ln.Addr().String()
}

// roundTrip sends msg over c and returns how long its echo took.
func roundTrip(t *testing.T, c net.Conn, msg []byte) time.Duration {
	t.Helper()
	c.SetDeadline(time.Now().Add(30 * time.Second))
	t0 := time.Now()
	go c.Write(msg)
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("the echo of %d bytes: %v", len(msg), err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatal("the bytes came back changed or out of order")
	}
	return time.Since(t0)
}

func TestShaperDelays(t *testing.T) {
	addr := echoServer(t)
	noise := make([]byte, 128<<10)
	for i := range noise {
		noise[i] = byte(rand.Uint32())
	}
	for _, c := range []struct {
		name  string
		shape Shape
		msg   []byte
		least time.Duration
	}{
		{"rtt", Shape{RTT: 60 * time.Millisecond}, []byte("ping"), 60 * time.Millisecond},
		// each direction loses the chunk once and sends it again after the 200 ms of Linux
		{"loss", Shape{Loss: 1}, []byte("ping"), 400 * time.Millisecond},
		{"bandwidth", Shape{Bandwidth: 512 << 10}, noise, 250 * time.Millisecond},
		{"jitter keeps the order", Shape{RTT: 2 * time.Millisecond, Jitter: 5 * time.Millisecond}, noise, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "shape.json")
			setShape(t, file, c.shape)
			s := NewShaper("a", file)
			conn, err := s.Dial(context.Background(), addr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if conn.RemoteAddr().String() != addr {
				t.Errorf("remote address %v, want %s", conn.RemoteAddr(), addr)
			}
			if d := roundTrip(t, conn, c.msg); d < c.least {
				t.Errorf("the round trip took %v, want at least %v", d, c.least)
			}
		})
	}
}

func TestShaperPlain(t *testing.T) {
	s := NewShaper("a", "")
	c, err := s.Dial(context.Background(), echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, ok := c.(*net.TCPConn); !ok {
		t.Errorf("without a shape the connection is a %T, not the plain TCP connection", c)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	ln.Close()
	if c, err := s.Dial(context.Background(), ln.Addr().String()); err == nil {
		c.Close()
		t.Error("a dial to a closed port succeeded")
	}
}

func TestShaperPartition(t *testing.T) {
	addr, near := echoServer(t), echoServer(t)
	file := filepath.Join(t.TempDir(), "shape.json")
	sh := Shape{RTT: time.Millisecond, Group: map[string]int{"a": 0, "b": 1, "c": 0}, Addrs: map[string]string{addr: "b", near: "c"}}
	setShape(t, file, sh)
	s := NewShaper("a", file)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	go func() { s.Run(ctx); close(stopped) }()

	far, err := s.Dial(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	same, err := s.Dial(ctx, near)
	if err != nil {
		t.Fatal(err)
	}
	defer same.Close()
	roundTrip(t, far, []byte("before"))

	sh.Split = true
	setShape(t, file, sh)
	far.SetReadDeadline(time.Now().Add(20 * time.Second))
	if _, err := far.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the connection across the split is still open: %v", err)
	}
	if _, err := s.Dial(ctx, addr); !errors.Is(err, errPartitioned) {
		t.Errorf("a dial across the split: %v", err)
	}
	roundTrip(t, same, []byte("the same side goes on"))

	// a half-written file changes nothing
	if err := os.WriteFile(file, []byte(`{"split":`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.reload()
	if !s.shape().Split {
		t.Error("a broken shape file healed the split")
	}

	sh.Split = false
	setShape(t, file, sh)
	s.reload()
	again, err := s.Dial(ctx, addr)
	if err != nil {
		t.Fatalf("a dial after the heal: %v", err)
	}
	roundTrip(t, again, []byte("after"))
	again.Close()
	s.mu.Lock()
	n := len(s.conns)
	s.mu.Unlock()
	if n != 1 {
		t.Errorf("%d connections are remembered, want only the open one", n)
	}
	cancel()
	<-stopped
}
