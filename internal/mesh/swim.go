package mesh

import (
	"context"
	"encoding/json"
	"math"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/wheel"
)

// SWIM-style failure detection (PRD-05 P05-R1, R4, R6, R9) on top of gossip.go.
//
//   - Every ProbeInterval one member is probed over the ctrl class (frame `probe`). No answer within
//     ProbeTimeout: up to ProbeIndirect other linked members are asked to probe it (`probe_req`).
//     Still nothing: it becomes `suspect`.
//   - A suspect that does not refute within SuspicionTimeout * max(1, log2 N) becomes `dead`.
//   - Merge rule (P05-R4): the higher incarnation wins; at equal incarnation left > dead > suspect > alive.
//     A machine refutes suspicion about itself by raising its own incarnation above the accusation.
//     The incarnation starts at the start time in milliseconds, so a restarted machine always beats
//     what the others remember of its previous run (dead or left) and "resumes" (P05-R6).
//   - Dead members are kept for DeadTTL, then forgotten. A dead or left member is never learned from
//     hearsay, so forgetting cannot be undone by a neighbour that has not forgotten yet.
//   - Anti-entropy (P05-R9): every AntiEntropyEvery one random linked peer and we swap full member
//     tables (`sync`).
//
// The link ping (internal/link) still closes a link whose peer is gone. SWIM adds detection of a peer
// whose link is up but whose daemon no longer answers, and detection through a third machine when
// only one path is broken.

// Defaults of the PRD (P05-R1, R6, R9). Config fields set to zero take these.
const (
	defProbeInterval = time.Second
	defProbeTimeout  = 500 * time.Millisecond
	defProbeIndirect = 3
	defSuspicion     = 5 * time.Second
	defDeadTTL       = 24 * time.Hour
	defAntiEntropy   = 30 * time.Second
)

type swimMem struct {
	state string
	inc   uint64
	since time.Time // when it entered state
}

type swimState struct {
	selfInc   atomic.Uint64
	mem       map[string]*swimMem // guarded by Mesh.kmu
	suspected atomic.Int64        // suspicions this machine raised itself (probe failed); tests and stats
	frozen    atomic.Bool         // tests: stop answering probes and refuting, as a hung daemon would
	blocked   sync.Map            // tests: names whose DIRECT probe is dropped
	inflight  sync.Map            // names with a probe in progress
}

func (m *Mesh) probeInterval() time.Duration { return durOr(m.cfg.ProbeInterval, defProbeInterval) }
func (m *Mesh) probeTimeout() time.Duration  { return durOr(m.cfg.ProbeTimeout, defProbeTimeout) }
func (m *Mesh) deadTTL() time.Duration       { return durOr(m.cfg.DeadTTL, defDeadTTL) }
func (m *Mesh) antiEntropyEvery() time.Duration {
	return durOr(m.cfg.AntiEntropyEvery, defAntiEntropy)
}

