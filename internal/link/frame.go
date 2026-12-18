package link

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// MaxFrame is the largest frame payload (everything after the u32 length prefix), enforced on
// read and on write (P06-R4).
const MaxFrame = 16 << 20

// Wire layout of one frame:
//
//	u32 length | u8 class | u8 flags | u64 correlation id | u8 kind-length | kind | body
//
// length counts every byte after the length prefix. All integers are big endian.
const headerLen = 1 + 1 + 8 + 1

// Frame flags.
const (
	// FlagRequest marks a frame that expects a KindReply or KindError frame with the same
	// correlation id.
	FlagRequest uint8 = 1
)

// Frame is one decoded frame. Body is owned by the receiver.
type Frame struct {
	Class meshproto.Class
	Flags uint8
	Corr  uint64
	Kind  string
	Body  []byte
}

var (
	// ErrFrameTooLarge is returned for a frame over MaxFrame, when sending or receiving.
	ErrFrameTooLarge = errors.New("link: frame exceeds 16 MiB")
	// ErrBadFrame is a malformed frame; the link that carried it is closed.
	ErrBadFrame = errors.New("link: malformed frame")
)

const poolMaxCap = 64 << 10

var bufPool = sync.Pool{New: func() any { b := make([]byte, 0, 1024); return &b }}

// getBuf returns a pooled buffer with len 0 and cap >= n (P06-R10).
func getBuf(n int) *[]byte {
	bp := bufPool.Get().(*[]byte)
	if cap(*bp) < n {
		*bp = make([]byte, 0, n)
	}
	*bp = (*bp)[:0]
	return bp
}

func putBuf(bp *[]byte) {
	if bp == nil || cap(*bp) > poolMaxCap {
		return
	}
	bufPool.Put(bp)
}

// encodeFrame builds a complete wire frame (length prefix included) in a pooled buffer. The
// caller hands the buffer to the writer, which returns it to the pool.
func encodeFrame(class meshproto.Class, flags uint8, corr uint64, kind string, body []byte) (*[]byte, error) {
	if len(kind) > 255 {
		return nil, fmt.Errorf("%w: kind longer than 255 bytes", ErrBadFrame)
	}
	if class >= meshproto.NumClasses {
		return nil, fmt.Errorf("%w: class %d", ErrBadFrame, class)
	}
	payload := headerLen + len(kind) + len(body)
	if payload > MaxFrame {
		return nil, fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, payload)
	}
	bp := getBuf(4 + payload)
	b := (*bp)[:4+payload]
	binary.BigEndian.PutUint32(b, uint32(payload))
	b[4] = byte(class)
	b[5] = flags
	binary.BigEndian.PutUint64(b[6:], corr)
	b[14] = byte(len(kind))
	n := copy(b[15:], kind)
	copy(b[15+n:], body)
	*bp = b
	return bp, nil
}

// decodeFrame reads one frame. It never panics on any input. A clean end of stream before the
// first byte of a frame returns io.EOF; a stream that ends inside a frame returns
// io.ErrUnexpectedEOF.
func decodeFrame(r io.Reader) (Frame, error) {
	var d frameDecoder
	return d.decode(r)
}

// maxKinds bounds a frameDecoder's table of kind strings.
const maxKinds = 256

// frameDecoder is decodeFrame with state kept between frames, for a link's reader: the length
// prefix is read into a field (no allocation per frame) and kind strings are interned, so a
// frame costs one allocation, its payload, which the receiver owns.
type frameDecoder struct {
	hdr   [4]byte
	kinds map[string]string
}

func (d *frameDecoder) kind(b []byte) string {
	if k, ok := d.kinds[string(b)]; ok {
		return k
	}
	k := string(b)
	if d.kinds == nil {
		d.kinds = map[string]string{}
	}
	if len(d.kinds) < maxKinds {
		d.kinds[k] = k
	}
	return k
}

func (d *frameDecoder) decode(r io.Reader) (Frame, error) {
	if _, err := io.ReadFull(r, d.hdr[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(d.hdr[:])
	if n > MaxFrame {
		return Frame{}, fmt.Errorf("%w: length prefix %d", ErrFrameTooLarge, n)
	}
	if n < headerLen {
		return Frame{}, fmt.Errorf("%w: length prefix %d is shorter than the header", ErrBadFrame, n)
	}
	buf, err := readPayload(r, int(n))
	if err != nil {
		return Frame{}, err
	}
	class := meshproto.Class(buf[0])
	if class >= meshproto.NumClasses {
		return Frame{}, fmt.Errorf("%w: class %d", ErrBadFrame, buf[0])
	}
	kl := int(buf[10])
	if headerLen+kl > len(buf) {
		return Frame{}, fmt.Errorf("%w: kind length %d overruns the frame", ErrBadFrame, kl)
	}
	return Frame{
		Class: class,
		Flags: buf[1],
		Corr:  binary.BigEndian.Uint64(buf[2:10]),
		Kind:  d.kind(buf[headerLen : headerLen+kl]),
		Body:  buf[headerLen+kl:],
	}, nil
}

// readPayload reads exactly n bytes. Large lengths are read in chunks, so a corrupt prefix
// cannot make us allocate 16 MiB before a single byte has arrived.
func readPayload(r io.Reader, n int) ([]byte, error) {
	const chunk = 1 << 20
	var buf []byte
	if n <= chunk {
		buf = make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, eofInFrame(err)
		}
		return buf, nil
	}
	buf = make([]byte, 0, chunk)
	for len(buf) < n {
		take := n - len(buf)
		if take > chunk {
			take = chunk
		}
		start := len(buf)
		if cap(buf)-start < take {
			nb := make([]byte, start, min(2*cap(buf), n))
			copy(nb, buf)
			buf = nb
		}
		buf = buf[:start+take]
		if _, err := io.ReadFull(r, buf[start:]); err != nil {
			return nil, eofInFrame(err)
		}
	}
	return buf, nil
}

func eofInFrame(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}
