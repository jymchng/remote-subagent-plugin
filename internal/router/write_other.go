//go:build !linux

package router

import (
	"net"
	"time"
)

// writeSocket opens the messaging socket, writes line and closes it.
func writeSocket(socket string, line []byte, timeout time.Duration) error {
	c, err := net.DialTimeout("unix", socket, timeout)
	if err != nil {
		return err
	}
	return writeConn(c, line, timeout)
}