func durOr(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// indirectK is k of P05-R1: 0 in Config means the default 3, negative means none (tests).
func (m *Mesh) indirectK() int {
	switch {
	case m.cfg.ProbeIndirect == 0:
		return defProbeIndirect
	case m.cfg.ProbeIndirect < 0:
		return 0
	}
	return m.cfg.ProbeIndirect
}

// suspicionTimeout scales with log2 of the member count (P05-R1).
func (m *Mesh) suspicionTimeout(n int) time.Duration {
	base := durOr(m.cfg.SuspicionTimeout, defSuspicion)
	return time.Duration(float64(base) * math.Max(1, math.Log2(float64(n))))
}

func rank(state string) int {
	switch state {
	case meshproto.MemberSuspect:
		return 1
	case meshproto.MemberDead:
		return 2
	case meshproto.MemberLeft:
		return 3
	}
	return 0
}

// selfIncarnation is our own incarnation number.
func (m *Mesh) selfIncarnation() uint64 {
	if v := m.swim.selfInc.Load(); v != 0 {
		return v
	}
	m.swim.selfInc.CompareAndSwap(0, uint64(m.cfg.Now().UnixMilli()))
	return m.swim.selfInc.Load()
}

// refute answers an accusation seen at incarnation `seen` by raising ours above it and telling
// everyone. It reports whether anything changed.
func (m *Mesh) refute(seen uint64) bool {
	if m.swim.frozen.Load() {
		return false
	}
	for {
		cur := m.selfIncarnation()
		if cur > seen {
			return false // already above the accusation
		}
		if m.swim.selfInc.CompareAndSwap(cur, seen+1) {
			break
		}
	}
	m.broadcastGossip()
	return true
}

// swimMerge applies what we heard (or concluded) about a machine and reports whether it changed
// what we know. See the package comment for the rule.
func (m *Mesh) swimMerge(name, state string, inc uint64) bool {
	if name == "" {
		return false
	}
	if state == "" {
		state = meshproto.MemberAlive
	}
	if name == m.cfg.Machine {
		if (state == meshproto.MemberSuspect || state == meshproto.MemberDead) && inc >= m.selfIncarnation() {
			return m.refute(inc)
		}
		return false
	}
	if m.IsRevoked(name) {
		return false
	}
	now := m.cfg.Now()
	m.kmu.Lock()
	defer m.kmu.Unlock()
	if m.swim.mem == nil {
		m.swim.mem = map[string]*swimMem{}
	}
	cur := m.swim.mem[name]
	if cur == nil {
		if state != meshproto.MemberAlive {
			return false // we do not learn dead or left machines from hearsay
		}
		m.swim.mem[name] = &swimMem{state: state, inc: inc, since: now}
		return true
	}
	if inc < cur.inc || (inc == cur.inc && rank(state) <= rank(cur.state)) {
		return false
	}
	cur.state, cur.inc, cur.since = state, inc, now
	if k := m.known[name]; k != nil {
		k.state = state
	}
	if state == meshproto.MemberDead {
		// told by a neighbour rather than concluded here: its sessions are unreachable all the same.
		// Registry never calls back into the mesh, so doing it under kmu is safe.
		m.cfg.Registry.MarkMachine(name, entity.StatusUnreachable)
	}
	return true
}

// memberState is the state and incarnation we hold for a machine ("" if none).
func (m *Mesh) memberState(name string) (string, uint64) {
	m.kmu.Lock()
	defer m.kmu.Unlock()
	if v := m.swim.mem[name]; v != nil {
		return v.state, v.inc
	}
	return "", 0
}

// swimStateOf is the state of a machine when it is not simply alive ("" otherwise).
func (m *Mesh) swimStateOf(name string) string {
	st, _ := m.memberState(name)
	if st == meshproto.MemberAlive {
		return ""
	}
	return st
}

// swimViewLocked returns the state and incarnation to gossip about name. m.kmu must be held.
func (m *Mesh) swimViewLocked(name, fallback string) (string, uint64) {
	if v := m.swim.mem[name]; v != nil {
		return v.state, v.inc
	}
	return fallback, 0
}

// ---------------------------------------------------------------- handlers

// probeNow answers the ordinary probe, that of a machine which holds us for alive.
func (m *Mesh) probeNow(body []byte) ([]byte, bool) {
	var p meshproto.Probe
	if m.swim.frozen.Load() || json.Unmarshal(body, &p) != nil || p.Suspect {
		return nil, false
	}
	wheel.Nudge() // our own probe goes out with the answer when it is nearly due
	b, err := reply(meshproto.ProbeReply{OK: true, Inc: m.selfIncarnation()})
	return b, err == nil
}

func (m *Mesh) handleProbe(peer string) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		if m.swim.frozen.Load() {
			return nil, coded("unavailable", "not answering")
		}
		var p meshproto.Probe
		_ = json.Unmarshal(body, &p)
		if p.Suspect && p.Inc >= m.selfIncarnation() {
			m.refute(p.Inc) // the prober holds us suspect: refute at once
		}
		return reply(meshproto.ProbeReply{OK: true, Inc: m.selfIncarnation()})
	}
}

