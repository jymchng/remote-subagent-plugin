package mesh

import (
	"context"
	"encoding/json"
	"net"
	"sort"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// Membership by gossip (PRD-05, W3 subset). A joiner knows only its seed. Every link up and every
// newly learned member triggers a gossip frame, so within a round trip or two each machine knows
// every other machine's address and dials it. The link layer already detects dead peers (ping,
// DeadTimeout), so W3 does not add SWIM probes; see prds/WAVE3.md.
//
// To avoid two machines dialling each other forever, only the machine with the smaller name
// dials a learned member; the other waits for the inbound link (P06-R1 tie-break stays as
// the safety net).

type member struct {
	addr    string
	state   string
	dialing bool
	// noListen: nobody can dial it (addr is then ""). inc is its ReachInc.
	noListen bool
	inc      uint64
	sponsor  string // of an SSH guest: the member that speaks for it (guest.go)
}

// advertisedAddr is the address we tell others to use: Config.Advertise, else the listener's.
func (m *Mesh) advertisedAddr() string {
	if m.cfg.Advertise != "" {
		return m.cfg.Advertise
	}
	return m.ListenAddr()
}

// completeAddr fills an unspecified host ("", 0.0.0.0, ::) with the host the link came from.
func completeAddr(addr, remote string) string {
	if addr == "" {
		return ""
	}
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(h); h == "" || (ip != nil && ip.IsUnspecified()) {
		rh, _, err := net.SplitHostPort(remote)
		if err != nil {
			return ""
		}
		h = rh
	}
	return net.JoinHostPort(h, p)
}

func (m *Mesh) gossipBody() []byte {
	g := meshproto.Gossip{Self: m.selfMember(meshproto.MemberAlive)}
	if m.cfg.Local.Inventory != nil {
		if _, j := m.cfg.Local.Inventory(); len(j) > 0 {
			g.Inv = j
		}
	}
	if m.cfg.Revocations != nil {
		if raw := m.cfg.Revocations(); len(raw) > 0 {
			g.Revoked = raw
		}
	}
	linked := map[string]bool{}
	for _, n := range m.Peers() {
		linked[n] = true
	}
	m.kmu.Lock()
	for n, k := range m.known {
		if k.addr != "" || k.noListen {
			st, inc := m.swimViewLocked(n, k.state)
			mb := meshproto.Member{Name: n, Addr: k.addr, State: st, Inc: inc, NoListen: k.noListen, ReachInc: k.inc, Sponsor: k.sponsor}
			if h, ok := m.guests.hosts.Load(n); ok && linked[n] { // only what it told us itself
				hosts := append([]string{}, h.([]string)...)
				mb.Hosts = &hosts
			}
			g.Members = append(g.Members, mb)
		}
	}
	m.kmu.Unlock()
	if m.cfg.Hosts != nil {
		g.Hosts = m.cfg.Hosts()
	}
	sort.Slice(g.Members, func(i, j int) bool { return g.Members[i].Name < g.Members[j].Name })
	b, _ := json.Marshal(g)
	return b
}

func (m *Mesh) sendGossip(c *link.Conn) {
	if err := c.Send(meshproto.ClassCtrl, meshproto.KindGossip, m.gossipBody()); err != nil {
		m.log.Debug("gossip send failed", "peer", c.Peer().Machine, "err", err)
	}
}

func (m *Mesh) broadcastGossip() {
	body := m.gossipBody()
	m.mu.RLock()
	conns := make([]*link.Conn, 0, len(m.peers))
	for _, p := range m.peers {
		if p.conn != nil {
			conns = append(conns, p.conn)
		}
	}
	m.mu.RUnlock()
	for _, c := range conns {
		_ = c.Send(meshproto.ClassCtrl, meshproto.KindGossip, body)
	}
}

func (m *Mesh) handleGossip(peer string, c *link.Conn) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var g meshproto.Gossip
		if err := json.Unmarshal(body, &g); err != nil {
			return nil, coded("bad_request", "gossip: "+err.Error())
		}
		if g.Self.Name != peer { // the link proves who the sender is
			return nil, coded("forbidden", "gossip for "+g.Self.Name+" from "+peer)
		}
		if len(g.Inv) > 0 {
			m.kmu.Lock()
			m.invs[peer] = PeerInv{JSON: append([]byte(nil), g.Inv...), At: m.cfg.Now()}
			m.kmu.Unlock()
		}
		hostsChanged := m.noteHosts(peer, g.Hosts)
		revChanged := m.acceptRevoked(g.Revoked)
		addr := m.usableAddr(g.Self.Addr, c.Peer().Addr)
		cannotDial := g.Self.NoListen || (g.Self.Addr != "" && addr == "")
		changed := m.learnMember(meshproto.Member{Name: peer, Addr: addr, State: g.Self.State, ReachInc: g.Self.ReachInc, NoListen: cannotDial}, true)
		changed = m.swimMerge(peer, g.Self.State, g.Self.Inc) || changed
		changed = changed || revChanged || hostsChanged
		for _, mb := range g.Members {
			if mb.Name == peer {
				continue // the sender speaks for itself only through Self
			}
			if mb.Hosts != nil && mb.Name != m.cfg.Machine && m.connTo(mb.Name) == nil {
				m.noteHosts(mb.Name, *mb.Hosts)
			}
			state := mb.State
			if mb.State == "" || mb.State == meshproto.MemberAlive || mb.State == meshproto.MemberSuspect {
				mb.State = meshproto.MemberAlive
				if mb.Addr = m.usableAddr(mb.Addr, ""); m.learnMember(mb, false) {
					changed = true
				}
			}
			if m.swimMerge(mb.Name, state, mb.Inc) {
				changed = true
			}
		}
		if changed {
			m.broadcastGossip()
		}
		return nil, nil
	}
}

