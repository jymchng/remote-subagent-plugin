package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/spool"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// Result codes the mesh reports to a caller of Send. They are the router's codes plus "queued".
const (
	ResultQueued             = "queued" // durably accepted, not yet delivered (PRD-08 P08-R6)
	ResultDelivered          = "delivered"
	ResultUnknownDestination = "unknown_destination"
	ResultQueueFull          = "queue_full"
	ResultUnreachable        = "unreachable"
)

// Send accepts one cross-session line for an entity owned by ANOTHER machine. The line is
// appended to the spool and fsynced before Send returns (PRD-09 P09-R1), so "queued" means the
// message survives a crash of this daemon. Delivery then happens in the background, in order per
// (sender, destination), with retries, until the owner acknowledges it.
//
// from is the sending entity as THIS machine knows it. line is the original line from the
// sender's SendMessage, unmodified: the owning machine rewrites `from` for itself (PRD-08 P08-R4).
func (m *Mesh) Send(to, from entity.ID, line []byte, hops int) (result, detail string) {
	if m.closed.Load() {
		return ResultUnreachable, "mesh closed"
	}
	owner := machineOf(to)
	if owner == "" || owner == m.cfg.Machine {
		return ResultUnknownDestination, "not a remote entity: " + string(to)
	}
	if _, ok := m.cfg.Registry.Get(to); !ok {
		return ResultUnknownDestination, "no such entity: " + string(to)
	}
	if m.IsRevoked(owner) {
		// Its sessions stay listed as orphaned (P04-R8), but nothing can reach them: refuse rather
		// than acknowledge a message that would wait in the spool until it expires.
		return ResultUnreachable, "machine " + owner + " is revoked"
	}
	msgID := ""
	if sc, err := wire.Scan(line); err == nil {
		msgID = sc.MsgID()
	}
	if msgID == "" {
		msgID = wire.NewMsgID() // the line is not edited to carry it (P08-R12); the spool and dedup use it
	}
	// P18-R5: the message's trace starts here, at ingress to the mesh. It is recorded before the
	// append so a sender worker that picks the message up at once finds it.
	trace := ""
	if m.cfg.Tracer != nil {
		trace = obs.NewTraceID()
		m.traces.set(msgID, trace)
		m.emit(obs.Event{Name: obs.SpanIngress, TraceID: trace, MsgID: msgID, Entity: string(to), Peer: owner, Bytes: len(line)})
	}
	t0 := time.Now()
	_, err := m.cfg.Spool.Append(spool.Message{MsgID: msgID, Dest: to, From: from, Line: line, Hops: hops})
	spoolAppend.Since(t0)
	switch {
	case err == nil:
	case errors.Is(err, spool.ErrQueueFull), errors.Is(err, spool.ErrDiskLow):
		m.traceFail(msgID, trace, to, ResultQueueFull)
		return ResultQueueFull, err.Error()
	default:
		m.traceFail(msgID, trace, to, "spool_error")
		return ResultUnreachable, "spool: " + err.Error()
	}
	if trace != "" {
		m.emit(obs.Event{Name: obs.SpanSpooled, TraceID: trace, MsgID: msgID, Entity: string(to), Peer: owner})
	}
	m.wake()
	return ResultQueued, ""
}

func (m *Mesh) traceFail(msgID, trace string, to entity.ID, result string) {
	if trace == "" {
		return
	}
	m.traces.done(msgID)
	m.emit(obs.Event{Name: obs.SpanSpooled, TraceID: trace, MsgID: msgID, Entity: string(to), Result: result})
}

// senderLoop drains the spool toward every peer. One goroutine per destination machine keeps a
// slow or dead peer from delaying the others (P09-R6) and keeps one in-flight message per
// (sender, destination) pair, which is what makes delivery order hold across retries.
func (m *Mesh) senderLoop(ctx context.Context) {
	workers := map[string]context.CancelFunc{}
	var mu sync.Mutex
	stop := func() {
		mu.Lock()
		for _, c := range workers {
			c()
		}
		mu.Unlock()
	}
	defer stop()
	for {
		// one worker per remote machine that has anything pending
		want := map[string]bool{}
		for _, d := range m.cfg.Spool.Dests() {
			want[machineOf(d)] = true
		}
		mu.Lock()
		for mach := range want {
			if mach == "" || mach == m.cfg.Machine {
				continue
			}
			if _, running := workers[mach]; running {
				continue
			}
			wctx, cancel := context.WithCancel(ctx)
			workers[mach] = cancel
			mach := mach
			m.goRun(func() {
				m.machineWorker(wctx, mach)
				mu.Lock()
				delete(workers, mach)
				mu.Unlock()
			})
		}
		mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-m.notify:
		case <-time.After(time.Second):
		}
	}
}