// handleProbeReq probes Target on behalf of the asker (indirect probe). With no link to Target it can still answer in two
// cases, both about guests, and neither lets two machines vouch for each other in a circle: it asks the sponsor of a
// guest, and it tells its own guest, which can ask nobody else and is never believed about others, what it holds itself.
// A sponsor also answers for its guest from what it holds: it probes the guest itself, and one more round trip over ssh
// may not fit in the time the asker waits. A suspicion goes to the guest all the same: only the guest can refute it.
func (m *Mesh) handleProbeReq(peer string) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		if m.swim.frozen.Load() {
			return nil, coded("unavailable", "not answering")
		}
		var p meshproto.Probe
		if err := json.Unmarshal(body, &p); err != nil {
			return nil, coded("bad_request", "probe_req: "+err.Error())
		}
		if p.Target == m.cfg.Machine {
			return reply(meshproto.ProbeReply{OK: true, Inc: m.selfIncarnation()})
		}
		if p.Target == peer {
			return reply(meshproto.ProbeReply{OK: false})
		}
		c := m.connTo(p.Target)
		if (c == nil && m.isGuest(peer)) || (c != nil && m.isGuest(p.Target) && !p.Suspect) {
			st, inc := m.memberState(p.Target)
			return reply(meshproto.ProbeReply{OK: st == meshproto.MemberAlive, Inc: inc})
		}
		if c == nil {
			if s := m.sponsorOf(p.Target); s != "" && s != peer && s != m.cfg.Machine {
				if sc := m.connTo(s); sc != nil {
					return m.askSponsor(ctx, sc, body)
				}
			}
			return reply(meshproto.ProbeReply{OK: false})
		}
		r, ok := m.probeConn(ctx, c, meshproto.Probe{Suspect: p.Suspect, Inc: p.Inc})
		return reply(meshproto.ProbeReply{OK: ok, Inc: r.Inc})
	}
}

func (m *Mesh) askSponsor(ctx context.Context, c *link.Conn, body []byte) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, 2*m.probeTimeout())
	defer cancel()
	kind, rep, err := c.Call(cctx, meshproto.ClassCtrl, meshproto.KindProbeReq, body)
	if err != nil || kind == meshproto.KindError {
		return reply(meshproto.ProbeReply{OK: false})
	}
	return rep, nil
}

// handleSync is anti-entropy: merge the caller's table, answer with ours.
func (m *Mesh) handleSync(peer string, c *link.Conn) link.Handler {
	g := m.handleGossip(peer, c)
	return func(ctx context.Context, body []byte) ([]byte, error) {
		if _, err := g(ctx, body); err != nil {
			return nil, err
		}
		return m.gossipBody(), nil
	}
}

// ---------------------------------------------------------------- probing

func (m *Mesh) probeConn(ctx context.Context, c *link.Conn, p meshproto.Probe) (meshproto.ProbeReply, bool) {
	var r meshproto.ProbeReply
	b, _ := json.Marshal(p)
	cctx, cancel := context.WithTimeout(ctx, m.probeTimeout())
	defer cancel()
	kind, rb, err := c.Call(cctx, meshproto.ClassCtrl, meshproto.KindProbe, b)
	if err != nil || kind == meshproto.KindError || json.Unmarshal(rb, &r) != nil {
		return r, false
	}
	return r, r.OK
}

// alive records a successful probe and spreads the news if it changed anything.
func (m *Mesh) probeAnswered(name string, inc uint64) {
	if m.swimMerge(name, meshproto.MemberAlive, inc) {
		m.broadcastGossip()
	}
}

// probeTarget probes one member: directly, then through up to k others, then suspects it.
func (m *Mesh) probeTarget(ctx context.Context, name string) {
	st, inc := m.memberState(name)
	if st == "" || st == meshproto.MemberLeft || m.IsRevoked(name) {
		return
	}
	p := meshproto.Probe{Suspect: st == meshproto.MemberSuspect || st == meshproto.MemberDead, Inc: inc}
	if _, blocked := m.swim.blocked.Load(name); !blocked {
		if c := m.connTo(name); c != nil {
			t0 := time.Now()
			if r, ok := m.probeConn(ctx, c, p); ok {
				m.noteRTT(name, time.Since(t0))
				m.probeAnswered(name, r.Inc)
				return
			}
		}
	}
	if k := m.indirectK(); k > 0 {
		var via []*link.Conn
		for _, n := range m.Peers() {
			if n == name {
				continue
			}
			if s, _ := m.memberState(n); s != meshproto.MemberAlive {
				continue
			}
			if c := m.connTo(n); c != nil {
				via = append(via, c)
			}
		}
		rand.Shuffle(len(via), func(i, j int) { via[i], via[j] = via[j], via[i] })
		if len(via) > k {
			via = via[:k]
		}
		if len(via) > 0 {
			body, _ := json.Marshal(meshproto.Probe{Target: name, Suspect: p.Suspect, Inc: inc})
			res := make(chan meshproto.ProbeReply, len(via))
			for _, c := range via {
				c := c
				m.goRun(func() {
					cctx, cancel := context.WithTimeout(ctx, 2*m.probeTimeout())
					defer cancel()
					var r meshproto.ProbeReply
					kind, rb, err := c.Call(cctx, meshproto.ClassCtrl, meshproto.KindProbeReq, body)
					if err != nil || kind == meshproto.KindError || json.Unmarshal(rb, &r) != nil {
						r = meshproto.ProbeReply{}
					}
					res <- r
				})
			}
			for range via {
				select {
				case r := <-res:
					if r.OK {
						m.probeAnswered(name, r.Inc)
						return
					}
				case <-ctx.Done():
					return
				}
			}
		}
	}
	if st == meshproto.MemberAlive && m.swimMerge(name, meshproto.MemberSuspect, inc) {
		m.swim.suspected.Add(1)
		m.log.Info("member suspect", "machine", name)
		m.broadcastGossip()
	}
}

