package link

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/wheel"
)

// Handler serves one request kind (or one-way kind). For one-way frames the returned body and
// error are ignored.
type Handler func(ctx context.Context, body []byte) (replyBody []byte, err error)

// Weighted round-robin schedule for the non-CTRL classes (P06-R5), by default REG 1, MSG 4,
// RPC 2, BULK 1. SetWeights replaces it at runtime (link.weight_* in config.toml, P16-R4); every
// writer loads the current one for each frame, so a change takes effect at once on all links.
var wrrSchedule atomic.Pointer[[]meshproto.Class]

// Default class weights.
const (
	DefaultWeightReg  = 1
	DefaultWeightMsg  = 4
	DefaultWeightRPC  = 2
	DefaultWeightBulk = 1
	MaxWeight         = 16
)

func init() {
	if err := SetWeights(DefaultWeightReg, DefaultWeightMsg, DefaultWeightRPC, DefaultWeightBulk); err != nil {
		panic(err)
	}
}

// SetWeights sets how many frames of each class a writer sends per round when several classes
// have frames queued. CTRL always goes first and has no weight. Each weight is 1 to MaxWeight, so
// no class can be starved.
func SetWeights(reg, msg, rpc, bulk int) error {
	var s []meshproto.Class
	for _, w := range []struct {
		c meshproto.Class
		n int
	}{{meshproto.ClassReg, reg}, {meshproto.ClassMsg, msg}, {meshproto.ClassRPC, rpc}, {meshproto.ClassBulk, bulk}} {
		if w.n < 1 || w.n > MaxWeight {
			return fmt.Errorf("link: weight %d for class %d: want 1 to %d", w.n, w.c, MaxWeight)
		}
		for i := 0; i < w.n; i++ {
			s = append(s, w.c)
		}
	}
	wrrSchedule.Store(&s)
	return nil
}

// Weights is the schedule in force, as frames per round for REG, MSG, RPC and BULK.
func Weights() (reg, msg, rpc, bulk int) {
	for _, c := range *wrrSchedule.Load() {
		switch c {
		case meshproto.ClassReg:
			reg++
		case meshproto.ClassMsg:
			msg++
		case meshproto.ClassRPC:
			rpc++
		case meshproto.ClassBulk:
			bulk++
		}
	}
	return
}

// yieldsBeforeFlush is how many times the writer yields to other goroutines, with frames
// buffered and the queues empty, before it flushes (P06-R7 batching, bounded by FlushIdle).
const yieldsBeforeFlush = 3

// dispatcher runs one class's handlers on a pool of at most max worker goroutines, started on
// demand and stopped after workerIdle without work (P19-R10: no goroutine per frame).
type dispatcher struct {
	ch      chan Frame
	max     int32
	idleFor time.Duration
	workers atomic.Int32 // running workers
	idle    atomic.Int32 // workers waiting for a frame
}

// workerIdle is how long a handler worker waits for a frame before it exits (a variable for tests). It is longer than the
// pause between the frames of a quiet link (a probe every second, a digest every five), so that those do not start and
// end a worker each time.
var workerIdle = 15 * time.Second

// Conn is one established, authenticated link to a peer machine.
type Conn struct {
	nc        net.Conn
	opts      Options
	peer      PeerInfo
	initiator bool

	br  *bufio.Reader
	dec frameDecoder // reader-owned

	queues [meshproto.NumClasses]*classQueue
	wake   chan struct{}

	hmu      sync.RWMutex
	handlers map[string]Handler
	now      map[string]func(body []byte) (reply []byte, ok bool) // see HandleNow

	pmu     sync.Mutex
	pending map[uint64]chan Frame
	corr    atomic.Uint64

	disp [meshproto.NumClasses]*dispatcher

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
	errMu  sync.Mutex
	err    error
	wg     sync.WaitGroup

	serving    atomic.Int64  // requests from the peer whose handler has not replied yet
	dropped    atomic.Uint64 // one-way frames dropped (no handler, or dispatch queue full)
	framesIn   atomic.Uint64
	framesOut  atomic.Uint64
	handlersWG sync.WaitGroup
}

