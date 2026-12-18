package mesh

import (
	"context"
	"encoding/json"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
)

// Observability of the mesh (PRD-18): span events of every message that crosses machines, the
// probe round-trip time per peer, member counts, link queues and the trace query RPC.

// KindTrace asks a peer for the span events it holds for some trace or msg IDs (P18-R6). It
// rides ClassRPC on a direct link; a peer that predates it answers unknown_kind.
//
// It is declared here, not in meshproto, so that this change stays inside the mesh package; the
// integration owner may move it next to the other kinds.
const KindTrace = "trace"

// traceRequest and traceReply are KindTrace's bodies.
type traceRequest struct {
	IDs []string `json:"ids"`
}

type traceReply struct {
	Events []obs.Event `json:"events"`
}

// deliverFrame is meshproto.Deliver plus the trace ID of the message (P18-R5). A receiver that
// does not know the field ignores it; a sender that does not send it gives "" and the receiver
// logs its events under the msg_id alone, which `rsap trace` joins on.
type deliverFrame struct {
	meshproto.Deliver
	Trace string `json:"trace,omitempty"`
}

// msgTraces maps the msg_id of a queued message to its trace ID on the origin, from ingress until
// the message leaves the spool. A restart loses it: the next attempt gets a new trace ID, and the
// msg_id still ties the events together.
type msgTraces struct{ m sync.Map }

func (t *msgTraces) set(msgID, trace string) { t.m.Store(msgID, trace) }

func (t *msgTraces) get(msgID string) string {
	if v, ok := t.m.Load(msgID); ok {
		return v.(string)
	}
	tr := obs.NewTraceID()
	t.m.Store(msgID, tr)
	return tr
}

func (t *msgTraces) done(msgID string) { t.m.Delete(msgID) }

// spoolAppend is how long Send's durable append takes (P18-R3).
var spoolAppend = obs.Default.NewHistogram("rsap_spool_append_seconds", "Time to append and fsync one message in the outbound spool.")

func (m *Mesh) emit(ev obs.Event) { m.cfg.Tracer.Emit(ev) }

// noteRTT records the round-trip time of a direct probe to peer.
func (m *Mesh) noteRTT(peer string, d time.Duration) { m.rtt.Store(peer, d) }

// RTT is the last direct probe round trip to peer; 0 when none has been measured.
func (m *Mesh) RTT(peer string) time.Duration {
	if v, ok := m.rtt.Load(peer); ok {
		return v.(time.Duration)
	}
	return 0
}

// MemberCounts counts the machines this one knows by SWIM state (alive, suspect, dead, left),
// itself included as alive.
func (m *Mesh) MemberCounts() map[string]int {
	out := map[string]int{meshproto.MemberAlive: 1}
	m.kmu.Lock()
	for n, v := range m.swim.mem {
		if n != m.cfg.Machine {
			out[v.state]++
		}
	}
	m.kmu.Unlock()
	return out
}

// Suspicions is how many times this machine has suspected a member (probe failed).
func (m *Mesh) Suspicions() int64 { return m.swim.suspected.Load() }

// LinkQueues sums the frames waiting to be written, per traffic class, over every live link.
func (m *Mesh) LinkQueues() [meshproto.NumClasses]int {
	var out [meshproto.NumClasses]int
	for _, c := range m.upConns() {
		for cl := meshproto.Class(0); cl < meshproto.NumClasses; cl++ {
			out[cl] += c.Queued(cl)
		}
	}
	return out
}

// linkTraffic keeps the frame and byte totals of the links. A link's counts move from the open
// set to the closed totals when it goes down, under Mesh.mu, so the sums never go backwards.
type linkTraffic struct {
	conns                    map[*link.Conn]struct{}
	frIn, frOut, byIn, byOut uint64
	bytesUnknown             bool
}

func (t *linkTraffic) open(c *link.Conn) {
	if t.conns == nil {
		t.conns = map[*link.Conn]struct{}{}
	}
	t.conns[c] = struct{}{}
}

