//go:build !linux

package discover

import (
	"context"
	"net"
	"time"
)

func dialProbe(ctx context.Context, path string, timeout time.Duration) bool {
	d := net.Dialer{Timeout: timeout}
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return false
	}
	c.Close()
	return true
}