// newConn runs the Hello exchange on an established TLS connection and starts the goroutines.
func newConn(nc *tls.Conn, o Options, initiator bool, testHello func(*meshproto.Hello)) (*Conn, error) {
	if o.HandshakeTimeout > 0 {
		_ = nc.SetDeadline(time.Now().Add(o.HandshakeTimeout))
	}
	state := nc.ConnectionState()
	want, err := o.PeerName(state)
	if err != nil {
		return nil, fmt.Errorf("link: peer identity: %w", err)
	}
	h := meshproto.Hello{
		Machine: o.Machine, MeshID: o.MeshID, Build: o.Build,
		ProtoMin: meshproto.ProtoMin, ProtoMax: meshproto.ProtoMax, Features: o.Features,
	}
	if testHello != nil {
		testHello(&h)
	}
	body, _ := json.Marshal(h)
	bp, err := encodeFrame(meshproto.ClassCtrl, 0, 0, meshproto.KindHello, body)
	if err != nil {
		return nil, err
	}
	_, err = nc.Write(*bp)
	putBuf(bp)
	if err != nil {
		return nil, fmt.Errorf("link: send hello: %w", err)
	}
	br := bufio.NewReaderSize(nc, 64<<10)
	f, err := decodeFrame(br)
	if err != nil {
		return nil, fmt.Errorf("link: read hello: %w", err)
	}
	if f.Kind != meshproto.KindHello {
		return nil, fmt.Errorf("%w: first frame is %q, not hello", ErrBadFrame, f.Kind)
	}
	var ph meshproto.Hello
	if err := json.Unmarshal(f.Body, &ph); err != nil {
		return nil, fmt.Errorf("%w: hello: %v", ErrBadFrame, err)
	}
	if ph.Machine != want {
		return nil, fmt.Errorf("%w: hello says %q, certificate says %q", ErrPeerMismatch, ph.Machine, want)
	}
	if o.MeshID != "" && ph.MeshID != o.MeshID {
		return nil, fmt.Errorf("%w: %q vs %q", ErrMeshMismatch, ph.MeshID, o.MeshID)
	}
	if ph.ProtoMin > ph.ProtoMax || ph.ProtoMax < meshproto.ProtoMin || ph.ProtoMin > meshproto.ProtoMax {
		return nil, fmt.Errorf("%w: peer speaks %d..%d, we speak %d..%d",
			ErrProtoMismatch, ph.ProtoMin, ph.ProtoMax, meshproto.ProtoMin, meshproto.ProtoMax)
	}
	_ = nc.SetDeadline(time.Time{})

	c := &Conn{
		nc: nc, opts: o, initiator: initiator, br: br,
		wake:     make(chan struct{}, 1),
		handlers: map[string]Handler{},
		pending:  map[uint64]chan Frame{},
		done:     make(chan struct{}),
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.peer = PeerInfo{
		Machine: ph.Machine, MeshID: ph.MeshID, Build: ph.Build,
		ProtoMin: ph.ProtoMin, ProtoMax: ph.ProtoMax,
		Proto: min(ph.ProtoMax, meshproto.ProtoMax),
		Addr:  nc.RemoteAddr().String(), Features: ph.Features,
	}
	for i := range c.queues {
		c.queues[i] = newClassQueue(o.QueueFrames, o.QueueBytes)
		c.disp[i] = &dispatcher{
			ch:  make(chan Frame, o.DispatchQueue),
			max: int32(o.HandlerConcurrency), idleFor: workerIdle,
		}
	}
	c.wg.Add(3)
	go c.readLoop()
	go c.writeLoop()
	go c.pingLoop()
	return c, nil
}

// Peer returns the verified identity of the machine at the other end.
func (c *Conn) Peer() PeerInfo { return c.peer }

// Initiator reports whether we dialled this connection (P06-R1).
func (c *Conn) Initiator() bool { return c.initiator }

// Done is closed when the link is down.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err returns why the link went down, or nil while it is up. After a local Close it is ErrClosed.
func (c *Conn) Err() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.err
}

// Close tears the link down. Pending Calls fail with ErrClosed.
func (c *Conn) Close() error {
	c.fail(ErrClosed)
	return nil
}

// Dropped is the number of one-way frames dropped for lack of a handler or dispatch room.
func (c *Conn) Dropped() uint64 { return c.dropped.Load() }

// Queued is the number of frames waiting in a class's send queue.
func (c *Conn) Queued(class meshproto.Class) int {
	if class >= meshproto.NumClasses {
		return 0
	}
	return c.queues[class].len()
}

