// Package router is the W1 subset of PRD-08, the message router.
//
// A SendMessage written to a peer socket arrives here as one NDJSON line plus the
// name derived from the socket it was written to (an entity ID, "@alias", "@all",
// "@machine:<name>" or "@group:<name>"). The router resolves the destination in the registry, works out who
// the sender is, rewrites from/from-name so a reply goes back through this machine's
// peer socket for the sender, and delivers by dialing the destination session's own
// messaging socket (write line + '\n', close).
//
// # What the router can and cannot prove about the sender
//
// The only identity evidence in a line is its top-level `from`. A unix-socket writer can
// put any text there, and Handle receives no peer credentials, so the router CANNOT prove
// that the connection's writer really is the entity whose socket path it claims. What it
// does guarantee is narrower:
//
//   - the delivered line carries the peer-socket address of the entity that the top-level
//     `from` maps to, never the text the writer put in the content's from= / from-name=
//     attributes (those are overwritten from the registry, so a body cannot smuggle a
//     different return address or display name past the top-level one);
//   - duplicate top-level `from` members are all replaced;
//   - a `from` that matches no registered entity is not trusted as anyone: it becomes a
//     fresh ext entity named after a hash of the claimed path, so replies go to that path
//     and cannot collide with a real entity's ID (a hash collision with an existing
//     non-ext entity is rejected as busy).
//
// Authenticating the writer (SO_PEERCRED uid/pid against the entity's pid) belongs to the
// peers package, which owns the accept loop; it could refuse lines before they get here.
//
// Not in the router itself: the durable spool and therefore the `queued` result (see Queued) and the
// inter-machine relay; both live in package mesh, which the router reaches through Config.Remote.
// The @rsap control entity answers only when Config.Control is set.
package router

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// Code is the outcome of one routing attempt. It is a string, so it encodes in JSON as
// itself.
type Code string

const (
	Delivered          Code = "delivered"
	UnknownDestination Code = "unknown_destination"
	Unreachable        Code = "unreachable"
	TooLarge           Code = "too_large"
	Busy               Code = "busy"
	LoopDetected       Code = "loop_detected"

	// Queued means "durably accepted, not yet delivered" (PRD-08 P08-R6). Produced from W2 on,
	// for a line to an entity another machine owns (Config.Remote).
	Queued Code = "queued"

	// Extensions to the PRD list.
	Waiting   Code = "waiting"   // Observe only: in the recipient's inbox (paced delivery, inbox.go)
	Moved     Code = "moved"     // the session is on another machine now; Detail is its new ID
	Malformed Code = "malformed" // the line is not a cross-session line with a from
	Partial   Code = "partial"   // a broadcast where some but not all recipients delivered
)

// Result is the one JSON line written back to the sender.
type Result struct {
	Result     Code            `json:"result"`
	MsgID      string          `json:"msg_id,omitempty"`
	TraceID    string          `json:"trace_id,omitempty"`
	To         string          `json:"to,omitempty"`
	Detail     string          `json:"detail,omitempty"`
	Hops       int             `json:"hops,omitempty"`
	Recipients int             `json:"recipients,omitempty"` // broadcasts only
	Counts     map[Code]int    `json:"counts,omitempty"`     // broadcasts only
	Failed     map[string]Code `json:"failed,omitempty"`     // broadcasts only: id -> code
}

// Envelope is router-level metadata that travels beside a line, never inside it. A relay
// (W2) passes the Hops it received; Handle uses a zero Envelope.
type Envelope struct {
	// As sends in the name of a session of this machine, for what RSAP passes on about it. There is no receipt: the
	// session did not send it, and must not be told when it is dropped.
	As entity.ID
	// Local is the session of this machine that sends the message, when the daemon has established it by other means than
	// the line's from (a call of the MCP server by another coding agent). Unlike As, it is told what becomes of it.
	Local   entity.ID
	Hops    int    // router hops already crossed
	TraceID string // rsap_trace_id; generated when empty
	MsgID   string // the ID the message has on the machine it comes from, for a line that carries none
	// Sender, when set, names the sending entity directly (a line that came from another
	// machine: the mesh has already checked that the link's machine owns it). The router then
	// looks the sender up by ID and does not guess it from the line's `from` path, which is a
	// path on the OTHER machine and could collide with a local session's socket. If the ID is not
	// in the registry the router falls back to the from-path logic.
	Sender entity.ID
	// Group, when set, keeps the messages submitted with it in order across a failure (see Group).
	Group *Group
	// Control marks a message from @rsap itself, whatever the line's from says. Only the daemon sets it: a
	// line that merely names the control socket is an ordinary unknown sender.
	Control bool
}

// MaxHops is the number of router hops after which a message is dropped (P08-R9).
const MaxHops = 8

// Waker starts a stopped session and hands it the lines that were addressed to it. The
// spawner satisfies it. Wake is called once per batch, with the lines in arrival order
// (each without the trailing newline).
type Waker interface {
	Wake(ctx context.Context, id entity.ID, lines [][]byte) error
}