// learn is learnMember for a machine that listens on addr.
func (m *Mesh) learn(name, addr, state string, firstHand bool) bool {
	return m.learnMember(meshproto.Member{Name: name, Addr: addr, State: state}, firstHand)
}

// learnMember records what we were told about a machine and starts dialling it when that is our job.
// first-hand information (from the member itself) beats hearsay. It reports whether anything
// we gossip changed.
func (m *Mesh) learnMember(mb meshproto.Member, firstHand bool) bool {
	name, addr, state := mb.Name, mb.Addr, mb.State
	if mb.NoListen {
		addr = ""
	}
	if name == "" || name == m.cfg.Machine || (addr == "" && !mb.NoListen) || m.IsRevoked(name) {
		return false
	}
	if state == "" {
		state = meshproto.MemberAlive
	}
	m.kmu.Lock()
	k := m.known[name]
	fresh := k == nil
	if fresh {
		k = &member{}
		m.known[name] = k
	}
	old := *k
	if !firstHand && !fresh && mb.Sponsor != "" && k.sponsor == "" && k.state != meshproto.MemberLeft && k.state != meshproto.MemberDead {
		m.kmu.Unlock()
		return false // nobody turns a member into somebody's guest
	}
	// Hearsay never rewrites an address we already have, except that a machine which started or stopped being
	// reachable, or a guest that changed sponsor, raised its incarnation to say so.
	if fresh || firstHand || ((mb.NoListen != k.noListen || mb.Sponsor != k.sponsor) && mb.ReachInc > k.inc) {
		k.addr, k.noListen, k.inc, k.sponsor = addr, mb.NoListen, mb.ReachInc, mb.Sponsor
	}
	if firstHand || k.state == "" {
		k.state = state
	}
	changed := fresh || k.addr != old.addr || k.noListen != old.noListen || k.sponsor != old.sponsor || k.state != old.state
	newlyOutbound := firstHand && k.noListen && !old.noListen
	m.kmu.Unlock()
	if newlyOutbound { // the link came up before we knew: the others must hear that the way to it is through us
		m.tellLinks()
	}
	if state == meshproto.MemberAlive {
		m.considerDial(name)
	}
	return changed
}

