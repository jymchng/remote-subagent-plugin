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
				if workerExitHook != nil {
					workerExitHook(mach)
				}
				mu.Lock()
				delete(workers, mach)
				mu.Unlock()
				// Release wctx: an uncancelled child stays registered with the mesh's context
				// for good. Workers come and go with the traffic, so the 5.5 h soak grew the
				// heap by about 1 GB per daemon this way.
				cancel()
				if workerDoneHook != nil {
					workerDoneHook(mach, wctx)
				}
				// A message spooled after the worker found nothing, but before it left the map,
				// woke this loop while the worker still looked alive: look again now, or the
				// message would wait for the next poll (a 1 s tail, docs/PERFORMANCE.md finding 2).
				m.wake()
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
		if m.deliverAll(ctx, c, msgs) > 0 {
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

// Batches (P19, S6): delivery to a machine with a direct link sends up to batchMax messages, or
// batchBytes of lines, in one deliver_batch frame. The owner applies them in order, stops at the
// first that does not finish and records the delivered ones with one fsync, so a batch costs one
// round trip and one fsync instead of one of each per message. Order holds as with one message
// at a time: nothing after a message that did not finish is attempted.
const (
	batchMax    = 64
	batchBytes  = 1 << 20
	batchBudget = 2 * time.Second // the owner starts no new message of a batch after this
)

// workerExitHook, when set (tests only), runs after a machine worker returns and before it leaves
// the worker table: the window in which a lost wake-up can happen.
var workerExitHook func(machine string)

// workerDoneHook, when set (tests only), runs when a machine worker has left the worker table,
// with the context it ran under.
var workerDoneHook func(machine string, ctx context.Context)

// offerBatch is false only in tests that play a build from before deliver_batch.
var offerBatch = true

// deliverAll delivers msgs in order over c and returns how many finished, stopping at the first
// that did not. A peer that refused deliver_batch (an older build) gets one message at a time.
func (m *Mesh) deliverAll(ctx context.Context, c *link.Conn, msgs []spool.Message) int {
	n := 0
	for n < len(msgs) && ctx.Err() == nil {
		if m.batchRefused(c) || c.Peer().Machine != machineOf(msgs[n].Dest) {
			if !m.deliverOne(ctx, c, msgs[n]) {
				return n // keep the order: do not send a later message past one that failed
			}
			n++
			continue
		}
		end, size := n, 0
		for end < len(msgs) && end-n < batchMax && (end == n || size+len(msgs[end].Line) <= batchBytes) &&
			machineOf(msgs[end].Dest) == c.Peer().Machine {
			size += len(msgs[end].Line)
			end++
		}
		k, refused := m.deliverBatch(ctx, c, msgs[n:end])
		if refused {
			m.noBatch.Store(c.Peer().Machine, c)
			continue
		}
		n += k
		if n < end {
			return n
		}
	}
	return n
}

// batchRefused reports whether c's peer answered deliver_batch with unknown_kind.
func (m *Mesh) batchRefused(c *link.Conn) bool {
	v, ok := m.noBatch.Load(c.Peer().Machine)
	return ok && v.(*link.Conn) == c
}

// frameFor builds the frame for msg, signed when it goes through a relay (c is not its owner),
// and the trace event for it, after emitting its link_sent span.
func (m *Mesh) frameFor(c *link.Conn, msg spool.Message) (deliverFrame, obs.Event, error) {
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
			return deliverFrame{}, obs.Event{}, err
		}
		d.Sig, d.Cert = sig, cert
	}
	ev := obs.Event{TraceID: trace, MsgID: msg.MsgID, Entity: string(msg.Dest), Peer: c.Peer().Machine}
	if trace != "" {
		ev.Name, ev.Bytes = obs.SpanLinkSent, len(msg.Line)
		m.emit(ev)
		ev.Bytes = 0
	}
	return deliverFrame{Deliver: d, Trace: trace}, ev, nil
}

// deliverBatch sends msgs (all owned by c's peer) as one deliver_batch and returns how many
// finished, a prefix of msgs. refused is true when the peer does not know deliver_batch.
func (m *Mesh) deliverBatch(ctx context.Context, c *link.Conn, msgs []spool.Message) (done int, refused bool) {
	items := make([]deliverFrame, len(msgs))
	evs := make([]obs.Event, len(msgs))
	for i, msg := range msgs {
		f, ev, err := m.frameFor(c, msg)
		if err != nil {
			return 0, false
		}
		items[i], evs[i] = f, ev
	}
	body, err := json.Marshal(items)
	if err != nil {
		return 0, false
	}
	cctx, cancel := context.WithTimeout(ctx, m.cfg.DeliverWait+batchBudget)
	defer cancel()
	_, rep, err := c.Call(cctx, meshproto.ClassMsg, meshproto.KindDeliverBatch, body)
	if err != nil {
		var re *link.RemoteError
		if errors.As(err, &re) { // the peer answered with an error frame
			if re.Code == "unknown_kind" {
				return 0, true
			}
			m.log.Warn("deliver batch refused", "peer", c.Peer().Machine, "code", re.Code, "err", re.Message)
			m.traceRetry(evs[0], "refused")
			return 0, false
		}
		m.traceRetry(evs[0], "link_error")
		return 0, false
	}
	var br meshproto.DeliverBatchReply
	if err := json.Unmarshal(rep, &br); err != nil {
		m.traceRetry(evs[0], "bad_reply")
		return 0, false
	}
	for i, dr := range br.Results {
		if i >= len(msgs) || !m.finish(msgs[i], evs[i], dr) {
			break
		}
		done++
	}
	return done, false
}