// Config configures New. Zero values get the defaults in the comments.
type Config struct {
	Registry      *registry.Registry
	Machine       string
	PeerSocketFor func(e entity.Entity) string // peer socket that stands for e on this machine; "" falls back to e.Socket
	Waker         Waker                        // nil: stopped recipients are unreachable
	// Other hands a line to a session of another coding agent, which has no messaging socket (PRD-37). An error that is
	// os.ErrNotExist means that it does not run.
	Other func(ctx context.Context, id entity.ID, line []byte) error

	// Before is asked before a line is written to a session of this machine, on every delivery, so it must be quick for a
	// session it has nothing to say about. An error that is ECONNREFUSED sends the line to the Waker, any other is the
	// reason why the session is unreachable.
	Before func(id entity.ID) error

	DeliverTimeout time.Duration // 5s: dial + write into a session socket
	SendTimeout    time.Duration // 2s: how long a full shard queue may hold the sender before busy
	MaxLine        int           // 1 MiB
	Rate           float64       // 200 messages/s per sender; negative disables
	Burst          int           // 400

	// Optional tuning.
	Shards      int           // GOMAXPROCS*4
	QueueDepth  int           // 256 jobs per shard
	WakeBatch   time.Duration // 25ms: collection window before a Wake call
	WakeTimeout time.Duration // 60s: bound on one Wake call
	ExtTTL      time.Duration // 1h: life of an auto-registered ext sender
	MaxExt      int           // 4096 live ext senders; more => busy
	Now         func() time.Time
	// Dial opens the destination's messaging socket. Default: unix dial with DeliverTimeout.
	Dial func(ctx context.Context, socket string) (net.Conn, error)
	// Remote forwards a line for an entity owned by ANOTHER machine (W2). It receives the line
	// exactly as the sender wrote it (the owning machine rewrites `from` for itself), the
	// sender entity and the hop count, and returns the result to report: normally Queued (the
	// message is in the durable spool), or UnknownDestination / Busy. nil means such entities are
	// Unreachable, as in W1.
	// msgID is the line's msg_id, or the one the router gave it.
	Remote func(to, sender entity.Entity, line []byte, hops int, msgID string) (Code, string)
	// Observe, when set, is told what became of every message a session or the CLI on THIS machine sent
	// (one from another machine is observed there), once per recipient. Waiting means it is in the
	// recipient's inbox and another call follows. line is only valid during the call.
	Observe func(sender entity.Entity, line []byte, res Result)
	// Control answers a line sent to @rsap (PRD-03 P03-R4a, PRD-14 P14-R10): it returns the live
	// machine table, which the router sends back to the sender as a cross-session message from
	// ControlSocket (the path of the @rsap peer socket, so a reply to it lands here again). nil
	// keeps @rsap unknown_destination.
	Control       func(ctx context.Context) string
	ControlSocket string
}

// Stats is a snapshot of the router's counters. Counts are per delivery attempt (a
// broadcast counts once per recipient).
type Stats struct {
	Accepted           int64 // lines handed to Handle/Submit
	Delivered          int64
	UnknownDestination int64
	Unreachable        int64
	TooLarge           int64
	Busy               int64
	LoopDetected       int64
	Malformed          int64
	Queued             int64 // accepted for another machine and spooled (W2)
	Wakes              int64 // Waker.Wake calls
	WakeLines          int64 // lines handed to Wake
	ExtRegistered      int64
	Broadcasts         int64
}

type counters struct {
	accepted, delivered, unknown, unreachable, tooLarge, busy, loops, malformed, queued atomic.Int64
	wakes, wakeLines, ext, broadcasts                                                   atomic.Int64
}

// Router routes lines. Create with New, release with Close.
type Router struct {
	cfg    Config
	ctx    context.Context
	cancel context.CancelFunc
	quit   chan struct{}
	closed atomic.Bool
	once   sync.Once
	wg     sync.WaitGroup
	shards []*shard
	st     counters
	pace   atomic.Pointer[Pacing]
	inbox  inboxes

	rl rateLimiter

	idxMu sync.RWMutex
	idx   map[string]entity.ID // socket path -> entity (validated against the registry on use)

	sockIdx atomic.Pointer[sockIndex] // every socket path of the latest snapshot seen on a miss

	extMu sync.Mutex
	ext   map[entity.ID]time.Time // auto-registered senders -> expiry
}

