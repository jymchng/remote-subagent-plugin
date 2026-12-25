package router

import (
	"net"
	"os"
	"syscall"
	"time"
)

// writeSocket opens the messaging socket, writes line and closes it. A session takes one line per
// connection, so every delivery pays for a connection; a local socket connects and takes a line
// without waiting, so this does it with the four system calls it needs. net.Dial makes nine: it also asks for
// both addresses and registers the connection with the network poller. Only what the session does
// not take at once goes through the poller.
func writeSocket(socket string, line []byte, timeout time.Duration) error {
	fail := func(op string, err error) error {
		return &net.OpError{Op: op, Net: "unix", Addr: &net.UnixAddr{Name: socket, Net: "unix"}, Err: os.NewSyscallError(op, err)}
	}
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return fail("socket", err)
	}
	for {
		if err = syscall.Connect(fd, &syscall.SockaddrUnix{Name: socket}); err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		syscall.Close(fd)
		return fail("connect", err)
	}
	for len(line) > 0 {
		n, err := syscall.Write(fd, line)
		switch err {
		case nil:
			line = line[n:]
		case syscall.EINTR:
		case syscall.EAGAIN: // its buffer is full: wait for room
			f := os.NewFile(uintptr(fd), socket)
			defer f.Close()
			if err := f.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
				return err
			}
			_, err := f.Write(line)
			return err
		default:
			syscall.Close(fd)
			return fail("write", err)
		}
	}
	return syscall.Close(fd)
}
