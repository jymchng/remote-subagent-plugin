package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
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
	ResultMoved              = "moved"   // the session is on another machine now; Detail is its new ID
	ResultExpired            = "expired" // OnOutcome only: it waited in the spool longer than its TTL
)

// Send accepts one cross-session line for an entity owned by ANOTHER machine. The line is
// appended to the spool and fsynced before Send returns (PRD-09 P09-R1), so "queued" means the
// message survives a crash of this daemon. Delivery then happens in the background, in order per
// (sender, destination), with retries, until the owner acknowledges it.
//
// from is the sending entity as THIS machine knows it. line is the original line from the
// sender's SendMessage, unmodified: the owning machine rewrites `from` for itself (PRD-08 P08-R4).
func (m *Mesh) Send(to, from entity.ID, line []byte, hops int) (result, detail string) {
	return m.SendID(to, from, line, hops, "")
}

// SendID is Send for a line whose message id the caller already knows ("": the line's own, or a new one).
func (m *Mesh) SendID(to, from entity.ID, line []byte, hops int, msgID string) (result, detail string) {
	if m.closed.Load() {
		return ResultUnreachable, "mesh closed"
	}
	owner := machineOf(to)
	if owner == "" || owner == m.cfg.Machine {
		return ResultUnknownDestination, "not a remote entity: " + string(to)
	}
	if _, ok := m.cfg.Registry.Get(to); !ok && !m.movedThere(to) {
		return ResultUnknownDestination, "no such entity: " + string(to)
	}
	if m.IsRevoked(owner) {
		// Its sessions stay listed as orphaned (P04-R8), but nothing can reach them: refuse rather
		// than acknowledge a message that would wait in the spool until it expires.
		return ResultUnreachable, "machine " + owner + " is revoked"
	}
	if msgID == "" {
		if sc, err := wire.Scan(line); err == nil {
			msgID = sc.MsgID()
		}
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

// deliveryLanes is how many batches can be in flight to one machine at once (S6). A destination
// session always maps to the same lane (laneOf), so a lane still has one batch in flight for any
// (sender, destination) pair and order holds across retries; the lanes let the other sessions' messages
// move while one batch waits on a slow session or an fsync.
var deliveryLanes = 8

// laneOf is the lane of a destination: a hash of its ID, the same on every call.
func laneOf(dest entity.ID) int {
	h := fnv.New32a()
	h.Write([]byte(dest))
	return int(h.Sum32() % uint32(deliveryLanes))
}

// laneKey names one worker: a destination machine and one of its lanes.
type laneKey struct {
	machine string
	lane    int
}

// senderLoop drains the spool toward every peer. One goroutine per destination machine and lane keeps a
// slow or dead peer from delaying the others (P09-R6) and keeps one in-flight message per
// (sender, destination) pair, which is what makes delivery order hold across retries.
func (m *Mesh) senderLoop(ctx context.Context) {
	workers := map[laneKey]context.CancelFunc{}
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
		// one worker per remote machine and lane that has anything pending
		want := map[laneKey]bool{}
		for _, d := range m.cfg.Spool.Dests() {
			want[laneKey{machineOf(d), laneOf(d)}] = true
		}
		mu.Lock()
		for key := range want {
			if key.machine == "" || key.machine == m.cfg.Machine {
				continue
			}
			if _, running := workers[key]; running {
				continue
			}
			wctx, cancel := context.WithCancel(ctx)
			workers[key] = cancel
			key, mach := key, key.machine
			m.goRun(func() {
				m.machineWorker(wctx, mach, key.lane)
				if workerExitHook != nil {
					workerExitHook(mach)
				}
				mu.Lock()
				delete(workers, key)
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

// machineWorker delivers everything queued for one lane of one machine, oldest first, until
// nothing is left.
func (m *Mesh) machineWorker(ctx context.Context, machine string, lane int) {
	backoff := m.cfg.RetryMin
	for ctx.Err() == nil {
		msgs := m.pendingFor(machine, lane, 256)
		if len(msgs) == 0 {
			return
		}
		path := m.pathChange() // before looking, so that a path found meanwhile is not missed
		c := m.connTo(machine)
		if c == nil {
			progressed := m.relayPending(ctx, machine, msgs)
			if progressed {
				backoff = m.cfg.RetryMin
				continue
			}
		}
		if c == nil { // D14: the machine is away; hold, no retry traffic, resume on link up
			wait := m.cfg.RetryMax
			if m.relayPath(machine) != "" { // a peer has a link to it, or had one a moment ago: it may be back already
				wait = backoff
				backoff = min(2*backoff, m.cfg.RetryMax)
			}
			select {
			case <-ctx.Done():
				return
			case <-path:
				backoff = m.cfg.RetryMin
			case <-time.After(wait):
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

// pendingFor returns up to limit queued messages for the entities of machine in lane, in delivery
// order: for every sender the order they were accepted in (Seq), across senders by enqueue time.
func (m *Mesh) pendingFor(machine string, lane, limit int) []spool.Message {
	var all []spool.Message
	mine := m.cfg.Spool.DestsWhere(func(d entity.ID) bool { return machineOf(d) == machine && laneOf(d) == lane })
	for _, d := range mine {
		all = append(all, m.cfg.Spool.Pending(d, limit)...)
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
	// The finished prefix leaves the spool in one commit (AckMany), not one per message: acks
	// sharing the commit loop with appends would each wait for an append's fsync.
	var acks []spool.AckRef
	for i, dr := range br.Results {
		if i >= len(msgs) || !m.finished(msgs[i], dr) {
			if i < len(msgs) {
				m.traceRetry(evs[i], dr.Result)
			}
			break
		}
		acks = append(acks, msgs[i].Ref())
	}
	if err := m.cfg.Spool.AckMany(acks); err != nil {
		m.log.Warn("ack failed: the batch is sent again and the owner's dedup answers", "err", err)
		return 0, false
	}
	for i := range acks {
		m.account(msgs[i], evs[i], br.Results[i])
	}
	return len(acks), false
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

// finished reports whether the owner's answer ends msg's time in the spool: delivered, or gone
// for good on the owner. Anything else is transient and the message is retried.
func (m *Mesh) finished(msg spool.Message, dr meshproto.DeliverReply) bool {
	return finishedResult(dr.Result) && (dr.Result != ResultMoved || m.redirect(msg, entity.ID(dr.Detail)))
}

// movedThere: a session of ours became to, on a machine that has not announced it since this daemon started.
func (m *Mesh) movedThere(to entity.ID) bool {
	for _, e := range m.cfg.Registry.Snapshot().All() {
		if e.MovedTo() == to {
			return true
		}
	}
	return false
}

// redirect queues msg for the session's new ID. It keeps its message ID, so sending it twice is harmless.
func (m *Mesh) redirect(msg spool.Message, to entity.ID) bool {
	owner := machineOf(to)
	if _, _, ok := to.Split(); !ok || to == msg.Dest || msg.Hops >= maxRelayHops {
		m.log.Warn("message dropped: its session moved too often", "to", to, "msg_id", msg.MsgID)
		return true
	}
	if owner == m.cfg.Machine { // it moved here
		res, _ := m.cfg.Local.Deliver(context.Background(), to, msg.Line, DeliverEnv{Hops: msg.Hops + 1, From: msg.From, Origin: m.cfg.Machine, MsgID: msg.MsgID})
		return finishedResult(res)
	}
	_, err := m.cfg.Spool.Append(spool.Message{MsgID: msg.MsgID, Dest: to, From: msg.From, Line: msg.Line, Hops: msg.Hops + 1})
	if err != nil {
		m.log.Warn("cannot send a message after its session", "to", to, "msg_id", msg.MsgID, "err", err)
		return false
	}
	m.wake()
	return true
}

// account records a finished message (already acked): counters, log and its acked span.
func (m *Mesh) account(msg spool.Message, ev obs.Event, dr meshproto.DeliverReply) {
	switch dr.Result {
	case ResultDelivered:
		m.stats.Delivered.Add(1)
		ev.Result = ResultDelivered
		if dr.Dup {
			m.stats.Duplicates.Add(1)
			ev.Result = "duplicate"
		}
	case ResultUnknownDestination:
		m.log.Warn("message dropped: unknown destination", "to", msg.Dest, "msg_id", msg.MsgID)
		ev.Result = ResultUnknownDestination
	}
	m.traceAcked(ev)
	if dr.Result == ResultMoved {
		if m.cfg.OnMoved != nil {
			m.cfg.OnMoved(msg, entity.ID(dr.Detail))
		}
		return
	}
	m.outcome(msg, dr.Result)
}

func (m *Mesh) outcome(msg spool.Message, result string) {
	if m.cfg.OnOutcome != nil {
		m.cfg.OnOutcome(msg, result)
	}
}

// finish applies the owner's answer for msg: true when it has left the spool for good.
func (m *Mesh) finish(msg spool.Message, ev obs.Event, dr meshproto.DeliverReply) bool {
	if !m.finished(msg, dr) { // unreachable, busy, ...: transient, retry later
		m.traceRetry(ev, dr.Result)
		return false
	}
	// delivered, or gone for good on the owner: drop it, do not retry forever
	_ = m.cfg.Spool.Ack(msg.Dest, msg.MsgID)
	m.account(msg, ev, dr)
	return true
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
			if err := m.verifyOrigin(origin, d.SignedBytes(), d.Sig, d.Cert); err != nil {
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

// notReadyDetail explains the transient answer given before Config.Ready.
const notReadyDetail = "still finding this machine's sessions"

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
	// Read before the lookup: a session found between the two must not be answered as gone.
	ready := m.ready()
	if _, ok := m.cfg.Registry.Get(d.To); !ok {
		dr := m.unknownHere(ready)
		m.traceDelivered(ev, dr.Result)
		return dr, nil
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
	if res == ResultUnknownDestination && !ready {
		res, detail = ResultUnreachable, notReadyDetail
	}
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
		results, delivered, firstErr := m.applyBatch(ctx, peer, items)
		if err := m.cfg.Dedup.DoneMany(peer, delivered); err != nil {
			m.log.Warn("dedup done failed", "err", err)
		}
		if len(results) == 0 && firstErr != nil {
			return nil, firstErr
		}
		return reply(meshproto.DeliverBatchReply{Results: results})
	}
}

// applyBatch delivers items (all for sessions of this machine) and returns the results of the
// finished prefix, in batch order, and the ids to record as delivered.
//
// Order is owed per sender and destination (P09-R2), and every item of a batch has the same
// sending machine, so the items for one destination are applied in order while different
// destinations run at once: a batch costs about its slowest session, not the sum of all of them
// (S6). The reply still stops at the first item, in batch order, that did not finish; an item for
// another destination already delivered past that point is in delivered, so its resend is answered
// as a duplicate and not delivered twice.
func (m *Mesh) applyBatch(ctx context.Context, peer string, items []deliverFrame) ([]meshproto.DeliverReply, []string, error) {
	start := time.Now()
	n := len(items)
	res := make([]meshproto.DeliverReply, n)
	errs := make([]error, n)
	tried := make([]bool, n)
	groups := map[entity.ID][]int{}
	var order []entity.ID
	for i, d := range items {
		if _, ok := groups[d.To]; !ok {
			order = append(order, d.To)
		}
		groups[d.To] = append(groups[d.To], i)
	}
	var mu sync.Mutex
	var delivered []string
	run := func(idx []int) {
		var mine []string
		if len(idx) > 1 && m.cfg.Local.DeliverMany != nil && m.cfg.Local.Paced() {
			for _, i := range idx {
				tried[i] = true
			}
			mine = m.deliverMany(ctx, peer, items, idx, res, errs)
			mu.Lock()
			delivered = append(delivered, mine...)
			mu.Unlock()
			return
		}
		for _, i := range idx {
			if i > 0 && time.Since(start) > batchBudget {
				break // the owner starts no new message after the budget
			}
			tried[i] = true
			res[i], errs[i] = m.deliverHere(ctx, peer, items[i], &mine)
			if errs[i] != nil || !finishedResult(res[i].Result) {
				break // order: nothing after a message for this destination that did not finish
			}
		}
		mu.Lock()
		delivered = append(delivered, mine...)
		mu.Unlock()
	}
	if len(order) == 1 {
		run(groups[order[0]])
	} else {
		var wg sync.WaitGroup
		for _, dest := range order {
			idx := groups[dest]
			wg.Add(1)
			go func() { defer wg.Done(); run(idx) }()
		}
		wg.Wait()
	}
	var out []meshproto.DeliverReply
	for i := 0; i < n; i++ {
		if !tried[i] {
			break
		}
		if errs[i] != nil {
			if len(out) == 0 {
				return nil, delivered, errs[i]
			}
			break
		}
		out = append(out, res[i])
		if !finishedResult(res[i].Result) {
			break
		}
	}
	return out, delivered, nil
}

// deliverMany is deliverHere for several messages of a batch, items[i] for i in idx, that are for one entity:
// they are handed over together, so that those which wait for the session's next slot are merged. It fills res
// and errs and returns the ids delivered.
func (m *Mesh) deliverMany(ctx context.Context, origin string, items []deliverFrame, idx []int, res []meshproto.DeliverReply, errs []error) (delivered []string) {
	ready := m.ready() // before the lookup, as in deliverHere
	to := items[idx[0]].To
	_, known := m.cfg.Registry.Get(to)
	ev := func(i int) obs.Event {
		return obs.Event{TraceID: items[i].Trace, MsgID: items[i].MsgID, Entity: string(to), Peer: origin}
	}
	var lines []DeliverLine
	var at []int
	for _, i := range idx {
		d := items[i]
		if m.cfg.Tracer != nil {
			e := ev(i)
			e.Name, e.Bytes = obs.SpanOwnerRecv, len(d.Line)
			m.emit(e)
		}
		if !known {
			res[i] = m.unknownHere(ready)
			m.traceDelivered(ev(i), res[i].Result)
			continue
		}
		st, err := m.cfg.Dedup.Begin(origin, d.MsgID)
		if err != nil { // nothing after it may be delivered
			errs[i] = coded("internal", "dedup: "+err.Error())
			break
		}
		if st == spool.DedupDelivered {
			m.traceDelivered(ev(i), "duplicate")
			res[i] = meshproto.DeliverReply{Result: ResultDelivered, Dup: true}
			continue
		}
		lines = append(lines, DeliverLine{Line: d.Line, Env: DeliverEnv{Hops: d.Hops, From: d.From, Origin: origin, Trace: d.Trace, MsgID: d.MsgID}})
		at = append(at, i)
	}
	if len(lines) == 0 {
		return nil
	}
	for k, r := range m.cfg.Local.DeliverMany(ctx, to, lines) {
		i := at[k]
		res[i] = meshproto.DeliverReply{Result: r.Result, Detail: r.Detail}
		if r.Result == ResultUnknownDestination {
			res[i] = m.unknownHere(ready)
		}
		m.traceDelivered(ev(i), res[i].Result)
		if r.Result == ResultDelivered {
			delivered = append(delivered, items[i].MsgID)
		}
	}
	return delivered
}

// unknownHere is the answer for a destination this machine does not have: final once it knows its sessions.
func (m *Mesh) unknownHere(ready bool) meshproto.DeliverReply {
	if !ready {
		return meshproto.DeliverReply{Result: ResultUnreachable, Detail: notReadyDetail}
	}
	return meshproto.DeliverReply{Result: ResultUnknownDestination}
}

func finishedResult(r string) bool {
	return r == ResultDelivered || r == ResultUnknownDestination || r == ResultMoved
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
	rk, reply, err := c.Call(ctx, meshproto.ClassOf(kind), kind, body)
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
	out := []MachineInfo{{Name: m.cfg.Machine, Self: true, Up: true, OutboundOnly: m.OutboundOnly()}}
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
				mi.Up, mi.Since, mi.Inbound, mi.Path = true, p.since, p.inbound, pathOf(p.conn)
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
			out[i].OutboundOnly = m.outboundOnly(out[i].Name)
			out[i].Sponsor = m.sponsorOf(out[i].Name)
			if out[i].Sponsor == m.cfg.Machine && out[i].Up {
				out[i].Path = "ssh"
			}
			if !out[i].Up && !out[i].Left && out[i].Health == "" {
				out[i].Path = m.relayPath(out[i].Name)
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
	// Path is how we reach it: "direct", "ssh", "relayed via <machine>" or "" (PRD-32 P32-R5).
	Path string `json:"path,omitempty"`
	// OutboundOnly: nobody can dial it.
	OutboundOnly bool `json:"outbound_only,omitempty"`
	// Sponsor, for an SSH guest, is the member that started it (PRD-35).
	Sponsor string `json:"sponsor,omitempty"`
}