// New starts a router. Registry and Machine are required.
func New(cfg Config) *Router {
	if cfg.DeliverTimeout <= 0 {
		cfg.DeliverTimeout = 5 * time.Second
	}
	if cfg.SendTimeout <= 0 {
		cfg.SendTimeout = 2 * time.Second
	}
	if cfg.MaxLine <= 0 {
		cfg.MaxLine = 1 << 20
	}
	if cfg.Rate == 0 {
		cfg.Rate = 200
	}
	if cfg.Burst <= 0 {
		cfg.Burst = 400
	}
	if cfg.Shards <= 0 {
		cfg.Shards = runtime.GOMAXPROCS(0) * 4
	}
	if cfg.QueueDepth <= 0 {
		cfg.QueueDepth = 256
	}
	if cfg.WakeBatch <= 0 {
		cfg.WakeBatch = 25 * time.Millisecond
	}
	if cfg.WakeTimeout <= 0 {
		cfg.WakeTimeout = 60 * time.Second
	}
	if cfg.ExtTTL <= 0 {
		cfg.ExtTTL = time.Hour
	}
	if cfg.MaxExt <= 0 {
		cfg.MaxExt = 4096
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Router{cfg: cfg, ctx: ctx, cancel: cancel, quit: make(chan struct{}),
		idx: map[string]entity.ID{}, ext: map[entity.ID]time.Time{}}
	r.rl.init(cfg.Rate, cfg.Burst, cfg.Now)
	r.inbox.r = r
	r.SetPacing(Pacing{})
	r.shards = make([]*shard, cfg.Shards)
	for i := range r.shards {
		s := &shard{r: r, ch: make(chan *job, cfg.QueueDepth), done: make(chan *wakeState), waking: map[entity.ID]*wakeState{}}
		r.shards[i] = s
		r.wg.Add(1)
		go s.run()
	}
	r.wg.Add(1)
	go r.janitor()
	return r
}

// Close stops every goroutine the router started. Jobs still queued are answered
// unreachable. It is safe to call more than once.
func (r *Router) Close() {
	r.once.Do(func() {
		r.closed.Store(true)
		r.inbox.close()
		close(r.quit)
		r.cancel()
		r.wg.Wait()
		r.drain()
	})
}

// Stats returns a snapshot of the counters.
func (r *Router) Stats() Stats {
	c := &r.st
	return Stats{c.accepted.Load(), c.delivered.Load(), c.unknown.Load(), c.unreachable.Load(),
		c.tooLarge.Load(), c.busy.Load(), c.loops.Load(), c.malformed.Load(), c.queued.Load(),
		c.wakes.Load(), c.wakeLines.Load(), c.ext.Load(), c.broadcasts.Load()}
}

func (r *Router) count(c Code) {
	switch c {
	case Delivered:
		r.st.delivered.Add(1)
	case UnknownDestination:
		r.st.unknown.Add(1)
	case Unreachable:
		r.st.unreachable.Add(1)
	case TooLarge:
		r.st.tooLarge.Add(1)
	case Busy:
		r.st.busy.Add(1)
	case Queued:
		r.st.queued.Add(1)
	case LoopDetected:
		r.st.loops.Add(1)
	case Malformed:
		r.st.malformed.Add(1)
	}
}

// Handle routes one line and returns one JSON result line (no trailing newline). It
// returns when the line has been delivered, handed to a wake, or rejected. Lines handled
// one after another by the same caller are delivered in that order; to pipeline several
// lines from one connection use Submit.
func (r *Router) Handle(ctx context.Context, dest string, line []byte) []byte {
	return r.HandleEnv(ctx, dest, line, Envelope{})
}

// HandleEnv is Handle with router metadata (hop count) from a relay.
func (r *Router) HandleEnv(ctx context.Context, dest string, line []byte, env Envelope) []byte {
	// Handle waits for the result anyway, so when the destination's shard is idle the
	// delivery runs on this goroutine: no shard hand-off, no wake-up of another thread
	// (see dispatch). Submit never does this, because it must return before delivery.
	ch := make(chan []byte, 1)
	r.submit(ctx, dest, line, env, true, func(res Result) { ch <- r.encode(res) })
	select {
	case b := <-ch:
		return b
	case <-ctx.Done():
		return r.encode(Result{Result: Busy, Detail: "canceled while waiting: " + ctx.Err().Error()})
	}
}

// Submit validates and enqueues line synchronously (so successive Submit calls from one
// goroutine are delivered in call order) and returns a channel that yields exactly one
// result line when delivery finishes.
func (r *Router) Submit(ctx context.Context, dest string, line []byte) <-chan []byte {
	return r.SubmitEnv(ctx, dest, line, Envelope{})
}

// SubmitEnv is Submit with router metadata.
func (r *Router) SubmitEnv(ctx context.Context, dest string, line []byte, env Envelope) <-chan []byte {
	ch := make(chan []byte, 1)
	r.submit(ctx, dest, line, env, false, func(res Result) { ch <- r.encode(res) })
	return ch
}

// SubmitFunc is Submit with a callback instead of a channel. done is called exactly once, possibly
// before SubmitFunc returns, and must not block. The line may be reused once SubmitFunc returns.
func (r *Router) SubmitFunc(ctx context.Context, dest string, line []byte, env Envelope, done func(Result)) {
	r.submit(ctx, dest, line, env, false, done)
}

func (r *Router) encode(res Result) []byte {
	if b, ok := appendResult(make([]byte, 0, 160), &res); ok {
		return b
	}
	b, err := json.Marshal(res)
	if err != nil { // cannot happen for these types
		return []byte(`{"result":"unreachable","detail":"encode"}`)
	}
	return b
}

// plainJSON reports whether s needs no escaping in a JSON string as encoding/json writes it
// (which also escapes <, > and & and the U+2028/9 separators): printable ASCII only.
func plainJSON(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c >= 0x7f || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return false
		}
	}
	return true
}

// appendResult writes res exactly as json.Marshal would, without reflection. It reports
// false (writing nothing useful) for what it does not handle: broadcast maps and strings
// that need escaping. The caller then falls back to json.Marshal.
func appendResult(b []byte, res *Result) ([]byte, bool) {
	if res.Counts != nil || res.Failed != nil || !plainJSON(string(res.Result)) || !plainJSON(res.MsgID) ||
		!plainJSON(res.TraceID) || !plainJSON(res.To) || !plainJSON(res.Detail) {
		return nil, false
	}
	b = append(b, `{"result":"`...)
	b = append(b, res.Result...)
	b = append(b, '"')
	str := func(k, v string) {
		if v != "" {
			b = append(b, ',', '"')
			b = append(b, k...)
			b = append(b, '"', ':', '"')
			b = append(b, v...)
			b = append(b, '"')
		}
	}
	str("msg_id", res.MsgID)
	str("trace_id", res.TraceID)
	str("to", res.To)
	str("detail", res.Detail)
	if res.Hops != 0 {
		b = append(b, `,"hops":`...)
		b = strconv.AppendInt(b, int64(res.Hops), 10)
	}
	if res.Recipients != 0 {
		b = append(b, `,"recipients":`...)
		b = strconv.AppendInt(b, int64(res.Recipients), 10)
	}
	return append(b, '}'), true
}

// ------------------------------------------------------------------ admission

func (r *Router) reject(done func(Result), base Result, c Code, detail string) {
	base.Result, base.Detail = c, detail
	r.count(c)
	done(base)
}