// Idle reports that the link carries no work: none of our calls awaits a reply, no request from
// the peer is being handled, and nothing waits to be sent. A link being retired is closed once it
// is idle, so that no call in flight on it is lost.
func (c *Conn) Idle() bool {
	if c.serving.Load() > 0 {
		return false
	}
	c.pmu.Lock()
	n := len(c.pending)
	c.pmu.Unlock()
	if n > 0 {
		return false
	}
	for i := range c.queues {
		if c.queues[i].len() > 0 {
			return false
		}
	}
	return true
}

// Frames returns the number of frames read from and written to the link.
func (c *Conn) Frames() (in, out uint64) { return c.framesIn.Load(), c.framesOut.Load() }

func (c *Conn) fail(err error) {
	c.once.Do(func() {
		c.errMu.Lock()
		c.err = err
		c.errMu.Unlock()
		c.cancel()
		close(c.done)
		_ = c.nc.Close()
		for _, q := range c.queues {
			q.drain()
		}
	})
}

func (c *Conn) closedErr() error {
	if e := c.Err(); e != nil && !errors.Is(e, ErrClosed) {
		return fmt.Errorf("%w: %w", ErrClosed, e)
	}
	return ErrClosed
}

// Handle registers the handler for a frame kind, replacing any earlier one (nil removes it).
// Register handlers right after Dial/Accept: frames can arrive at once, and a request whose
// kind has no handler yet is answered unknown_kind.
func (c *Conn) Handle(kind string, h Handler) {
	c.hmu.Lock()
	if h == nil {
		delete(c.handlers, kind)
	} else {
		c.handlers[kind] = h
	}
	c.hmu.Unlock()
}

// HandleNow registers f for requests of a kind of the control class. The reader calls it itself, which saves waking a
// worker for a question that is answered from memory: f must neither block nor take long. When it reports false, the
// handler of the kind gets the request.
func (c *Conn) HandleNow(kind string, f func(body []byte) (reply []byte, ok bool)) {
	c.hmu.Lock()
	defer c.hmu.Unlock()
	if c.now == nil {
		c.now = map[string]func([]byte) ([]byte, bool){}
	}
	c.now[kind] = f
}

func (c *Conn) answerNow(q Frame) bool {
	if q.Class != meshproto.ClassCtrl || q.Flags&FlagRequest == 0 {
		return false
	}
	c.hmu.RLock()
	f := c.now[q.Kind]
	c.hmu.RUnlock()
	if f == nil {
		return false
	}
	b, ok := f(q.Body)
	if ok {
		c.replyNow(q, meshproto.KindReply, b)
	}
	return ok
}

// Send writes a one-way frame. It blocks up to Options.SendTimeout on a full class queue and
// then returns ErrBusy.
func (c *Conn) Send(class meshproto.Class, kind string, body []byte) error {
	return c.SendContext(context.Background(), class, kind, body)
}

// SendContext is Send with a context.
func (c *Conn) SendContext(ctx context.Context, class meshproto.Class, kind string, body []byte) error {
	return c.enqueue(ctx, class, 0, 0, kind, body)
}

