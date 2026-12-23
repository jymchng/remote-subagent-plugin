package mesh

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/sshconn"
)

// Reachability (PRD-32). A machine that nobody can dial is a full member all the same: it says so in its gossip
// (Member.NoListen), nobody wastes dials on it, and it keeps a link to every member that listens. Two such machines
// reach each other through the relay. A machine is outbound-only because it was told so (Config.NoListen) or because
// the peers it asked could not dial it back.
//
// An ssh:// address (package sshconn) is only ever dialled when this machine's own configuration names it. One heard
// from another machine is ignored: it would let a member choose where we run ssh to.

const (
	reachTimeout = 3 * time.Second // of one dial-back (P32-R2)
	reachAsk     = 2               // peers asked per round
)

type reachState struct {
	outbound atomic.Bool  // found to be unreachable
	verdict  atomic.Int32 // of the last round: 0 unknown, 1 reachable, -1 not
	lastAsk  sync.Map     // peer -> time.Time of its last probe request to us
	dialErrs sync.Map     // address -> why the last dial failed
	links    sync.Map     // peer -> []string, the machines it said it is linked to (its last digest)
	telling  atomic.Bool  // tellLinks has a digest on its way

	pathMu sync.Mutex
	path   chan struct{} // closed when a machine may have become reachable
}

// OutboundOnly reports whether other machines cannot dial this one.
func (m *Mesh) OutboundOnly() bool { return m.cfg.NoListen || m.reach.outbound.Load() }

// Reachable is "yes", "no" or "unknown" (nobody has been asked, or nobody could tell).
func (m *Mesh) Reachable() string {
	switch {
	case m.OutboundOnly():
		return "no"
	case m.reach.verdict.Load() > 0:
		return "yes"
	}
	return "unknown"
}

func (m *Mesh) selfMember(state string) meshproto.Member {
	inc := m.selfIncarnation()
	mb := meshproto.Member{Name: m.cfg.Machine, State: state, Inc: inc, ReachInc: inc, NoListen: m.OutboundOnly()}
	if !mb.NoListen {
		mb.Addr = m.advertisedAddr()
	}
	return mb
}