func (r *Router) submit(ctx context.Context, dest string, line []byte, env Envelope, inline bool, done func(Result)) {
	r.st.accepted.Add(1)
	var base Result
	if r.closed.Load() {
		r.reject(done, base, Unreachable, "router closed")
		return
	}
	if len(line) > r.cfg.MaxLine {
		r.reject(done, base, TooLarge, "line exceeds max_line")
		return
	}
	sc, err := wire.Scan(line)
	if err != nil {
		r.reject(done, base, Malformed, err.Error())
		return
	}
	from, err := sc.From()
	if err != nil {
		r.reject(done, base, Malformed, err.Error())
		return
	}
	if base.MsgID = sc.MsgID(); base.MsgID == "" {
		base.MsgID = env.MsgID
	}
	if base.MsgID == "" {
		// P08-R12: the line is not edited to add one (its bytes stay Claude's); the id is
		// for the result and for W2 dedup only.
		base.MsgID = wire.NewMsgID()
	}
	base.TraceID = env.TraceID
	if base.TraceID == "" {
		base.TraceID = wire.NewMsgID()
	}
	base.Hops = env.Hops + 1
	if base.Hops > MaxHops {
		r.reject(done, base, LoopDetected, "more than 8 router hops")
		return
	}

	var sender entity.Entity
	var code Code
	var detail string
	if env.Control {
		sender = entity.Entity{ID: entity.ID(r.cfg.Machine + "/@rsap"), Machine: r.cfg.Machine, Alias: "rsap", Role: entity.RoleExt, Socket: r.cfg.ControlSocket}
	} else if as := cmp.Or(env.As, env.Local); as != "" {
		if e, ok := r.cfg.Registry.Get(as); ok {
			sender = *e
		} else {
			code, detail = Malformed, "no session "+string(as)
		}
	} else if env.Sender != "" {
		if e, ok := r.cfg.Registry.Get(env.Sender); ok {
			sender = *e
		} else if m, _, ok := env.Sender.Split(); ok && m != r.cfg.Machine {
			// Not in this registry (not synced yet, or an ext sender, which is never replicated):
			// name it by the ID the mesh vouched for. Never guess it from the line's from path: the
			// remote writer controls that path, and it may name a LOCAL session's socket (threat
			// review S-2).
			sender = entity.Entity{ID: env.Sender, Machine: m, Role: entity.RoleExt, Status: entity.StatusIdle}
		} else {
			code, detail = Malformed, "bad sender id "+string(env.Sender)
		}
	} else {
		sender, code, detail = r.senderFor(from)
	}
	if code != "" {
		r.reject(done, base, code, detail)
		return
	}
	if strings.TrimSpace(dest) == "@rsap" && r.cfg.Control != nil {
		r.replyControl(ctx, sender, base, done)
		return
	}
	targets, bcast, code, detail := r.resolve(dest, sender)
	if env.Sender != "" && !bcast && code == "" {
		if e, ok := r.cfg.Registry.Get(entity.ID(dest)); ok && e.MovedTo() != "" { // see follow
			to := targets[0].ID
			if to == e.ID {
				to = e.MovedTo()
			}
			r.reject(done, withTo(base, e.ID), Moved, string(to))
			return
		}
	}
	key := ""
	var queued func(entity.ID) func()
	if env.Sender != "" {
		key = string(sender.ID) + " " + base.MsgID
	} else if r.cfg.Observe != nil && !env.Control && env.As == "" {
		// line belongs to the caller again once submit returns, but a paced or woken delivery ends
		// later, so those are reported with a copy.
		kept := line
		if r.Paced() || r.cfg.Waker != nil {
			kept = append([]byte(nil), line...)
		}
		queued = func(id entity.ID) func() {
			return func() {
				res := withTo(base, id)
				res.Result = Waiting
				r.cfg.Observe(sender, kept, res)
			}
		}
		if !bcast {
			answer, to := done, dest
			done = func(res Result) {
				if res.To == "" {
					res.To = to
				}
				r.cfg.Observe(sender, kept, res)
				answer(res)
			}
		}
	}
	if queued == nil {
		queued = func(entity.ID) func() { return nil }
	}
	if code != "" {
		r.reject(done, base, code, detail)
		return
	}
	if !bcast && !r.rl.take(sender.ID, 1) {
		r.reject(done, withTo(base, targets[0].ID), Busy, "sender rate limit")
		return
	}
	if !bcast && r.isRemote(targets[0]) && r.cfg.Remote != nil {
		// Another machine owns the destination: hand the ORIGINAL line to the mesh, which spools
		// it durably and delivers it in order. That machine's router rewrites `from`.
		c, d := r.cfg.Remote(targets[0], sender, line, base.Hops, base.MsgID)
		r.reject(done, withTo(base, targets[0].ID), c, d)
		return
	}
	peer := ""
	if r.cfg.PeerSocketFor != nil && !env.Control {
		peer = r.cfg.PeerSocketFor(sender)
	}
	if peer == "" {
		peer = sender.Socket
	}
	out := append(sc.RewriteFrom("uds:"+peer, displayFrom(sender)), '\n')

	if !bcast {
		if r.cfg.Remote != nil && r.cfg.Waker != nil && env.Sender == "" {
			done = r.follow(sender, append([]byte(nil), line...), !env.Control && env.As == "", done)
		}
		r.dispatch(ctx, targets[0], out, base, inline, key, env.Group, queued(targets[0].ID), done)
		return
	}
	r.st.broadcasts.Add(1)
	col := &collector{r: r, base: base, left: len(targets), total: len(targets), done: done}
	child := col.child
	kept, observed := append([]byte(nil), line...), !env.Control && env.As == ""
	if env.Sender == "" && observed && r.cfg.Observe != nil {
		child = func(res Result) { r.cfg.Observe(sender, kept, res); col.child(res) }
	}
	if r.cfg.Remote != nil && r.cfg.Waker != nil && env.Sender == "" {
		child = r.follow(sender, kept, observed, child)
	}
	for _, e := range targets {
		if !r.rl.take(sender.ID, 1) { // one token per recipient
			r.reject(child, withTo(base, e.ID), Busy, "sender rate limit")
			continue
		}
		if r.isRemote(e) && r.cfg.Remote != nil {
			c, d := r.cfg.Remote(e, sender, line, base.Hops, base.MsgID)
			r.reject(child, withTo(base, e.ID), c, d)
			continue
		}
		r.dispatch(ctx, e, out, base, false, key, nil, queued(e.ID), child)
	}
}