// machineWorker delivers everything queued for one machine, oldest first, until nothing is left.
func (m *Mesh) machineWorker(ctx context.Context, machine string) {
	backoff := m.cfg.RetryMin
	for ctx.Err() == nil {
		msgs := m.pendingFor(machine, 256)
		if len(msgs) == 0 {
			return
		}
		c := m.connTo(machine)
		if c == nil {
			progressed := m.relayPending(ctx, machine, msgs)
			if progressed {
				backoff = m.cfg.RetryMin
				continue
			}
		}
		if c == nil { // D14: the machine is away; hold, no retry traffic, resume on link up
			select {
			case <-ctx.Done():
				return
			case <-m.notify:
			case <-time.After(m.cfg.RetryMax):
			}
			continue
		}
		progressed := false
		for _, msg := range msgs {
			if ctx.Err() != nil {
				return
			}
			ok := m.deliverOne(ctx, c, msg)
			if !ok {
				break // keep the order: do not send a later message past one that failed
			}
			progressed = true
		}
		if progressed {
			backoff = m.cfg.RetryMin
			continue
		}
		m.stats.Retries.Add(1)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > m.cfg.RetryMax {
			backoff = m.cfg.RetryMax
		}
	}
}

// pendingFor returns up to limit queued messages for machine's entities in delivery order: for
// every sender the order they were accepted in (Seq), across senders by enqueue time.
func (m *Mesh) pendingFor(machine string, limit int) []spool.Message {
	var all []spool.Message
	for _, d := range m.cfg.Spool.Dests() {
		if machineOf(d) == machine {
			all = append(all, m.cfg.Spool.Pending(d, limit)...)
		}
	}
	return all
}

// deliverOne sends one message and waits for the owner's answer. It returns true when the
// message is finished with (delivered, or permanently undeliverable) and has left the spool.
func (m *Mesh) deliverOne(ctx context.Context, c *link.Conn, msg spool.Message) bool {
	trace := ""
	if m.cfg.Tracer != nil {
		trace = m.traces.get(msg.MsgID)
	}
	d := meshproto.Deliver{
		MsgID: msg.MsgID, Seq: msg.Seq, From: msg.From, To: msg.Dest, Hops: msg.Hops,
		Line: msg.Line, Origin: m.cfg.Machine,
	}
	if c.Peer().Machine != machineOf(msg.Dest) && m.cfg.SignFrame != nil {
		// through a relay: sign, so the owner can tell this machine sent it (S-4). The trace ID
		// is observability metadata outside the signed bytes, like Hops.
		sig, cert, err := m.cfg.SignFrame(d.SignedBytes())
		if err != nil {
			return false
		}
		d.Sig, d.Cert = sig, cert
	}
	body, err := json.Marshal(deliverFrame{Deliver: d, Trace: trace})
	if err != nil {
		_ = m.cfg.Spool.Ack(msg.Dest, msg.MsgID) // cannot ever be sent
		m.traces.done(msg.MsgID)
		return true
	}
	peer := c.Peer().Machine
	ev := obs.Event{TraceID: trace, MsgID: msg.MsgID, Entity: string(msg.Dest), Peer: peer}
	if trace != "" {
		ev.Name, ev.Bytes = obs.SpanLinkSent, len(msg.Line)
		m.emit(ev)
		ev.Bytes = 0
	}
	cctx, cancel := context.WithTimeout(ctx, m.cfg.DeliverWait)
	defer cancel()
	kind, reply, err := c.Call(cctx, meshproto.ClassMsg, meshproto.KindDeliver, body)
	if err != nil {
		m.traceRetry(ev, "link_error")
		return false // link trouble: the message stays queued and is retried (at-least-once)
	}
	if kind == meshproto.KindError {
		var eb meshproto.ErrorBody
		_ = json.Unmarshal(reply, &eb)
		m.log.Warn("deliver refused", "to", msg.Dest, "msg_id", msg.MsgID, "code", eb.Code, "err", eb.Message)
		m.traceRetry(ev, "refused")
		return false
	}
	var dr meshproto.DeliverReply
	if err := json.Unmarshal(reply, &dr); err != nil {
		m.traceRetry(ev, "bad_reply")
		return false
	}
	switch dr.Result {
	case ResultDelivered:
		_ = m.cfg.Spool.Ack(msg.Dest, msg.MsgID)
		m.stats.Delivered.Add(1)
		ev.Result = ResultDelivered
		if dr.Dup {
			m.stats.Duplicates.Add(1)
			ev.Result = "duplicate"
		}
		m.traceAcked(ev)
		return true
	case ResultUnknownDestination:
		// the entity is gone for good on the owner: drop, do not retry forever
		_ = m.cfg.Spool.Ack(msg.Dest, msg.MsgID)
		m.log.Warn("message dropped: unknown destination", "to", msg.Dest, "msg_id", msg.MsgID)
		ev.Result = ResultUnknownDestination
		m.traceAcked(ev)
		return true
	default: // unreachable, busy, ...: transient, retry later
		m.traceRetry(ev, dr.Result)
		return false
	}
}