// deliverOne sends one message and waits for the owner's answer. It returns true when the
// message is finished with (delivered, or permanently undeliverable) and has left the spool.
func (m *Mesh) deliverOne(ctx context.Context, c *link.Conn, msg spool.Message) bool {
	f, ev, err := m.frameFor(c, msg)
	if err != nil {
		return false
	}
	body, err := json.Marshal(f)
	if err != nil {
		_ = m.cfg.Spool.Ack(msg.Dest, msg.MsgID) // cannot ever be sent
		m.traces.done(msg.MsgID)
		return true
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
	return m.finish(msg, ev, dr)
}

// finish applies the owner's answer for msg: true when it has left the spool for good.
func (m *Mesh) finish(msg spool.Message, ev obs.Event, dr meshproto.DeliverReply) bool {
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
		dr, err := m.deliverHere(ctx, origin, d, nil)
		if err != nil {
			return nil, err
		}
		return reply(dr)
	}
}

// deliverHere delivers d to its entity on this machine. With delivered nil it records the
// delivery in the dedup table at once (synced); otherwise it appends the id for the caller's
// group commit, which must happen before the caller answers.
func (m *Mesh) deliverHere(ctx context.Context, origin string, d deliverFrame, delivered *[]string) (meshproto.DeliverReply, error) {
	ev := obs.Event{TraceID: d.Trace, MsgID: d.MsgID, Entity: string(d.To), Peer: origin}
	if m.cfg.Tracer != nil {
		ev.Name, ev.Bytes = obs.SpanOwnerRecv, len(d.Line)
		m.emit(ev)
		ev.Bytes = 0
	}
	if _, ok := m.cfg.Registry.Get(d.To); !ok {
		m.traceDelivered(ev, ResultUnknownDestination)
		return meshproto.DeliverReply{Result: ResultUnknownDestination}, nil
	}
	// Duplicate filter (PRD-09 P09-R4), keyed by the origin so a path change does not
	// defeat it: record before delivering, confirm after.
	st, err := m.cfg.Dedup.Begin(origin, d.MsgID)
	if err != nil {
		return meshproto.DeliverReply{}, coded("internal", "dedup: "+err.Error())
	}
	if st == spool.DedupDelivered {
		m.traceDelivered(ev, "duplicate")
		return meshproto.DeliverReply{Result: ResultDelivered, Dup: true}, nil
	}
	res, detail := m.cfg.Local.Deliver(ctx, d.To, d.Line, DeliverEnv{Hops: d.Hops, From: d.From, Origin: origin, Trace: d.Trace, MsgID: d.MsgID})
	m.traceDelivered(ev, res)
	if res == ResultDelivered {
		if delivered != nil {
			*delivered = append(*delivered, d.MsgID)
		} else if err := m.cfg.Dedup.Done(origin, d.MsgID); err != nil {
			m.log.Warn("dedup done failed", "err", err)
		}
	}
	return meshproto.DeliverReply{Result: res, Detail: detail}, nil
}

// handleDeliverBatch serves deliver_batch: messages from the directly linked peer for entities on
// this machine, applied in order. Relayed messages never come in a batch, so every one must be
// the peer's own. The delivered ones are recorded with one fsync before the answer.
func (m *Mesh) handleDeliverBatch(peer string) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var items []deliverFrame
		if err := json.Unmarshal(body, &items); err != nil {
			return nil, coded("bad_request", "deliver_batch: "+err.Error())
		}
		if m.IsRevoked(peer) {
			return nil, coded("forbidden", "deliver from revoked machine "+peer)
		}
		for _, d := range items {
			if (d.Origin != "" && d.Origin != peer) || machineOf(d.From) != peer {
				return nil, coded("forbidden", "deliver_batch from "+peer+" carries a message from "+string(d.From))
			}
			if machineOf(d.To) != m.cfg.Machine {
				return nil, coded("bad_request", "deliver_batch for "+string(d.To)+" sent to "+m.cfg.Machine)
			}
		}
		m.stats.BatchesIn.Add(1)
		start := time.Now()
		var delivered []string
		results := make([]meshproto.DeliverReply, 0, len(items))
		var firstErr error
		for _, d := range items {
			if len(results) > 0 && time.Since(start) > batchBudget {
				break
			}
			dr, err := m.deliverHere(ctx, peer, d, &delivered)
			if err != nil {
				firstErr = err
				break
			}
			results = append(results, dr)
			if dr.Result != ResultDelivered && dr.Result != ResultUnknownDestination {
				break // order: nothing after a message that did not finish
			}
		}
		if err := m.cfg.Dedup.DoneMany(peer, delivered); err != nil {
			m.log.Warn("dedup done failed", "err", err)
		}
		if len(results) == 0 && firstErr != nil {
			return nil, firstErr
		}
		return reply(meshproto.DeliverBatchReply{Results: results})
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
