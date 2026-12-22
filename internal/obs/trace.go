package obs

import (
	"context"
	"crypto/rand"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Span event names of one message's journey (P18-R5), in the order they happen.
const (
	SpanIngress   = "ingress"    // the origin accepted the line for a destination
	SpanSpooled   = "spooled"    // appended to the durable spool and fsynced
	SpanLinkSent  = "link_sent"  // a Deliver frame left for the owner (each attempt)
	SpanOwnerRecv = "owner_recv" // the owner received the Deliver frame
	SpanDelivered = "delivered"  // the owner wrote the line into the session
	SpanAcked     = "acked"      // the origin got the owner's answer and removed it from the spool

	SpanSpawnStart = "spawn_start"
	SpanSpawnDone  = "spawn_done"
)

// MessageSpans are the six events a message that crosses machines produces.
var MessageSpans = []string{SpanIngress, SpanSpooled, SpanLinkSent, SpanOwnerRecv, SpanDelivered, SpanAcked}

// NewTraceID returns a UUIDv7 (RFC 9562): 48 bits of unix milliseconds, then random bits.
func NewTraceID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	ms := uint64(time.Now().UnixMilli())
	b[0], b[1], b[2], b[3], b[4], b[5] = byte(ms>>40), byte(ms>>32), byte(ms>>24), byte(ms>>16), byte(ms>>8), byte(ms)
	b[6] = 0x70 | b[6]&0x0f
	b[8] = 0x80 | b[8]&0x3f
	const hex = "0123456789abcdef"
	var out [36]byte
	j := 0
	for i, c := range b {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out[j] = '-'
			j++
		}
		out[j], out[j+1] = hex[c>>4], hex[c&0x0f]
		j += 2
	}
	return string(out[:])
}

// Event is one span event. Wall times order events across machines (as well as their clocks
// agree); MonoNS is the machine's own monotonic clock, exact for intervals on one machine.
type Event struct {
	TS      time.Time `json:"ts"`
	MonoNS  int64     `json:"mono_ns"`
	Machine string    `json:"machine"`
	Name    string    `json:"event"`
	TraceID string    `json:"trace_id,omitempty"`
	MsgID   string    `json:"msg_id,omitempty"`
	Entity  string    `json:"entity,omitempty"` // destination entity (an ID, never content)
	Peer    string    `json:"peer,omitempty"`   // the other machine of this hop
	Result  string    `json:"result,omitempty"`
	Bytes   int       `json:"bytes,omitempty"` // size of the line, never the line
	Root    string    `json:"root,omitempty"`  // spawn_done in a nested tree: its top session (PRD-29)
	Depth   int       `json:"depth,omitempty"`
}

// DefaultRing is how many events a Tracer keeps for `rsap trace`.
const DefaultRing = 1 << 16

// Tracer records span events in a ring for `rsap trace` and logs them. A nil *Tracer does
// nothing, so code can call it unconditionally.
type Tracer struct {
	machine string
	log     *slog.Logger
	start   time.Time

	mu   sync.Mutex
	ring []Event
	next int
	full bool

	sink atomic.Pointer[func(Event)] // optional exporter (OTLP), called after the ring

	subMu sync.Mutex
	subs  atomic.Pointer[[]chan Event] // `rsap tail` watchers; nil when there are none
}

// SubscriberCount is the number of watchers (for tests and `rsap status`).
func (t *Tracer) SubscriberCount() int {
	if p := t.subs.Load(); p != nil {
		return len(*p)
	}
	return 0
}

// Subscribe returns a channel that receives every event emitted from now on, until cancel is
// called. A watcher that falls behind loses events (the send never blocks the emitter); buf is
// the channel's capacity. This is what `rsap tail` reads (PRD-16).
func (t *Tracer) Subscribe(buf int) (<-chan Event, func()) {
	if buf <= 0 {
		buf = 256
	}
	c := make(chan Event, buf)
	t.subMu.Lock()
	var cur []chan Event
	if p := t.subs.Load(); p != nil {
		cur = *p
	}
	next := append(append([]chan Event(nil), cur...), c)
	t.subs.Store(&next)
	t.subMu.Unlock()
	var once sync.Once
	return c, func() {
		once.Do(func() {
			t.subMu.Lock()
			defer t.subMu.Unlock()
			var keep []chan Event
			if p := t.subs.Load(); p != nil {
				for _, x := range *p {
					if x != c {
						keep = append(keep, x)
					}
				}
			}
			if len(keep) == 0 {
				t.subs.Store(nil)
			} else {
				t.subs.Store(&keep)
			}
		})
	}
}

// SetSink sends every recorded event to f as well (nil: stop). f must not block.
func (t *Tracer) SetSink(f func(Event)) {
	if f == nil {
		t.sink.Store(nil)
		return
	}
	t.sink.Store(&f)
}