func (m *Mesh) traceAcked(ev obs.Event) {
	m.traces.done(ev.MsgID)
	if ev.TraceID != "" {
		ev.Name = obs.SpanAcked
		m.emit(ev)
	}
}

// traceRetry records an attempt that did not finish the message; it stays queued.
func (m *Mesh) traceRetry(ev obs.Event, result string) {
	if ev.TraceID != "" {
		ev.Name, ev.Result = "retry", result
		m.emit(ev)
	}
}

// handleDeliver runs on the machine that owns the destination, or on a relay (relay.go).
func (m *Mesh) handleDeliver(peer string) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var d deliverFrame
		if err := json.Unmarshal(body, &d); err != nil {
			return nil, coded("bad_request", "deliver: "+err.Error())
		}
		origin := d.Origin
		if origin == "" {
			origin = peer
		}
		if machineOf(d.From) != origin { // a machine can only send as one of its own entities
			return nil, coded("forbidden", "deliver from "+string(d.From)+" claims origin "+origin)
		}
		if m.IsRevoked(origin) {
			return nil, coded("forbidden", "deliver from revoked machine "+origin)
		}
		if origin != peer { // relayed: only the origin's own signature proves who sent it (S-4)
			if !m.knownMachine(origin) {
				return nil, coded("forbidden", "deliver relayed by "+peer+" for unknown origin "+origin)
			}
			if m.cfg.VerifyFrame == nil {
				return nil, coded("forbidden", "relayed deliver refused: no way to verify origin "+origin)
			}
			if err := m.cfg.VerifyFrame(origin, d.SignedBytes(), d.Sig, d.Cert); err != nil {
				return nil, coded("forbidden", "deliver relayed by "+peer+" is not signed by "+origin+": "+err.Error())
			}
		}
		if machineOf(d.To) != m.cfg.Machine {
			return m.relay(ctx, peer, d)
		}
		ev := obs.Event{TraceID: d.Trace, MsgID: d.MsgID, Entity: string(d.To), Peer: origin}
		if m.cfg.Tracer != nil {
			ev.Name, ev.Bytes = obs.SpanOwnerRecv, len(d.Line)
			m.emit(ev)
			ev.Bytes = 0
		}
		if _, ok := m.cfg.Registry.Get(d.To); !ok {
			m.traceDelivered(ev, ResultUnknownDestination)
			return reply(meshproto.DeliverReply{Result: ResultUnknownDestination})
		}
		// Duplicate filter (PRD-09 P09-R4), keyed by the origin so a path change does not
		// defeat it: record before delivering, confirm after.
		st, err := m.cfg.Dedup.Begin(origin, d.MsgID)
		if err != nil {
			return nil, coded("internal", "dedup: "+err.Error())
		}
		if st == spool.DedupDelivered {
			m.traceDelivered(ev, "duplicate")
			return reply(meshproto.DeliverReply{Result: ResultDelivered, Dup: true})
		}
		res, detail := m.cfg.Local.Deliver(ctx, d.To, d.Line, DeliverEnv{Hops: d.Hops, From: d.From, Origin: origin, Trace: d.Trace, MsgID: d.MsgID})
		m.traceDelivered(ev, res)
		if res == ResultDelivered {
			if err := m.cfg.Dedup.Done(origin, d.MsgID); err != nil {
				m.log.Warn("dedup done failed", "err", err)
			}
		}
		return reply(meshproto.DeliverReply{Result: res, Detail: detail})
	}
}

func (m *Mesh) traceDelivered(ev obs.Event, result string) {
	if m.cfg.Tracer != nil {
		ev.Name, ev.Result = obs.SpanDelivered, result
		m.emit(ev)
	}
}