func (t *linkTraffic) closed(c *link.Conn) {
	if _, ok := t.conns[c]; !ok {
		return
	}
	delete(t.conns, c)
	fi, fo, bi, bo, ok := connTraffic(c)
	t.frIn, t.frOut, t.byIn, t.byOut = t.frIn+fi, t.frOut+fo, t.byIn+bi, t.byOut+bo
	t.bytesUnknown = t.bytesUnknown || !ok
}

// connTraffic reads one link's counters. Bytes come from an optional Bytes() (in, out uint64)
// method on link.Conn; ok is false when the link layer does not count bytes.
func connTraffic(c *link.Conn) (fi, fo, bi, bo uint64, ok bool) {
	fi, fo = c.Frames()
	if b, has := any(c).(interface{ Bytes() (uint64, uint64) }); has {
		bi, bo = b.Bytes()
		return fi, fo, bi, bo, true
	}
	return fi, fo, 0, 0, false
}

// LinkTraffic is the total of frames, and of bytes when the link layer counts them, over every
// link this mesh has had. The totals only grow.
func (m *Mesh) LinkTraffic() (framesIn, framesOut, bytesIn, bytesOut uint64, bytesKnown bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t := &m.traffic
	framesIn, framesOut, bytesIn, bytesOut, bytesKnown = t.frIn, t.frOut, t.byIn, t.byOut, !t.bytesUnknown
	for c := range t.conns {
		fi, fo, bi, bo, ok := connTraffic(c)
		framesIn, framesOut, bytesIn, bytesOut = framesIn+fi, framesOut+fo, bytesIn+bi, bytesOut+bo
		bytesKnown = bytesKnown && ok
	}
	return
}

// upConns are the links that are not closed (liveConns may include one that just dropped).
func (m *Mesh) upConns() []*link.Conn {
	var out []*link.Conn
	for _, c := range m.liveConns() {
		select {
		case <-c.Done():
		default:
			out = append(out, c)
		}
	}
	return out
}

// ListenerUp reports whether the mesh listener accepts connections: true when this machine is
// not configured to listen. It dials the bound address, so call it at health-check rates only.
func (m *Mesh) ListenerUp() bool {
	if m.cfg.ListenAddr == "" {
		return true
	}
	if m.ln == nil || m.lnDown.Load() {
		return false
	}
	addr := m.ln.Addr().(*net.TCPAddr)
	host := addr.IP
	if host == nil || host.IsUnspecified() {
		host = net.IPv4(127, 0, 0, 1)
		if addr.IP != nil && addr.IP.To4() == nil {
			host = net.IPv6loopback
		}
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host.String(), strconv.Itoa(addr.Port)), 500*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// StopListening closes the mesh listener (links already up stay up). Health checks and tests use
// it; the daemon does not.
func (m *Mesh) StopListening() {
	if m.ln != nil {
		m.lnDown.Store(true)
		m.ln.Close()
	}
}

// handleTrace answers KindTrace from the local tracer.
func (m *Mesh) handleTrace() link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var r traceRequest
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, coded("bad_request", "trace: "+err.Error())
		}
		if len(r.IDs) > 64 {
			r.IDs = r.IDs[:64]
		}
		return json.Marshal(traceReply{Events: m.cfg.Tracer.Find(r.IDs...)})
	}
}

// TraceQuery asks machine, over a direct link, for its events about ids.
func (m *Mesh) TraceQuery(ctx context.Context, machine string, ids []string) ([]obs.Event, error) {
	c := m.connTo(machine)
	if c == nil {
		return nil, errNoLink(machine)
	}
	body, _ := json.Marshal(traceRequest{IDs: ids})
	kind, reply, err := c.Call(ctx, meshproto.ClassRPC, KindTrace, body)
	if err != nil {
		return nil, err
	}
	if kind == meshproto.KindError {
		var eb meshproto.ErrorBody
		_ = json.Unmarshal(reply, &eb)
		return nil, coded(eb.Code, eb.Message)
	}
	var tr traceReply
	if err := json.Unmarshal(reply, &tr); err != nil {
		return nil, err
	}
	return tr.Events, nil
}

func errNoLink(machine string) error { return coded("no_link", "no live link to "+machine) }