// NewTracer keeps the last size events (DefaultRing when size <= 0). Events are logged at debug
// level with component "trace"; spawn events and failures at info.
func NewTracer(machine string, log *slog.Logger, size int) *Tracer {
	if size <= 0 {
		size = DefaultRing
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Tracer{machine: machine, log: log.With("component", "trace"), start: time.Now(), ring: make([]Event, size)}
}

// Emit records one event. ev.TS, MonoNS and Machine are filled in.
func (t *Tracer) Emit(ev Event) {
	if t == nil || !enabled.Load() {
		return
	}
	t.EmitAt(time.Now(), ev)
}

// EmitAt records one event that happened at now (a time.Now() reading taken earlier).
func (t *Tracer) EmitAt(now time.Time, ev Event) {
	if t == nil || !enabled.Load() {
		return
	}
	ev.TS, ev.MonoNS, ev.Machine = now, int64(now.Sub(t.start)), t.machine
	t.mu.Lock()
	t.ring[t.next] = ev
	t.next++
	if t.next == len(t.ring) {
		t.next, t.full = 0, true
	}
	t.mu.Unlock()
	if f := t.sink.Load(); f != nil {
		(*f)(ev)
	}
	if p := t.subs.Load(); p != nil {
		for _, c := range *p {
			select {
			case c <- ev:
			default: // a slow watcher loses events, the emitter never waits
			}
		}
	}
	lvl := slog.LevelDebug
	if ev.Name == SpanSpawnStart || ev.Name == SpanSpawnDone || (ev.Result != "" && ev.Result != "delivered" && ev.Result != "queued" && ev.Result != "ok") {
		lvl = slog.LevelInfo
	}
	if !t.log.Enabled(context.Background(), lvl) {
		return
	}
	t.log.LogAttrs(context.Background(), lvl, "span",
		slog.String("event", ev.Name), slog.String("trace_id", ev.TraceID), slog.String("msg_id", ev.MsgID),
		slog.String("entity", ev.Entity), slog.String("peer", ev.Peer), slog.String("result", ev.Result),
		slog.Int("bytes", ev.Bytes), slog.Int64("mono_ns", ev.MonoNS))
}

// Recent returns up to n of the newest events, oldest first.
func (t *Tracer) Recent(n int) []Event {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	size := t.next
	if t.full {
		size = len(t.ring)
	}
	if n > size {
		n = size
	}
	out := make([]Event, 0, n)
	for i := 0; i < n; i++ {
		idx := (t.next - n + i + len(t.ring)) % len(t.ring)
		out = append(out, t.ring[idx])
	}
	return out
}

// Find returns the events whose trace ID or msg ID is one of ids, oldest first, plus the events
// that share a trace or msg ID with those (so a msg_id finds its trace and the reverse).
func (t *Tracer) Find(ids ...string) []Event {
	if t == nil || len(ids) == 0 {
		return nil
	}
	want := map[string]bool{}
	for _, id := range ids {
		if id != "" {
			want[id] = true
		}
	}
	t.mu.Lock()
	all := make([]Event, 0, 64)
	n := t.next
	if t.full {
		n = len(t.ring)
	}
	for i := 0; i < n; i++ {
		e := t.ring[i]
		if e.TraceID != "" || e.MsgID != "" {
			all = append(all, e)
		}
	}
	t.mu.Unlock()
	return Correlate(all, want)
}

// Correlate keeps the events of evs that match want by trace or msg ID, widening want with the
// IDs of matching events until nothing new is found. The result is sorted by time.
func Correlate(evs []Event, want map[string]bool) []Event {
	picked := make([]bool, len(evs))
	for changed := true; changed; {
		changed = false
		for i, e := range evs {
			if picked[i] || !(want[e.TraceID] || want[e.MsgID]) {
				continue
			}
			picked[i], changed = true, true
			if e.TraceID != "" {
				want[e.TraceID] = true
			}
			if e.MsgID != "" {
				want[e.MsgID] = true
			}
		}
	}
	var out []Event
	for i, e := range evs {
		if picked[i] {
			out = append(out, e)
		}
	}
	SortEvents(out)
	return out
}

// SortEvents orders events by wall time; events of one machine keep their monotonic order.
func SortEvents(evs []Event) {
	sort.SliceStable(evs, func(i, j int) bool {
		if evs[i].Machine == evs[j].Machine {
			return evs[i].MonoNS < evs[j].MonoNS
		}
		return evs[i].TS.Before(evs[j].TS)
	})
}

type traceKey struct{}

// WithTrace returns ctx carrying a trace ID (for a spawn that crosses machines).
func WithTrace(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, traceKey{}, id)
}

// TraceFrom is the trace ID ctx carries, "" when none.
func TraceFrom(ctx context.Context) string {
	id, _ := ctx.Value(traceKey{}).(string)
	return id
}