func (c *Conn) enqueue(ctx context.Context, class meshproto.Class, flags uint8, corr uint64, kind string, body []byte) error {
	select {
	case <-c.done:
		return c.closedErr()
	default:
	}
	bp, err := encodeFrame(class, flags, corr, kind, body)
	if err != nil {
		return err
	}
	if err := c.queues[class].push(ctx, c.done, c.opts.SendTimeout, bp); err != nil {
		putBuf(bp)
		if errors.Is(err, errConnDone) {
			return c.closedErr()
		}
		return err
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return nil
}

// Call sends a request and waits for the matching reply. When the peer answers with a KindError
// frame, replyKind is KindError, reply is the ErrorBody JSON and err is a *RemoteError.
func (c *Conn) Call(ctx context.Context, class meshproto.Class, kind string, body []byte) (replyKind string, reply []byte, err error) {
	id := c.corr.Add(1)
	ch := make(chan Frame, 1)
	c.pmu.Lock()
	select {
	case <-c.done:
		c.pmu.Unlock()
		return "", nil, c.closedErr()
	default:
	}
	c.pending[id] = ch
	c.pmu.Unlock()
	forget := func() {
		c.pmu.Lock()
		delete(c.pending, id)
		c.pmu.Unlock()
	}
	if err := c.enqueue(ctx, class, FlagRequest, id, kind, body); err != nil {
		forget()
		return "", nil, err
	}
	select {
	case f := <-ch:
		if f.Kind == meshproto.KindError {
			var eb meshproto.ErrorBody
			if json.Unmarshal(f.Body, &eb) != nil {
				eb = meshproto.ErrorBody{Code: "internal", Message: "undecodable error body"}
			}
			return f.Kind, f.Body, &RemoteError{Code: eb.Code, Message: eb.Message}
		}
		return f.Kind, f.Body, nil
	case <-ctx.Done():
		forget()
		return "", nil, ctx.Err()
	case <-c.done:
		forget()
		return "", nil, c.closedErr()
	}
}

func (c *Conn) readLoop() {
	defer c.wg.Done()
	for {
		f, err := c.dec.decode(c.br)
		if err != nil {
			c.fail(fmt.Errorf("link: read: %w", err))
			return
		}
		c.framesIn.Add(1)
		switch {
		case f.Kind == meshproto.KindReply || f.Kind == meshproto.KindError:
			c.pmu.Lock()
			ch := c.pending[f.Corr]
			delete(c.pending, f.Corr)
			c.pmu.Unlock()
			if ch != nil {
				ch <- f
			}
		case f.Kind == meshproto.KindPing && f.Flags&FlagRequest != 0:
			c.replyNow(f, meshproto.KindReply, nil)
		case f.Kind == meshproto.KindHello:
			// A repeated hello is harmless; ignore.
		case c.answerNow(f):
		default:
			c.dispatch(f)
		}
	}
}

// dispatch hands a frame to its class's handler pool. When the pool's queue is full the reader
// waits (so TCP pushes back on the sender) for up to SendTimeout, then answers "busy" or, for a
// one-way frame, drops and counts it. Handlers run on their own goroutines, so this wait only
// happens when HandlerConcurrency handlers and DispatchQueue frames are already outstanding.
func (c *Conn) dispatch(f Frame) {
	d := c.disp[f.Class]
	select {
	case d.ch <- f:
		c.spawnWorker(d)
		return
	default:
	}
	c.spawnWorker(d)
	t := time.NewTimer(c.opts.SendTimeout)
	defer t.Stop()
	select {
	case d.ch <- f:
		c.spawnWorker(d)
	case <-t.C:
		if f.Flags&FlagRequest != 0 {
			c.replyNow(f, meshproto.KindError, errBody("busy", "handler queue full"))
		} else {
			c.dropped.Add(1)
		}
	case <-c.done:
	}
}

// replyNow answers without ever blocking the reader. If the class queue is full the reply is
// dropped and the caller will time out.
func (c *Conn) replyNow(req Frame, kind string, body []byte) {
	bp, err := encodeFrame(req.Class, 0, req.Corr, kind, body)
	if err != nil {
		return
	}
	if !c.queues[req.Class].tryPush(bp) {
		putBuf(bp)
		return
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func errBody(code, msg string) []byte {
	b, _ := json.Marshal(meshproto.ErrorBody{Code: code, Message: msg})
	return b
}

// spawnWorker starts a handler worker for d unless one is idle or max are running. It is called
// after every frame is queued, so a queued frame always has a worker that will take it: a worker
// that times out checks the queue once more after it stops counting itself as idle.
func (c *Conn) spawnWorker(d *dispatcher) {
	if d.idle.Load() > 0 {
		return
	}
	for {
		n := d.workers.Load()
		if n >= d.max {
			return
		}
		if d.workers.CompareAndSwap(n, n+1) {
			break
		}
	}
	c.handlersWG.Add(1)
	go c.worker(d)
}

func (c *Conn) worker(d *dispatcher) {
	defer c.handlersWG.Done()
	t := time.NewTimer(d.idleFor)
	defer t.Stop()
	for {
		d.idle.Add(1)
		select {
		case f := <-d.ch:
			d.idle.Add(-1)
			c.runHandler(f)
			t.Reset(d.idleFor)
			continue
		case <-t.C:
		case <-c.done:
		}
		d.idle.Add(-1)
		d.workers.Add(-1)
		select {
		case <-c.done:
			return
		default:
		}
		// A frame queued after our last receive, while the dispatcher still saw us idle.
		select {
		case f := <-d.ch:
			d.workers.Add(1)
			c.runHandler(f)
			t.Reset(d.idleFor)
		default:
			return
		}
	}
}

func (c *Conn) runHandler(f Frame) {
	c.hmu.RLock()
	h := c.handlers[f.Kind]
	c.hmu.RUnlock()
	isReq := f.Flags&FlagRequest != 0
	if isReq {
		c.serving.Add(1)
		defer c.serving.Add(-1) // after the reply is queued: Idle then waits for the queue
	}
	if h == nil {
		if isReq {
			c.reply(f, meshproto.KindError, errBody("unknown_kind", "no handler for "+f.Kind))
		} else {
			c.dropped.Add(1)
		}
		return
	}
	var (
		out []byte
		err error
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("handler panic: %v", r)
			}
		}()
		out, err = h(c.ctx, f.Body)
	}()
	if !isReq {
		return
	}
	if err != nil {
		code := "internal"
		var ce interface{ ErrorCode() string }
		if errors.As(err, &ce) && ce.ErrorCode() != "" {
			code = ce.ErrorCode()
		}
		c.reply(f, meshproto.KindError, errBody(code, err.Error()))
		return
	}
	c.reply(f, meshproto.KindReply, out)
}

func (c *Conn) reply(req Frame, kind string, body []byte) {
	err := c.enqueue(c.ctx, req.Class, 0, req.Corr, kind, body)
	if errors.Is(err, ErrFrameTooLarge) {
		err = c.enqueue(c.ctx, req.Class, 0, req.Corr, meshproto.KindError, errBody("internal", "reply too large"))
	}
	_ = err // link down or busy: the caller times out or sees the link die
}

// next picks the next frame to write: CTRL strictly first, then weighted round-robin.
func (c *Conn) next(pos *int) *[]byte {
	if b := c.queues[meshproto.ClassCtrl].pop(); b != nil {
		return b
	}
	sched := *wrrSchedule.Load()
	for i := 0; i < len(sched); i++ {
		idx := (*pos + i) % len(sched)
		if b := c.queues[sched[idx]].pop(); b != nil {
			*pos = (idx + 1) % len(sched)
			return b
		}
	}
	return nil
}

func (c *Conn) writeLoop() {
	defer c.wg.Done()
	w := bufio.NewWriterSize(c.nc, 64<<10)
	var (
		pos   int
		idle  int
		first time.Time // when the oldest unflushed byte was buffered
	)
	flush := func() bool {
		if w.Buffered() == 0 {
			return true
		}
		if err := w.Flush(); err != nil {
			c.fail(fmt.Errorf("link: write: %w", err))
			return false
		}
		return true
	}
	for {
		b := c.next(&pos)
		if b != nil {
			if w.Buffered() == 0 {
				first = time.Now()
			}
			_, err := w.Write(*b)
			putBuf(b)
			if err != nil {
				c.fail(fmt.Errorf("link: write: %w", err))
				return
			}
			c.framesOut.Add(1)
			continue
		}
		// Queues are empty. Give concurrent producers a few scheduler turns to add to this
		// batch (a timer wait of FlushIdle costs milliseconds of wake-up latency on a loaded
		// host, so we yield instead), then flush.
		if w.Buffered() > 0 {
			if c.opts.FlushIdle > 0 && idle < yieldsBeforeFlush && time.Since(first) < c.opts.FlushIdle {
				idle++
				runtime.Gosched()
				continue
			}
			idle = 0
			if !flush() {
				return
			}
			continue
		}
		idle = 0
		select {
		case <-c.wake:
		case <-c.done:
			return
		}
	}
}

func (c *Conn) pingLoop() {
	defer c.wg.Done()
	t := wheel.NewTicker(c.opts.PingInterval)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(c.ctx, c.opts.DeadTimeout)
		_, _, err := c.Call(ctx, meshproto.ClassCtrl, meshproto.KindPing, nil)
		cancel()
		if err != nil {
			select {
			case <-c.done:
			default:
				c.fail(fmt.Errorf("%w (%v)", ErrPeerDead, err))
			}
			return
		}
	}
}