// follow sends a message that waited while its session moved (Moved) after it. A message from another machine is not
// passed on here: its machine gets the new ID as the answer and sends it there, since only it speaks for its sessions.
func (r *Router) follow(sender entity.Entity, line []byte, observed bool, done func(Result)) func(Result) {
	return func(res Result) {
		if res.Result != Moved {
			done(res)
			return
		}
		if observed && r.cfg.Observe != nil {
			r.cfg.Observe(sender, line, res)
		}
		to := entity.Entity{ID: entity.ID(res.Detail)}
		to.Machine, _, _ = to.ID.Split()
		if e, ok := r.cfg.Registry.Snapshot().Follow(to.ID); ok {
			to = *e
		}
		c, d := r.cfg.Remote(to, sender, line, res.Hops, res.MsgID)
		r.reject(done, withTo(res, to.ID), c, d)
	}
}

// replyControl answers a line sent to @rsap with the machine table, as a message to the sender.
func (r *Router) replyControl(ctx context.Context, sender entity.Entity, base Result, done func(Result)) {
	if r.isRemote(sender) {
		r.reject(done, base, UnknownDestination, "@rsap answers local senders only")
		return
	}
	if !r.rl.take(sender.ID, 1) {
		r.reject(done, withTo(base, sender.ID), Busy, "sender rate limit")
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode("<cross-session-message from=\"uds:" + r.cfg.ControlSocket + "\" from-name=\"rsap\">" +
		r.cfg.Control(ctx) + "</cross-session-message>")
	out := []byte(`{"msgV":1,"msg_id":"` + wire.NewMsgID() + `","type":"user","priority":"next","from":"uds:` +
		r.cfg.ControlSocket + `","message":{"role":"user","content":` + string(bytes.TrimSpace(buf.Bytes())) + "}}\n")
	r.dispatch(ctx, sender, out, base, false, "", nil, nil, done)
}

func (r *Router) isRemote(e entity.Entity) bool { return e.Machine != "" && e.Machine != r.cfg.Machine }

func withTo(b Result, id entity.ID) Result { b.To = string(id); return b }

func displayFrom(e entity.Entity) string {
	if e.Alias != "" {
		return e.Alias
	}
	if e.Label != entity.LabelNone {
		return "[" + string(e.Label) + "] " + string(e.ID)
	}
	return string(e.ID)
}

// dispatch delivers one rewritten line: through the destination's inbox when delivery is paced
// (inbox.go), else at once.
func (r *Router) dispatch(ctx context.Context, e entity.Entity, wire []byte, base Result, inline bool, key string, g *Group, queued func(), done func(Result)) {
	if !r.isRemote(e) && (r.Paced() || g != nil || r.inbox.active.Load() > 0) {
		r.inbox.offer(ctx, e, wire, base, inline, key, g, queued, done)
		return
	}
	r.dispatchNow(ctx, e, wire, base, inline, done)
}

// dispatchNow hands one rewritten line to the shard that owns the destination.
//
// inline (Handle only) lets the caller's goroutine do the delivery itself when the shard has
// nothing pending: pending counts jobs that were accepted for the shard and have not been
// answered, so zero means no earlier line from any caller is waiting and no wake is in
// flight (a wake keeps its jobs pending until it ends). A caller that submitted a line
// earlier and is still waiting for its answer always sees pending > 0 and goes through the
// shard, so per-sender order is kept. Anything the inline path cannot finish by itself (a
// stopped destination, a refused connection: both lead to a wake) is handed to the shard.
func (r *Router) dispatchNow(ctx context.Context, e entity.Entity, wire []byte, base Result, inline bool, done func(Result)) {
	if e.Machine != "" && e.Machine != r.cfg.Machine {
		r.reject(done, withTo(base, e.ID), Unreachable, "entity is on machine "+e.Machine+"; inter-machine relay is not in W1")
		return
	}
	s := r.shards[shardIndex(e.ID, len(r.shards))]
	j := &job{ctx: ctx, id: e.ID, wire: wire, base: withTo(base, e.ID), done: done, r: r, s: s}
	if inline && s.pending.CompareAndSwap(0, 1) {
		if s.deliver(j) {
			return
		}
	} else {
		s.pending.Add(1)
	}
	select {
	case s.ch <- j:
	default:
		t := time.NewTimer(r.cfg.SendTimeout)
		select {
		case s.ch <- j:
			t.Stop()
		case <-t.C:
			j.finish(Busy, "destination queue full")
			return
		case <-ctx.Done():
			t.Stop()
			j.finish(Busy, "canceled while queueing")
			return
		case <-r.quit:
			t.Stop()
			j.finish(Unreachable, "router closed")
			return
		}
	}
	if r.closed.Load() { // Close may already have drained; drain is idempotent
		r.drain()
	}
}

func shardIndex(id entity.ID, n int) int {
	h := uint32(2166136261)
	for i := 0; i < len(id); i++ {
		h = (h ^ uint32(id[i])) * 16777619
	}
	return int(h % uint32(n))
}

func (r *Router) drain() {
	for _, s := range r.shards {
		for {
			select {
			case j := <-s.ch:
				j.finish(Unreachable, "router closed")
			default:
				goto next
			}
		}
	next:
	}
}

// ------------------------------------------------------------------ destination

func (r *Router) resolve(dest string, sender entity.Entity) (ts []entity.Entity, bcast bool, code Code, detail string) {
	d := strings.TrimSpace(dest)
	d = strings.TrimPrefix(strings.TrimPrefix(d, "[REMOTE]"), "[LOCAL]")
	snap := r.cfg.Registry.Snapshot()
	switch {
	case d == "@all" || strings.HasPrefix(d, "@machine:"):
		machine := strings.TrimPrefix(d, "@machine:")
		for _, e := range snap.All() {
			if e.ID == sender.ID || e.Role == entity.RoleExt || !live(e.Status) || e.MovedTo() != "" {
				continue
			}
			if d != "@all" && e.Machine != machine {
				continue
			}
			ts = append(ts, *e)
		}
		if len(ts) == 0 {
			return nil, true, UnknownDestination, "no live recipients for " + d
		}
		return ts, true, "", ""
	case strings.HasPrefix(d, "@group:"):
		ts, detail = groupTargets(snap, strings.TrimPrefix(d, "@group:"), sender.ID)
		if len(ts) == 0 {
			return nil, true, UnknownDestination, detail
		}
		return ts, true, "", ""
	case d == "@rsap":
		return nil, false, UnknownDestination, "control entity is not in W1"
	}
	d = strings.TrimPrefix(d, "@")
	var e *entity.Entity
	var ok bool
	if strings.Contains(d, "/") {
		e, ok = snap.Follow(entity.ID(d))
	} else {
		e, ok = snap.ByAlias(d)
	}
	if ok {
		_, group := e.GroupBody() // a record of the registry, not a session
		ok = !group
	}
	if !ok {
		return nil, false, UnknownDestination, "no entity " + dest
	}
	return []entity.Entity{*e}, false, "", ""
}

// groupTargets are the members of a group that a message goes to (P30-R4): all but the sender and those that are stopped.
// One whose machine cannot be reached now counts as live: the message waits for it, as one sent to it alone would.
func groupTargets(snap *registry.Snapshot, name string, sender entity.ID) (ts []entity.Entity, none string) {
	g, ok := snap.Group(name)
	if !ok {
		return nil, "no group " + name
	}
	for _, e := range g.Members {
		if e.ID != sender && (live(e.Status) || e.Status == entity.StatusUnreachable || e.MovedTo() != "") {
			ts = append(ts, *e)
		}
	}
	return ts, "no live members in the group " + name
}

func live(s entity.Status) bool {
	return s == entity.StatusStarting || s == entity.StatusIdle || s == entity.StatusBusy
}

// ------------------------------------------------------------------ sender

// senderFor maps the claimed from onto an entity by socket path, registering an ext
// entity for an unknown one. See the package comment for what this does not prove.
func (r *Router) senderFor(from string) (entity.Entity, Code, string) {
	path := strings.TrimPrefix(from, "uds:")
	if path == "" {
		return entity.Entity{}, Malformed, "empty from"
	}
	reg := r.cfg.Registry
	r.idxMu.RLock()
	id, ok := r.idx[path]
	r.idxMu.RUnlock()
	if ok {
		if e, ok := reg.Get(id); ok && e.Socket == path {
			r.touchExt(e)
			return *e, "", ""
		}
	}
	if e, ok := r.bySocket(reg.Snapshot(), path); ok { // miss: one map lookup, then remember
		r.idxMu.Lock()
		r.idx[path] = e.ID
		r.idxMu.Unlock()
		r.touchExt(e)
		return *e, "", ""
	}
	return r.registerExt(path)
}

// sockIndex maps every socket path of one registry snapshot to its entity (the first by ID when
// several share a path, as the scan it replaces found).
type sockIndex struct {
	snap *registry.Snapshot
	m    map[string]entity.ID
}

// bySocket finds the entity whose session socket is path. The index is built once per registry
// snapshot, so a sender's first message costs a map lookup instead of a sorted copy of the
// whole registry (2 ms at 10,000 sessions), and an unknown path costs no scan at all.
func (r *Router) bySocket(snap *registry.Snapshot, path string) (*entity.Entity, bool) {
	si := r.sockIdx.Load()
	if si == nil || si.snap != snap {
		all := snap.All()
		m := make(map[string]entity.ID, len(all))
		for _, e := range all {
			if e.Socket == "" {
				continue
			}
			if _, dup := m[e.Socket]; !dup {
				m[e.Socket] = e.ID
			}
		}
		si = &sockIndex{snap: snap, m: m}
		r.sockIdx.Store(si)
	}
	id, ok := si.m[path]
	if !ok {
		return nil, false
	}
	return snap.Get(id)
}

func (r *Router) touchExt(e *entity.Entity) {
	if e.Role != entity.RoleExt {
		return
	}
	r.extMu.Lock()
	if _, mine := r.ext[e.ID]; mine {
		r.ext[e.ID] = r.cfg.Now().Add(r.cfg.ExtTTL)
	}
	r.extMu.Unlock()
}

func (r *Router) registerExt(path string) (entity.Entity, Code, string) {
	id, err := entity.MakeID(r.cfg.Machine, extShort(path))
	if err != nil {
		return entity.Entity{}, Malformed, err.Error()
	}
	r.extMu.Lock()
	defer r.extMu.Unlock()
	if cur, ok := r.cfg.Registry.Get(id); ok {
		if cur.Role == entity.RoleExt && cur.Socket == path {
			r.ext[id] = r.cfg.Now().Add(r.cfg.ExtTTL)
			return *cur, "", ""
		}
		return entity.Entity{}, Busy, "sender id collision"
	}
	if len(r.ext) >= r.cfg.MaxExt {
		return entity.Entity{}, Busy, "too many ext senders"
	}
	e := entity.Entity{ID: id, Machine: r.cfg.Machine, Role: entity.RoleExt, Socket: path,
		Status: entity.StatusIdle, Name: "ext " + path}
	if err := r.cfg.Registry.Put(e); err != nil {
		return entity.Entity{}, Busy, err.Error()
	}
	r.ext[id] = r.cfg.Now().Add(r.cfg.ExtTTL)
	r.st.ext.Add(1)
	r.idxMu.Lock()
	r.idx[path] = id
	r.idxMu.Unlock()
	return e, "", ""
}

// Sweep removes ext senders whose TTL has passed and forgets idle rate buckets. The
// janitor calls it every 30 s; tests call it with a fake clock.
func (r *Router) Sweep() {
	now := r.cfg.Now()
	r.extMu.Lock()
	for id, exp := range r.ext {
		if now.After(exp) {
			if e, ok := r.cfg.Registry.Get(id); ok && e.Role == entity.RoleExt {
				_ = r.cfg.Registry.Remove(id)
				r.idxMu.Lock()
				delete(r.idx, e.Socket)
				r.idxMu.Unlock()
			}
			delete(r.ext, id)
		}
	}
	r.extMu.Unlock()
	r.rl.prune(time.Minute)
}

func (r *Router) janitor() {
	defer r.wg.Done()
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			r.Sweep()
		case <-r.quit:
			return
		}
	}
}