func reply(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	return b, err
}

// ---------------------------------------------------------------- spawn / stop / inventory

// handleRPC serves the RPC kinds on the machine that hosts the session. Every request is
// authenticated by the link (the peer is a mesh member) and nothing else (D15). The peer is the
// actor of the audit record the spawner writes (P22-R3).
func (m *Mesh) handleRPC(peer, kind string) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		return m.serveRPC(ctx, peer, kind, body)
	}
}

// Call is the rpc.Call transport over the live links. A failure before the request left this
// machine is marked NotSent so a spawn is not reported as ambiguous when nothing was sent.
func (m *Mesh) Call(ctx context.Context, machine, kind string, body []byte) (string, []byte, error) {
	c := m.connTo(machine)
	if c == nil {
		return m.callViaRelay(ctx, machine, kind, body) // P06-R11: through a third machine, if one has a link
	}
	rk, reply, err := c.Call(ctx, meshproto.ClassRPC, kind, body)
	// link.Conn.Call returns an error FRAME as both a reply and a *link.RemoteError. rpc.Call's contract
	// is that a KindError reply is a reply (the machine answered: the request was refused), and a Go error
	// means the transport failed. Passing the RemoteError through made every refusal (alias_taken, no
	// claude installed, bad_request) look like "the connection dropped after the request was sent", and a
	// spawn then reported "may or may not exist". Convert it back to a reply.
	var re *link.RemoteError
	if err != nil && errors.As(err, &re) {
		if len(reply) == 0 {
			reply, _ = json.Marshal(meshproto.ErrorBody{Code: re.Code, Message: re.Message})
		}
		return meshproto.KindError, reply, nil
	}
	return rk, reply, err
}

// Machines lists every machine we know of, with the link state, for `rsap mesh ls`.
func (m *Mesh) Machines() []MachineInfo {
	seen := map[string]bool{m.cfg.Machine: true}
	out := []MachineInfo{{Name: m.cfg.Machine, Self: true, Up: true}}
	add := func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		mi := MachineInfo{Name: name}
		m.mu.RLock()
		if p := m.peers[name]; p != nil && p.conn != nil {
			select {
			case <-p.conn.Done():
			default:
				mi.Up, mi.Since, mi.Inbound = true, p.since, p.inbound
			}
		}
		m.mu.RUnlock()
		out = append(out, mi)
	}
	for _, p := range m.cfg.Peers {
		if p.Machine != "" { // a seed whose name is not known yet shows up under its real name once linked
			add(p.Machine)
		}
	}
	m.mu.RLock()
	var names []string
	for n := range m.peers {
		names = append(names, n)
	}
	m.mu.RUnlock()
	sort.Strings(names)
	for _, n := range names {
		add(n)
	}
	for _, n := range m.knownNames() {
		add(n)
	}
	for _, e := range m.cfg.Registry.Snapshot().All() {
		add(e.Machine)
	}
	for i := range out {
		if !out[i].Self {
			out[i].Queued = m.queuedFor(out[i].Name)
			if out[i].Up {
				out[i].RTTMicros = m.RTT(out[i].Name).Microseconds()
			}
			out[i].Left = !out[i].Up && m.stateOf(out[i].Name) == meshproto.MemberLeft
			out[i].Health = m.swimStateOf(out[i].Name)
			if out[i].Health == meshproto.MemberLeft {
				out[i].Health = ""
			}
		}
	}
	return out
}

func (m *Mesh) queuedFor(machine string) int {
	n := 0
	st := m.cfg.Spool.Stats()
	for d, ds := range st.Dests {
		if strings.HasPrefix(string(d), machine+"/") {
			n += ds.Depth
		}
	}
	return n
}

// MachineInfo is one row of `rsap mesh ls`.
type MachineInfo struct {
	Name    string    `json:"name"`
	Self    bool      `json:"self,omitempty"`
	Up      bool      `json:"up"`
	Inbound bool      `json:"inbound,omitempty"`
	Left    bool      `json:"left,omitempty"`   // it announced a graceful leave (rsap down)
	Health  string    `json:"health,omitempty"` // "suspect" or "dead" (SWIM, P05-R4); "" when alive
	Since   time.Time `json:"since,omitempty"`
	Queued  int       `json:"queued"` // messages waiting in the spool for this machine
	// RTTMicros is the last direct SWIM probe round trip in microseconds (0: not measured yet).
	RTTMicros int64 `json:"rtt_us,omitempty"`
}