// usableAddr is the address to dial for what a machine advertises, seen over a link from remote; "" if there is none:
// no host:port, no host at all, the loopback address of another host, or this machine's own listener (what "this
// host" becomes when the link came through an SSH forward). remote is "" for hearsay.
func (m *Mesh) usableAddr(addr, remote string) string {
	overSSH := sshconn.Is(remote)
	if overSSH {
		remote = ""
	}
	a := completeAddr(addr, remote)
	h, p, err := net.SplitHostPort(a)
	if err != nil {
		return ""
	}
	if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 { // SplitHostPort takes "ssh://user@host" for one
		return ""
	}
	if isLoopback(h) {
		if rh, _, err := net.SplitHostPort(remote); overSSH || (err == nil && !isLoopback(rh)) {
			return ""
		}
		if _, own, err := net.SplitHostPort(m.ListenAddr()); err == nil && own == p {
			return ""
		}
	}
	return a
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// dialer opens ssh:// addresses with ssh and all others with next (nil: TCP).
func dialer(next func(context.Context, string) (net.Conn, error)) func(context.Context, string) (net.Conn, error) {
	return func(ctx context.Context, addr string) (net.Conn, error) {
		if sshconn.Is(addr) {
			return sshconn.Dial(ctx, addr)
		}
		if next != nil {
			return next(ctx, addr)
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

// dialFailed remembers why addr cannot be dialled and logs it once per reason.
func (m *Mesh) dialFailed(addr string, err error) {
	why := err.Error()
	if old, _ := m.reach.dialErrs.Swap(addr, why); old != why {
		m.log.Info("cannot dial", "addr", addr, "err", why)
	}
}

// DialErrors are the configured peers that cannot be dialled, with the reason.
func (m *Mesh) DialErrors() map[string]string {
	out := map[string]string{}
	for _, p := range m.cfg.Peers {
		if v, ok := m.reach.dialErrs.Load(p.Addr); ok && (p.Machine == "" || m.connTo(p.Machine) == nil) {
			out[p.Addr] = v.(string)
		}
	}
	return out
}

// pathChange is closed at the next pathFound. Unlike notify, which wakes one reader, it wakes every worker that waits
// for its machine to come back.
func (m *Mesh) pathChange() <-chan struct{} {
	m.reach.pathMu.Lock()
	defer m.reach.pathMu.Unlock()
	if m.reach.path == nil {
		m.reach.path = make(chan struct{})
	}
	return m.reach.path
}

func (m *Mesh) pathFound() {
	m.reach.pathMu.Lock()
	defer m.reach.pathMu.Unlock()
	if m.reach.path != nil {
		close(m.reach.path)
		m.reach.path = nil
	}
}

// noteLinks keeps the machines a peer has links to. What waits for one that is new there can go now.
func (m *Mesh) noteLinks(peer string, links []string) {
	old, _ := m.reach.links.Swap(peer, links)
	had, _ := old.([]string)
	for _, l := range links {
		if !slices.Contains(had, l) {
			m.pathFound()
			return
		}
	}
}

// tellLinks sends the peers our digest, which names our links, soon rather than at the next round: we have a link again
// to a machine they can reach through others only. Several links in a moment make one digest.
func (m *Mesh) tellLinks() {
	if m.reach.telling.Swap(true) {
		return
	}
	m.goRun(func() {
		time.Sleep(100 * time.Millisecond)
		m.reach.telling.Store(false)
		m.broadcastDigest()
	})
}

func pathOf(c *link.Conn) string {
	if sshconn.Is(c.Peer().Addr) {
		return "ssh"
	}
	return "direct"
}

// relayPath names the linked peer that has a link to a machine we have none to, in the order relayCandidates tries them.
// A guest may be one relay further away, behind its sponsor.
func (m *Mesh) relayPath(name string) string {
	if p := m.relayPeer(name); p != "" {
		return "relayed via " + p
	}
	if s := m.sponsorOf(name); s != "" && s != m.cfg.Machine && m.connTo(s) == nil {
		if p := m.relayPeer(s); p != "" {
			return "relayed via " + p + " and " + s
		}
	}
	return ""
}

func (m *Mesh) relayPeer(name string) string {
	peers := m.Peers()
	sort.Strings(peers)
	for _, p := range peers {
		if v, ok := m.reach.links.Load(p); ok && slices.Contains(v.([]string), name) {
			return p
		}
	}
	return ""
}

// Reach lists the machines a request can be sent to now: those we have a link to, and those a linked peer has one to.
func (m *Mesh) Reach() []string {
	out := m.Peers()
	for _, mi := range m.Machines() {
		if !mi.Self && !mi.Up && mi.Path != "" {
			out = append(out, mi.Name)
		}
	}
	return out
}

func (m *Mesh) outboundOnly(name string) bool {
	m.kmu.Lock()
	defer m.kmu.Unlock()
	k := m.known[name]
	return k != nil && k.noListen
}

// AddrOf is the address other machines dial name on ("" if unknown or none).
func (m *Mesh) AddrOf(name string) string {
	m.kmu.Lock()
	defer m.kmu.Unlock()
	if k := m.known[name]; k != nil {
		return k.addr
	}
	return ""
}

// reachLoop asks peers to dial us back, soon after the first link and then every ReachEvery.
func (m *Mesh) reachLoop(ctx context.Context) {
	every := m.cfg.ReachEvery
	if every <= 0 || m.cfg.NoListen || m.ln == nil {
		return
	}
	wait, failed := min(every, 2*time.Second), 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = every
		switch verdict := m.askReach(ctx); {
		case verdict > 0:
			failed = 0
			m.reach.verdict.Store(1)
			m.setOutbound(false)
		case verdict < 0:
			if failed++; failed < 2 { // one failure may be a passing one
				wait = min(every, 10*time.Second)
				continue
			}
			m.reach.verdict.Store(-1)
			m.setOutbound(true)
		case len(m.Peers()) == 0:
			wait = min(every, 2*time.Second)
		}
	}
}

// askReach is 1 when a peer dialled us, -1 when all that answered could not, 0 when nobody could tell.
func (m *Mesh) askReach(ctx context.Context) int {
	body, _ := json.Marshal(meshproto.ReachProbe{Addr: m.advertisedAddr()})
	peers := m.Peers()
	sort.Strings(peers)
	answers := 0
	for _, p := range peers {
		c := m.connTo(p)
		if c == nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 2*reachTimeout)
		kind, b, err := c.Call(cctx, meshproto.ClassRPC, meshproto.KindReachProbe, body)
		cancel()
		var r meshproto.ReachReply
		if err != nil || kind != meshproto.KindReply || json.Unmarshal(b, &r) != nil {
			continue // an older build, or busy
		}
		if r.OK {
			return 1
		}
		if answers++; answers == reachAsk {
			break
		}
	}
	if answers > 0 {
		return -1
	}
	return 0
}

// setOutbound switches between "dial me" and "I dial everyone", and tells the mesh.
func (m *Mesh) setOutbound(v bool) {
	if !m.reach.outbound.CompareAndSwap(!v, v) {
		return
	}
	if v {
		m.log.Warn("other machines cannot dial this one: it is outbound-only now, and dials them", "addr", m.advertisedAddr())
	} else {
		m.log.Info("other machines can dial this one again", "addr", m.advertisedAddr())
	}
	m.refute(m.selfIncarnation()) // a higher incarnation, so that the news beats what was said before; it gossips
	for _, n := range m.knownNames() {
		m.considerDial(n)
	}
}

// handleReachProbe dials the peer's advertised address. Only that machine's certificate counts as success, and only
// success or failure is reported, so a probe says nothing about any other address.
func (m *Mesh) handleReachProbe(peer string, c *link.Conn) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var q meshproto.ReachProbe
		if err := json.Unmarshal(body, &q); err != nil {
			return nil, coded("bad_request", "reach_probe: "+err.Error())
		}
		now := time.Now()
		if old, ok := m.reach.lastAsk.Swap(peer, now); ok && now.Sub(old.(time.Time)) < 500*time.Millisecond {
			return nil, coded("busy", "reach_probe: too many")
		}
		return reply(meshproto.ReachReply{OK: m.dialBack(ctx, peer, m.usableAddr(q.Addr, c.Peer().Addr))})
	}
}

func (m *Mesh) dialBack(ctx context.Context, peer, addr string) bool {
	if addr == "" || m.cfg.ClientTLS == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, reachTimeout)
	defer cancel()
	raw, err := m.linkOptions().Dialer(ctx, addr)
	if err != nil {
		return false
	}
	defer raw.Close()
	cfg := m.cfg.ClientTLS(peer).Clone()
	cfg.NextProtos = []string{meshproto.ALPN}
	return tls.Client(raw, cfg).HandshakeContext(ctx) == nil
}
