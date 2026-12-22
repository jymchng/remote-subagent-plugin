package link

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

func tuneTCP(nc net.Conn, o Options) {
	tc, ok := nc.(*net.TCPConn)
	if !ok {
		return
	}
	_ = tc.SetNoDelay(true)
	_ = tc.SetKeepAliveConfig(net.KeepAliveConfig{
		Enable: true, Idle: 30 * time.Second, Interval: 10 * time.Second, Count: 6,
	})
	if o.SocketBuffer > 0 {
		_ = tc.SetReadBuffer(o.SocketBuffer)
		_ = tc.SetWriteBuffer(o.SocketBuffer)
	}
}

func withALPN(cfg *tls.Config) *tls.Config {
	c := cfg.Clone()
	if len(c.NextProtos) == 0 {
		c.NextProtos = []string{meshproto.ALPN}
	}
	return c
}

// Dial connects to addr, runs TLS and the Hello exchange, and returns the live link.
func Dial(ctx context.Context, addr string, cfg *tls.Config, opts Options) (*Conn, error) {
	return dial(ctx, addr, cfg, opts, nil)
}

func dial(ctx context.Context, addr string, cfg *tls.Config, opts Options, hook func(*meshproto.Hello)) (*Conn, error) {
	o, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, errors.New("link: nil tls.Config")
	}
	hctx, cancel := context.WithTimeout(ctx, o.HandshakeTimeout)
	defer cancel()
	var raw net.Conn
	if o.Dialer != nil {
		raw, err = o.Dialer(hctx, addr)
	} else {
		var d net.Dialer
		raw, err = d.DialContext(hctx, "tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	tuneTCP(raw, o)
	tc := tls.Client(raw, withALPN(cfg))
	if err := tc.HandshakeContext(hctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("link: tls handshake with %s: %w", addr, err)
	}
	// Bound the Hello exchange by ctx too: closing the socket unblocks it.
	stop := context.AfterFunc(hctx, func() { _ = raw.Close() })
	c, err := newConn(tc, o, true, hook)
	if !stop() {
		// hctx fired (timeout or cancel) and closed the socket under us.
		if c != nil {
			_ = c.Close()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("link: hello with %s timed out", addr)
	}
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return c, nil
}

// Listener accepts authenticated links.
type Listener struct {
	ln    net.Listener
	cfg   *tls.Config
	opts  Options
	conns chan *Conn
	quit  chan struct{}
	once  sync.Once
	wg    sync.WaitGroup
	hook  func(*meshproto.Hello)
}

// Listen starts accepting on addr. Handshakes run concurrently, so one slow or hostile peer
// does not delay the others.
func Listen(addr string, cfg *tls.Config, opts Options) (*Listener, error) {
	return listen(addr, cfg, opts, nil)
}

func listen(addr string, cfg *tls.Config, opts Options, hook func(*meshproto.Hello)) (*Listener, error) {
	o, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, errors.New("link: nil tls.Config")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return serve(ln, cfg, o, hook), nil
}

// ListenOn accepts links on the connections of ln, which need not be TCP.
func ListenOn(ln net.Listener, cfg *tls.Config, opts Options) (*Listener, error) {
	o, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	return serve(ln, cfg, o, nil), nil
}

func serve(ln net.Listener, cfg *tls.Config, o Options, hook func(*meshproto.Hello)) *Listener {
	l := &Listener{ln: ln, cfg: withALPN(cfg), opts: o, conns: make(chan *Conn, 16), quit: make(chan struct{}), hook: hook}
	l.wg.Add(1)
	go l.acceptLoop()
	return l
}

// Addr is the bound address.
func (l *Listener) Addr() net.Addr { return l.ln.Addr() }

// Close stops accepting. Links already returned by Accept stay up.
func (l *Listener) Close() error {
	var err error
	l.once.Do(func() {
		close(l.quit)
		err = l.ln.Close()
	})
	l.wg.Wait()
	// Close links that were handshaken but never accepted.
	for {
		select {
		case c := <-l.conns:
			_ = c.Close()
		default:
			return err
		}
	}
}

func (l *Listener) acceptLoop() {
	defer l.wg.Done()
	for {
		raw, err := l.ln.Accept()
		if err != nil {
			select {
			case <-l.quit:
				return
			default:
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			l.handshake(raw)
		}()
	}
}

func (l *Listener) handshake(raw net.Conn) {
	tuneTCP(raw, l.opts)
	tc := tls.Server(raw, l.cfg)
	hctx, cancel := context.WithTimeout(context.Background(), l.opts.HandshakeTimeout)
	defer cancel()
	stop := context.AfterFunc(hctx, func() { _ = raw.Close() })
	defer stop()
	fail := func(err error) {
		_ = raw.Close()
		if l.opts.OnHandshakeError != nil {
			l.opts.OnHandshakeError(raw.RemoteAddr().String(), err)
		}
	}
	if err := tc.HandshakeContext(hctx); err != nil {
		fail(fmt.Errorf("link: tls handshake: %w", err))
		return
	}
	c, err := newConn(tc, l.opts, false, l.hook)
	if err != nil {
		fail(err)
		return
	}
	select {
	case l.conns <- c:
	case <-l.quit:
		_ = c.Close()
	}
}

// Accept returns the next authenticated link.
func (l *Listener) Accept(ctx context.Context) (*Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.quit:
		return nil, ErrClosed
	}
}

// Maintain keeps a link to addr up until ctx ends: it dials with exponential backoff and jitter
// (P06-R8), calls onUp with each new connection (register handlers, send the registry), and
// onDown when that connection drops. It returns when ctx is done and the last connection has
// been closed.
func Maintain(ctx context.Context, addr string, cfg *tls.Config, opts Options, onUp func(*Conn), onDown func(error)) {
	o, err := opts.withDefaults()
	if err != nil {
		if onDown != nil {
			onDown(err)
		}
		return
	}
	delay := o.BackoffMin
	for ctx.Err() == nil {
		if o.Resolve != nil {
			a, ok := o.Resolve()
			if !ok {
				return
			}
			if a == "" {
				if !sleepCtx(ctx, jitter(min(o.BackoffMax, time.Second))) {
					return
				}
				delay = o.BackoffMin
				continue
			}
			addr = a
		}
		c, err := Dial(ctx, addr, cfg, opts)
		if err != nil {
			if o.OnDialError != nil && ctx.Err() == nil {
				o.OnDialError(addr, err)
			}
			if !sleepCtx(ctx, jitter(delay)) {
				return
			}
			delay = min(delay*2, o.BackoffMax)
			continue
		}
		up := time.Now()
		if onUp != nil {
			onUp(c)
		}
		select {
		case <-c.Done():
		case <-ctx.Done():
			_ = c.Close()
			<-c.Done()
			if onDown != nil {
				onDown(ErrClosed)
			}
			return
		}
		if onDown != nil {
			onDown(c.Err())
		}
		if time.Since(up) >= o.BackoffReset {
			delay = o.BackoffMin
		}
		if !sleepCtx(ctx, jitter(delay)) {
			return
		}
		delay = min(delay*2, o.BackoffMax)
	}
}

// jitter returns d plus a random 0 to 25 percent, so retries from many machines spread out.
func jitter(d time.Duration) time.Duration {
	return d + time.Duration(rand.Int63n(int64(d/4)+1))
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