// swimTick turns expired suspicions into deaths and forgets members dead for longer than DeadTTL.
func (m *Mesh) swimTick() {
	now := m.cfg.Now()
	var died, forget []string
	m.kmu.Lock()
	timeout := m.suspicionTimeout(len(m.swim.mem) + 1)
	for n, v := range m.swim.mem {
		switch v.state {
		case meshproto.MemberSuspect:
			if now.Sub(v.since) >= timeout {
				v.state, v.since = meshproto.MemberDead, now
				if k := m.known[n]; k != nil {
					k.state = v.state
				}
				died = append(died, n)
			}
		case meshproto.MemberDead:
			if now.Sub(v.since) >= m.deadTTL() {
				forget = append(forget, n)
			}
		}
	}
	m.kmu.Unlock()
	for _, n := range died {
		m.log.Warn("member dead", "machine", n)
		// Dead means it did not answer in time, even when the TCP link is still up (a hung daemon):
		// its sessions are unreachable until it answers again (D14).
		m.cfg.Registry.MarkMachine(n, entity.StatusUnreachable)
	}
	for _, n := range forget {
		if m.connTo(n) != nil {
			continue
		}
		m.kmu.Lock()
		if v := m.swim.mem[n]; v != nil && v.state == meshproto.MemberDead {
			delete(m.swim.mem, n)
			delete(m.known, n)
			delete(m.invs, n)
		}
		m.kmu.Unlock()
	}
	if len(died) > 0 {
		m.broadcastGossip()
	}
}

// probeTargets are the members worth probing: everything except left machines and dead ones
// we cannot reach anyway.
func (m *Mesh) probeTargets() []string {
	m.kmu.Lock()
	type cand struct{ name, state string }
	var all []cand
	for n, v := range m.swim.mem {
		if v.state != meshproto.MemberLeft {
			all = append(all, cand{n, v.state})
		}
	}
	m.kmu.Unlock()
	var out []string
	for _, c := range all {
		if c.state == meshproto.MemberDead && m.connTo(c.name) == nil {
			continue
		}
		out = append(out, c.name)
	}
	rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

// antiEntropyOnce swaps full member tables with one random linked peer.
func (m *Mesh) antiEntropyOnce(ctx context.Context) {
	peers := m.Peers()
	if len(peers) == 0 {
		return
	}
	name := peers[rand.Intn(len(peers))]
	c := m.connTo(name)
	if c == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	kind, rb, err := c.Call(cctx, meshproto.ClassCtrl, meshproto.KindSync, m.gossipBody())
	if err != nil || kind != meshproto.KindReply {
		return
	}
	if m.isGuest(name) {
		_, _ = m.handleGuestGossip(name)(ctx, rb) // it speaks for itself only, asked or not
		return
	}
	_, _ = m.handleGossip(name, c)(ctx, rb)
}

func (m *Mesh) swimLoop(ctx context.Context) {
	t := wheel.NewTicker(m.probeInterval())
	defer t.Stop()
	ae := wheel.NewTicker(m.antiEntropyEvery())
	defer ae.Stop()
	var order []string
	for {
		select {
		case <-ctx.Done():
			return
		case <-ae.C:
			if !m.swim.frozen.Load() {
				m.antiEntropyOnce(ctx)
			}
		case <-t.C:
			m.swimTick()
			if m.swim.frozen.Load() {
				continue
			}
			if len(order) == 0 {
				order = m.probeTargets()
			}
			if len(order) == 0 {
				continue
			}
			target := order[0]
			order = order[1:]
			if _, busy := m.swim.inflight.LoadOrStore(target, true); busy {
				continue
			}
			m.goRun(func() {
				defer m.swim.inflight.Delete(target)
				pctx, cancel := context.WithTimeout(ctx, 4*m.probeTimeout())
				defer cancel()
				m.probeTarget(pctx, target)
			})
		}
	}
}
