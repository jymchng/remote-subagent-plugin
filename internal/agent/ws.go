package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// ws is a WebSocket client over a Unix socket, as much of RFC 6455 as Codex's app-server needs. (golang.org/x/net has
// one that always sends an Origin header, which a server may refuse as coming from a web page.)
type ws struct {
	c  net.Conn
	r  *bufio.Reader
	mu sync.Mutex // of writes
}

const maxFrame = 64 << 20

func dialWS(ctx context.Context, socket string) (*ws, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	if t, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(t)
	}
	var key [16]byte
	_, _ = rand.Read(key[:])
	w := &ws{c: c, r: bufio.NewReaderSize(c, 64<<10)}
	_, err = fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		base64.StdEncoding.EncodeToString(key[:]))
	if err == nil {
		var resp *http.Response
		if resp, err = http.ReadResponse(w.r, nil); err == nil && resp.StatusCode != http.StatusSwitchingProtocols {
			err = fmt.Errorf("not a WebSocket server: %s", resp.Status)
		}
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return w, nil
}

func (w *ws) frame(op byte, b []byte) error {
	h := []byte{0x80 | op}
	switch n := len(b); {
	case n < 126:
		h = append(h, 0x80|byte(n))
	case n < 1<<16:
		h = binary.BigEndian.AppendUint16(append(h, 0x80|126), uint16(n))
	default:
		h = binary.BigEndian.AppendUint64(append(h, 0x80|127), uint64(n))
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	h = append(h, mask[:]...)
	out := make([]byte, len(h)+len(b))
	copy(out, h)
	for i, x := range b {
		out[len(h)+i] = x ^ mask[i&3]
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, err := w.c.Write(out)
	return err
}

func (w *ws) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.frame(1, b)
}

// recv is the next text message. It answers pings.
func (w *ws) recv() ([]byte, error) {
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(w.r, h[:]); err != nil {
			return nil, err
		}
		n := uint64(h[1] & 0x7f)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(w.r, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(w.r, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if h[1]&0x80 != 0 || n > maxFrame || uint64(len(msg))+n > maxFrame {
			return nil, errors.New("bad WebSocket frame")
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(w.r, b); err != nil {
			return nil, err
		}
		switch h[0] & 0x0f {
		case 0, 1, 2:
			if msg = append(msg, b...); h[0]&0x80 != 0 {
				return msg, nil
			}
		case 8:
			return nil, io.EOF
		case 9:
			if err := w.frame(10, b); err != nil {
				return nil, err
			}
		}
	}
}

func (w *ws) close() {
	_ = w.c.SetDeadline(time.Now().Add(time.Second))
	_ = w.frame(8, nil)
	_ = w.c.Close()
}