func extShort(path string) string {
	// FNV-1a 64 folded to 8 hex digits. Not a security boundary: collisions with a
	// non-ext entity are detected in registerExt.
	h := uint64(14695981039346656037)
	for i := 0; i < len(path); i++ {
		h = (h ^ uint64(path[i])) * 1099511628211
	}
	const hex = "0123456789abcdef"
	v := uint32(h ^ h>>32)
	var b [8]byte
	for i := 7; i >= 0; i-- {
		b[i] = hex[v&15]
		v >>= 4
	}
	return string(b[:])
}

// ------------------------------------------------------------------ rate limit

type bucket struct {
	tokens float64
	last   time.Time
}

type rateLimiter struct {
	mu    sync.Mutex
	rate  float64
	burst float64
	now   func() time.Time
	m     map[entity.ID]*bucket
}

func (l *rateLimiter) init(rate float64, burst int, now func() time.Time) {
	l.rate, l.burst, l.now, l.m = rate, float64(burst), now, map[entity.ID]*bucket{}
}

func (l *rateLimiter) take(id entity.ID, n float64) bool {
	if l.rate < 0 {
		return true
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.m[id]
	if b == nil {
		b = &bucket{tokens: l.burst, last: now}
		l.m[id] = b
	}
	if d := now.Sub(b.last).Seconds(); d > 0 {
		b.tokens += d * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
		b.last = now
	}
	if b.tokens < n {
		return false
	}
	b.tokens -= n
	return true
}

func (l *rateLimiter) prune(idle time.Duration) {
	now := l.now()
	l.mu.Lock()
	for id, b := range l.m {
		if now.Sub(b.last) > idle {
			delete(l.m, id)
		}
	}
	l.mu.Unlock()
}

// ------------------------------------------------------------------ broadcast

type collector struct {
	r      *Router
	mu     sync.Mutex
	base   Result
	total  int
	left   int
	counts map[Code]int
	failed map[string]Code
	done   func(Result)
}

func (c *collector) child(res Result) {
	c.mu.Lock()
	if c.counts == nil {
		c.counts = map[Code]int{}
	}
	c.counts[res.Result]++
	if res.Result != Delivered && res.Result != Queued {
		if c.failed == nil {
			c.failed = map[string]Code{}
		}
		if len(c.failed) < 64 {
			c.failed[res.To] = res.Result
		}
	}
	c.left--
	last := c.left == 0
	c.mu.Unlock()
	if !last {
		return
	}
	out := c.base
	out.Recipients, out.Counts, out.Failed = c.total, c.counts, c.failed
	switch {
	case c.counts[Delivered] == c.total:
		out.Result = Delivered
	case c.counts[Delivered]+c.counts[Queued] == c.total: // all of them get it, some later
		out.Result = Queued
	case len(c.counts) == 1:
		for k := range c.counts {
			out.Result = k
		}
	default:
		out.Result = Partial
	}
	if len(c.failed) > 0 {
		var why []string
		for id, code := range c.failed {
			why = append(why, id+" ("+string(code)+")")
		}
		slices.Sort(why)
		out.Detail = fmt.Sprintf("not sent to %d of %d: %s", c.total-c.counts[Delivered]-c.counts[Queued], c.total, strings.Join(why, ", "))
	}
	c.done(out)
}

// ------------------------------------------------------------------ jobs and shards

type job struct {
	r    *Router
	s    *shard
	ctx  context.Context
	id   entity.ID
	wire []byte // rewritten line + '\n'
	base Result
	done func(Result)
}

func (j *job) finish(c Code, detail string) {
	res := j.base
	res.Result, res.Detail = c, detail
	j.r.count(c)
	j.s.pending.Add(-1)
	j.done(res)
}

type shard struct {
	pending atomic.Int64 // jobs accepted and not yet answered (queued, running, or waiting for a wake)
	r       *Router
	ch      chan *job
	done    chan *wakeState
	waking  map[entity.ID]*wakeState // owned by the shard goroutine
}

type wakeState struct {
	mu     sync.Mutex
	id     entity.ID
	jobs   []*job
	n      int // jobs[:n] went into the Wake call; -1 before the call is made
	closed bool
	err    error
}

// add appends j; false means the wake is already finished and j must be handled elsewhere.
func (w *wakeState) add(j *job) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return false
	}
	w.jobs = append(w.jobs, j)
	return true
}

