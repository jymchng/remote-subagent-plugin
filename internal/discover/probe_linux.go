//go:build linux

package discover

import (
	"context"
	"errors"
	"syscall"
	"time"
)

// dialProbe connects to the unix socket at path and closes it at once, writing nothing.
// It uses a raw non-blocking connect(2): net.Dial registers every socket with the runtime
// poller, which costs about 10x more per probe (measured with 1000 sockets).
//
// A unix connect never blocks while the peer's accept backlog has room. A full backlog
// returns EAGAIN, which is retried every 10 ms until timeout. ECONNREFUSED and ENOENT are
// final answers.
func dialProbe(ctx context.Context, path string, timeout time.Duration) bool {
	sa := &syscall.SockaddrUnix{Name: path}
	deadline := time.Now().Add(timeout)
	for {
		fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC|syscall.SOCK_NONBLOCK, 0)
		if err != nil {
			return false
		}
		err = syscall.Connect(fd, sa)
		syscall.Close(fd)
		switch {
		case err == nil:
			return true
		case errors.Is(err, syscall.EAGAIN), errors.Is(err, syscall.EINTR):
			if ctx.Err() != nil || time.Now().Add(10*time.Millisecond).After(deadline) {
				return false
			}
			time.Sleep(10 * time.Millisecond)
		default:
			return false
		}
	}
}
