package router

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func sockIn(t testing.TB) string {
	d, err := os.MkdirTemp("", "w")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return filepath.Join(d, "s")
}

// A line of any size arrives whole on one connection, also when the session reads it slowly.
func TestWriteSocketDeliversTheWholeLine(t *testing.T) {
	path := sockIn(t)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for _, size := range []int{1, 400, 8 << 20} { // the last is far more than a socket buffer
		want := bytes.Repeat([]byte("z"), size)
		done := make(chan error, 1)
		go func() { done <- writeSocket(path, want, 10*time.Second) }()
		c, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(c)
		c.Close()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%d of %d bytes, %v", len(got), size, err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

// A session that is gone is told apart from one that does not read: only the first is woken.
func TestWriteSocketErrors(t *testing.T) {
	path := sockIn(t)
	if err := writeSocket(path, []byte("x"), time.Second); !isGone(err) {
		t.Errorf("no socket: %v", err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSocket(path, make([]byte, 8<<20), 50*time.Millisecond); err == nil || isGone(err) || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a session that does not read: %v", err)
	}
	ln.SetUnlinkOnClose(false)
	ln.Close()
	if err := writeSocket(path, []byte("x"), time.Second); !isGone(err) {
		t.Errorf("nobody listens: %v", err)
	}
	if err := writeSocket(path+string(make([]byte, 200)), []byte("x"), time.Second); err == nil {
		t.Error("an impossible path was taken")
	}
}

// BenchmarkWriteSocket is the delivery of one line to a session's socket.
func BenchmarkWriteSocket(b *testing.B) {
	path := sockIn(b)
	ln, err := net.Listen("unix", path)
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()
	line := bytes.Repeat([]byte("x"), 400)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := writeSocket(path, line, 5*time.Second); err != nil {
			b.Fatal(err)
		}
		c, err := ln.Accept() // in the same goroutine: the line waits in the socket's buffer
		if err != nil {
			b.Fatal(err)
		}
		c.Close()
	}
}