func (s *shard) run() {
	defer s.r.wg.Done()
	for {
		select {
		case j := <-s.ch:
			s.process(j)
		case ws := <-s.done:
			s.wakeDone(ws)
		case <-s.r.quit:
			s.r.drain()
			return
		}
	}
}

func isGone(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, os.ErrNotExist)
}

func (s *shard) process(j *job) {
	if err := j.ctx.Err(); err != nil {
		j.finish(Busy, "canceled before delivery")
		return
	}
	if ws := s.waking[j.id]; ws != nil {
		if ws.add(j) {
			return
		}
	}
	if !s.deliver(j) {
		s.startWake(j, s.wakeWhy(j))
	}
}

// wakeWhy is the reason text for a job deliver could not finish.
func (s *shard) wakeWhy(j *job) string {
	if cur, ok := s.r.cfg.Registry.Get(j.id); ok && cur.Status == entity.StatusStopped {
		return "stopped"
	}
	return "connection refused"
}

// deliver answers j if the destination can be written to now, and reports whether it did.
// false means the destination needs a wake (it is stopped, or refused the connection) and j
// is unanswered. It touches no shard-owned state, so a caller other than the shard goroutine
// may run it (dispatch, inline).
func (s *shard) deliver(j *job) bool {
	r := s.r
	if err := j.ctx.Err(); err != nil {
		j.finish(Busy, "canceled before delivery")
		return true
	}
	cur, ok := r.cfg.Registry.Get(j.id)
	if !ok {
		j.finish(UnknownDestination, "entity removed")
		return true
	}
	if to := cur.MovedTo(); to != "" {
		j.finish(Moved, string(to))
		return true
	}
	if cur.Status == entity.StatusStopped {
		return false
	}
	if cur.Socket == "" && cur.With() == "" {
		j.finish(Unreachable, "entity has no messaging socket")
		return true
	}
	err := r.write(*cur, j.wire)
	switch {
	case err == nil:
		j.finish(Delivered, "")
	case isGone(err):
		return false
	default:
		j.finish(Unreachable, err.Error())
	}
	return true
}

