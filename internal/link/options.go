package link

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"time"
)

// Options configures a link. Zero values pick the PRD defaults.
type Options struct {
	// Machine, MeshID and Build go into our Hello frame. Machine is required.
	Machine string
	MeshID  string
	Build   string
	// Features go into our Hello frame: what the peer may use with us (meshproto.Feature*).
	Features []string

	// PeerName returns the machine name the peer's verified certificate proves. Required.
	// The peer's Hello.Machine must equal it. If MeshID is set, the peer's Hello.MeshID must
	// equal it too.
	PeerName func(tls.ConnectionState) (string, error)

	// QueueFrames bounds each class queue in frames (default 8192, P06-R6). QueueBytes bounds
	// it in bytes (default 16 MiB; one frame is always admitted into an empty queue).
	QueueFrames int
	QueueBytes  int
	// SendTimeout is how long Send and Call block on a full class queue before ErrBusy
	// (default 2 s).
	SendTimeout time.Duration

	// HandlerConcurrency bounds concurrently running handlers per class (default 64).
	// DispatchQueue bounds frames waiting for a handler per class (default 4096); beyond
	// it requests are answered "busy" and one-way frames are dropped and counted.
	HandlerConcurrency int
	DispatchQueue      int

	// PingInterval (default 10 s) and DeadTimeout (default 30 s): a CTRL ping goes out every
	// PingInterval; if its reply has not arrived after DeadTimeout the link is closed with
	// ErrPeerDead.
	PingInterval time.Duration
	DeadTimeout  time.Duration

	// HandshakeTimeout covers TLS plus the Hello exchange (default 10 s).
	HandshakeTimeout time.Duration

	// FlushIdle caps how long the writer lets a batch wait for more frames before flushing
	// (default 200 us, P06-R7). The wait is a few scheduler yields, not a timer: a timer
	// wake-up measured several ms per round trip on a loaded host. Negative flushes as soon
	// as the queues are empty.
	FlushIdle time.Duration

	// SocketBuffer is SetReadBuffer/SetWriteBuffer for the shared link (default 64 KiB,
	// W0 finding). Negative leaves the kernel default.
	SocketBuffer int

	// BackoffMin, BackoffMax and BackoffReset drive Maintain (defaults 100 ms, 30 s, 10 s):
	// the delay doubles from BackoffMin to BackoffMax with jitter, and resets after a
	// connection that stayed up for BackoffReset.
	BackoffMin   time.Duration
	BackoffMax   time.Duration
	BackoffReset time.Duration

	// Dialer, if set, opens the TCP connection for Dial and Maintain instead of a net.Dialer
	// (the load test's in-process network shaper, P19-R4). It must honour ctx.
	Dialer func(ctx context.Context, addr string) (net.Conn, error)

	// Resolve, if set, is asked for the address before each dial of Maintain, whose addr argument is then ignored.
	// "" means not now (asked again within BackoffMax or a second, whichever is sooner); ok false ends Maintain.
	Resolve func() (addr string, ok bool)
	// OnDialError, if set, is told why a dial of Maintain failed.
	OnDialError func(addr string, err error)

	// OnHandshakeError, if set, is told about inbound connections that failed TLS or Hello
	// (Listener only).
	OnHandshakeError func(remote string, err error)
}

// Errors returned by this package.
var (
	ErrBusy          = errors.New("link: send queue full (busy)")
	ErrClosed        = errors.New("link: closed")
	ErrPeerDead      = errors.New("link: peer did not answer ping in time")
	ErrPeerMismatch  = errors.New("link: peer Hello machine does not match its certificate")
	ErrMeshMismatch  = errors.New("link: peer Hello mesh id does not match ours")
	ErrProtoMismatch = errors.New("link: no overlapping protocol version")
	errConnDone      = errors.New("link: connection done")
)

func (o Options) withDefaults() (Options, error) {
	if o.Machine == "" {
		return o, errors.New("link: Options.Machine is required")
	}
	if o.PeerName == nil {
		return o, errors.New("link: Options.PeerName is required")
	}
	if o.QueueFrames <= 0 {
		o.QueueFrames = 8192
	}
	if o.QueueBytes <= 0 {
		o.QueueBytes = 16 << 20
	}
	if o.SendTimeout <= 0 {
		o.SendTimeout = 2 * time.Second
	}
	if o.HandlerConcurrency <= 0 {
		o.HandlerConcurrency = 64
	}
	if o.DispatchQueue <= 0 {
		o.DispatchQueue = 4096
	}
	if o.PingInterval <= 0 {
		o.PingInterval = 10 * time.Second
	}
	if o.DeadTimeout <= 0 {
		o.DeadTimeout = 30 * time.Second
	}
	if o.HandshakeTimeout <= 0 {
		o.HandshakeTimeout = 10 * time.Second
	}
	if o.FlushIdle == 0 {
		o.FlushIdle = 200 * time.Microsecond
	}
	if o.SocketBuffer == 0 {
		o.SocketBuffer = 64 << 10
	}
	if o.BackoffMin <= 0 {
		o.BackoffMin = 100 * time.Millisecond
	}
	if o.BackoffMax <= 0 {
		o.BackoffMax = 30 * time.Second
	}
	if o.BackoffMax < o.BackoffMin {
		o.BackoffMax = o.BackoffMin
	}
	if o.BackoffReset <= 0 {
		o.BackoffReset = 10 * time.Second
	}
	return o, nil
}

// PeerInfo describes the machine at the other end, from its verified certificate and Hello.
type PeerInfo struct {
	Machine  string
	MeshID   string
	Build    string
	ProtoMin int
	ProtoMax int
	Proto    int    // negotiated: min(ours, theirs) of the maxima
	Addr     string // remote network address
	// Features is what the peer's hello announced.
	Features []string
}

// RemoteError is returned by Call when the peer answered with a KindError frame.
type RemoteError struct {
	Code    string
	Message string
}

func (e *RemoteError) Error() string { return "link: remote error " + e.Code + ": " + e.Message }

// ErrorCode lets a RemoteError travel through a handler and back out as the same code.
func (e *RemoteError) ErrorCode() string { return e.Code }