// wantDial reports whether dialling k is our job; m.kmu must be held. Of two machines that listen the one with the
// smaller name dials. A machine nobody can dial dials everyone.
func (m *Mesh) wantDial(name string, k *member) bool {
	return k.addr != "" && (m.cfg.Machine < name || m.OutboundOnly()) &&
		m.cfg.ClientTLS != nil && !m.cfg.NoGossipDial && m.ctx != nil && !m.staticAddr[k.addr]
}

// considerDial starts the dial loop for a member unless it runs already, is not our job, or is not needed yet.
func (m *Mesh) considerDial(name string) {
	linked := m.connTo(name) != nil
	m.kmu.Lock()
	k := m.known[name]
	if k == nil || k.dialing || !m.wantDial(name, k) || (linked && !m.OutboundOnly()) {
		m.kmu.Unlock()
		return
	}
	k.dialing = true
	ctx := m.ctx
	m.kmu.Unlock()
	o := m.linkOptions()
	o.Resolve = func() (string, bool) { // the address may change, and so may whose job it is
		up := m.connTo(name) != nil
		m.kmu.Lock()
		defer m.kmu.Unlock()
		k := m.known[name]
		if k == nil {
			return "", false
		}
		if !m.wantDial(name, k) {
			k.dialing = false
			return "", false
		}
		if up {
			return "", true
		}
		return k.addr, true
	}
	m.goRun(func() {
		link.Maintain(ctx, "", m.cfg.ClientTLS(name), o,
			func(c *link.Conn) { m.reach.dialErrs.Delete(m.AddrOf(name)); m.linkUp(ctx, c, false) },
			func(err error) { m.log.Debug("link down", "peer", name, "err", err) })
	})
}

// knownNames lists machines learned through gossip.
func (m *Mesh) knownNames() []string {
	m.kmu.Lock()
	defer m.kmu.Unlock()
	out := make([]string, 0, len(m.known))
	for n := range m.known {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Leave announces a graceful departure. The daemon calls it BEFORE cancelling its context, which
// would otherwise drop the links first; Close calls it too and the second call does nothing.
func (m *Mesh) Leave() { m.announceLeave() }

// leaveBody is the goodbye frame. It carries our incarnation: a receiver that already holds a
// higher one for us (from a refutation, or a restart) would otherwise ignore a "left" at incarnation
// 0 and later declare us dead instead (SWIM merge, PRD-05 P05-R4).
func (m *Mesh) leaveBody() []byte {
	b, _ := json.Marshal(meshproto.Gossip{Self: m.selfMember(meshproto.MemberLeft)})
	return b
}

// announceLeave tells every linked peer that this machine is going away on purpose (PRD-05
// P05-R5), so they show "left" rather than a failure and do not redial. Its sessions stay in the
// registry as unreachable (D14).
func (m *Mesh) announceLeave() {
	if !m.left.CompareAndSwap(false, true) {
		return
	}
	b := m.leaveBody()
	m.mu.RLock()
	conns := make([]*link.Conn, 0, len(m.peers))
	for _, p := range m.peers {
		if p.conn != nil {
			conns = append(conns, p.conn)
		}
	}
	m.mu.RUnlock()
	for _, c := range conns {
		_ = c.Send(meshproto.ClassCtrl, meshproto.KindGossip, b)
	}
	if len(conns) > 0 {
		time.Sleep(150 * time.Millisecond) // let the writer flush before the links close
	}
}

// stateOf is what we last heard from the machine itself: alive, left, or "" if never.
func (m *Mesh) stateOf(name string) string {
	m.kmu.Lock()
	defer m.kmu.Unlock()
	if k := m.known[name]; k != nil {
		return k.state
	}
	return ""
}

// PeerInv is the last inventory record a machine gossiped about itself and when it arrived.
type PeerInv struct {
	JSON []byte
	At   time.Time
}

// PeerInventory returns the inventory a machine last gossiped (PRD-15). ok is false when none
// has arrived yet; the caller decides what is too old (rpc.StaleAfter).
func (m *Mesh) PeerInventory(name string) (PeerInv, bool) {
	m.kmu.Lock()
	defer m.kmu.Unlock()
	v, ok := m.invs[name]
	return v, ok
}