func (r *Router) write(to entity.Entity, wire []byte) error {
	if r.cfg.Before != nil {
		if err := r.cfg.Before(to.ID); err != nil {
			return err
		}
	}
	if to.With() != "" && r.cfg.Other != nil {
		return r.cfg.Other(r.ctx, to.ID, wire)
	}
	if r.cfg.Dial == nil {
		return writeSocket(to.Socket, wire, r.cfg.DeliverTimeout)
	}
	ctx, cancel := context.WithTimeout(r.ctx, r.cfg.DeliverTimeout)
	defer cancel()
	c, err := r.cfg.Dial(ctx, to.Socket)
	if err != nil {
		return err
	}
	return writeConn(c, wire, r.cfg.DeliverTimeout)
}

// writeConn writes line to c and closes it.
func writeConn(c net.Conn, line []byte, timeout time.Duration) error {
	_ = c.SetWriteDeadline(time.Now().Add(timeout))
	_, err := c.Write(line)
	if cerr := c.Close(); err == nil {
		err = cerr
	}
	return err
}

func (s *shard) startWake(j *job, why string) {
	if s.r.cfg.Waker == nil {
		j.finish(Unreachable, why+" and no waker configured")
		return
	}
	ws := &wakeState{id: j.id, jobs: []*job{j}, n: -1}
	s.waking[j.id] = ws
	s.r.wg.Add(1)
	go s.wakeRun(ws)
}

// wakeRun waits out the collection window, makes ONE Wake call with every line gathered
// so far, and tells the shard. Lines that arrive after the call started are held by the
// shard and delivered over the socket, in order, once the session is up.
func (s *shard) wakeRun(ws *wakeState) {
	defer s.r.wg.Done()
	t := time.NewTimer(s.r.cfg.WakeBatch)
	select {
	case <-t.C:
	case <-s.r.quit:
		t.Stop()
		s.failWake(ws, "router closed")
		return
	}
	ws.mu.Lock()
	ws.n = len(ws.jobs)
	lines := make([][]byte, ws.n)
	for i, j := range ws.jobs {
		lines[i] = j.wire[:len(j.wire)-1]
	}
	ws.mu.Unlock()
	s.r.st.wakes.Add(1)
	s.r.st.wakeLines.Add(int64(len(lines)))
	ctx, cancel := context.WithTimeout(s.r.ctx, s.r.cfg.WakeTimeout)
	err := s.r.cfg.Waker.Wake(ctx, ws.id, lines)
	cancel()
	ws.mu.Lock()
	ws.err = err
	ws.mu.Unlock()
	select {
	case s.done <- ws:
	case <-s.r.quit:
		s.failWake(ws, "router closed")
	}
}

func (s *shard) failWake(ws *wakeState, detail string) {
	ws.mu.Lock()
	ws.closed = true
	jobs := ws.jobs
	ws.mu.Unlock()
	for _, j := range jobs {
		j.finish(Unreachable, detail)
	}
}

func (s *shard) wakeDone(ws *wakeState) {
	ws.mu.Lock()
	ws.closed = true
	jobs, n, err := ws.jobs, ws.n, ws.err
	ws.mu.Unlock()
	delete(s.waking, ws.id)
	if err != nil {
		if cur, ok := s.r.cfg.Registry.Get(ws.id); ok && cur.MovedTo() != "" { // while Wake was held
			for _, j := range jobs {
				j.finish(Moved, string(cur.MovedTo()))
			}
			return
		}
		for _, j := range jobs {
			j.finish(Unreachable, "wake failed: "+err.Error())
		}
		return
	}
	for _, j := range jobs[:n] {
		j.finish(Delivered, "woken: line carried in the resume prompt")
	}
	failed := ""
	for _, j := range jobs[n:] {
		if failed == "" {
			if err := s.deliverRetry(j); err != nil {
				failed = "after wake: " + err.Error()
			}
		}
		if failed != "" {
			j.finish(Unreachable, failed)
		} else {
			j.finish(Delivered, "after wake")
		}
	}
}

// deliverRetry writes to the (re)started session, whose socket may take a moment to
// appear, for up to DeliverTimeout.
func (s *shard) deliverRetry(j *job) error {
	deadline := time.Now().Add(s.r.cfg.DeliverTimeout)
	for {
		cur, ok := s.r.cfg.Registry.Get(j.id)
		if !ok {
			return errors.New("entity removed")
		}
		err := s.r.write(*cur, j.wire)
		if err == nil || !isGone(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-time.After(25 * time.Millisecond):
		case <-s.r.quit:
			return errors.New("router closed")
		}
	}
}
