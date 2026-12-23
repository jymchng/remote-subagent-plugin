package mesh

import (
	"context"
	"encoding/json"
	"sort"

	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/spool"
)

// Relay through a third machine (PRD-06 P06-R11, PRD-08).
//
// When there is no live link to the machine that owns a destination, the origin sends the same
// Deliver frame to a linked peer. That peer forwards it to the owner, or to one more relay (nextHops), and
// returns the owner's answer, so the origin still gets an end-to-end acknowledgement and keeps
// the message in its spool until then (at-least-once; the owner's dedup, keyed by origin, makes
// it once). The line is never touched on the way; only the owner rewrites `from`.
//
// Trust (D15): every mesh member is trusted by the mesh CA. A relay could therefore name any
// origin machine. The checks that remain: the origin must be a machine the receiver knows, the
// sender entity must belong to that origin, the hop count is capped, and a message is never sent
// back to the machine it came from.

// maxRelayHops mirrors router.MaxHops (P08-R9).
const maxRelayHops = 8

// knownMachine reports whether name is a machine we have a link to, heard of by gossip, or
// own entities of.
func (m *Mesh) knownMachine(name string) bool {
	if name == m.cfg.Machine {
		return true
	}
	m.mu.RLock()
	_, ok := m.peers[name]
	m.mu.RUnlock()
	if ok {
		return true
	}
	m.kmu.Lock()
	_, ok = m.known[name]
	m.kmu.Unlock()
	if ok {
		return true
	}
	for _, e := range m.cfg.Registry.Snapshot().All() {
		if e.Machine == name {
			return true
		}
	}
	return false
}

// relay forwards d, received from peer, to the owner of d.To over our own link to it.
func (m *Mesh) relay(ctx context.Context, peer string, d deliverFrame) ([]byte, error) {
	owner := machineOf(d.To)
	if owner == peer || owner == "" { // never back to where it came from
		return reply(meshproto.DeliverReply{Result: ResultUnknownDestination, Detail: "not owned here"})
	}
	if d.Hops+1 > maxRelayHops {
		return reply(meshproto.DeliverReply{Result: ResultUnknownDestination, Detail: "hop limit"})
	}
	hops := m.nextHops(peer, owner, d.Origin)
	if len(hops) == 0 {
		return reply(meshproto.DeliverReply{Result: ResultUnreachable, Detail: "no link to " + owner})
	}
	d.Hops++
	if d.Origin == "" {
		d.Origin = peer
	}
	if m.isGuest(peer) && m.cfg.SignFrame != nil {
		sig, cert, err := m.cfg.SignFrame(d.SignedBytes())
		if err != nil {
			return nil, coded("internal", err.Error())
		}
		d.Sig, d.Cert = sig, cert // we answer for our guest
	}
	body, err := json.Marshal(d)
	if err != nil {
		return nil, coded("internal", err.Error())
	}
	cctx, cancel := context.WithTimeout(ctx, m.cfg.DeliverWait)
	defer cancel()
	for _, c := range hops {
		kind, rep, err := c.Call(cctx, meshproto.ClassMsg, meshproto.KindDeliver, body)
		var dr meshproto.DeliverReply
		if err != nil || kind == meshproto.KindError || json.Unmarshal(rep, &dr) != nil || dr.Result == ResultUnreachable {
			continue // the owner's dedup makes a second path harmless
		}
		return rep, nil
	}
	return reply(meshproto.DeliverReply{Result: ResultUnreachable, Detail: "relay to " + owner + " failed"})
}

// nextHops are the links on which a message from peer for owner goes on: our own link to the owner, else the owner's
// sponsor, else, when no relay has had the message before us, every other relay. A relay that got it from a relay
// passes it to the owner or its sponsor only, so it cannot go round in circles: there are at most three relays
// (machine, relay, relay, sponsor, guest).
func (m *Mesh) nextHops(peer, owner, origin string) []*link.Conn {
	if c := m.connTo(owner); c != nil {
		return []*link.Conn{c}
	}
	sponsor := firstOf(m.sponsorOf(owner), m.HostSponsor(owner))
	if sponsor == m.cfg.Machine { // nobody else has a link to our guest
		return nil
	}
	first := origin == "" || origin == peer
	var out []*link.Conn
	for _, c := range m.relayCandidates(owner) {
		if n := c.Peer().Machine; n != peer && n != origin && (first || n == sponsor) {
			out = append(out, c)
		}
	}
	return out
}

// relayCandidates are the live links through which an undeliverable machine might be reached,
// in a stable order. Our guests are not among them: their hosts may be anybody's, and they carry nothing for others.
func (m *Mesh) relayCandidates(not string) []*link.Conn {
	var names []string
	for _, n := range m.Peers() {
		if n != not && !m.isGuest(n) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if s := firstOf(m.sponsorOf(not), m.HostSponsor(not)); s != "" { // a guest is reached through its sponsor only
		sort.SliceStable(names, func(i, j int) bool { return names[i] == s && names[j] != s })
	}
	var out []*link.Conn
	for _, n := range names {
		if c := m.connTo(n); c != nil {
			out = append(out, c)
		}
	}
	return out
}

func firstOf(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// relayPending delivers msgs (all for `machine`, oldest first) through another machine. It
// stops at the first message nobody could take, which keeps the order, and reports whether any
// message was finished.
func (m *Mesh) relayPending(ctx context.Context, machine string, msgs []spool.Message) bool {
	cands := m.relayCandidates(machine)
	if len(cands) == 0 {
		return false
	}
	progressed := false
	for _, msg := range msgs {
		done := false
		for _, c := range cands {
			if ctx.Err() != nil {
				return progressed
			}
			if m.deliverOne(ctx, c, msg) {
				done = true
				break
			}
		}
		if !done {
			break
		}
		progressed = true
	}
	return progressed
}
