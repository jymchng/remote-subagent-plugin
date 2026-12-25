package mesh

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// SSH guests (PRD-35, D32). A guest runs sessions on a machine that is not a member of the mesh. It has one link, to
// its sponsor, the member that started it over SSH, made with a certificate the sponsor pinned. To everyone else it
// looks like an outbound-only machine that is reached through the sponsor.
//
// The guest's host may be anybody's machine, so the sponsor gives it less than a member gets (handleGuest): it
// speaks only for itself and its own sessions, nothing it says about other machines is taken, and it cannot ask for
// spawns, stops, relays, joins or certificates. What it does say reaches the others under the sponsor's signature:
// its own certificate means nothing to them (verifyOrigin).

type guestState struct {
	mu    sync.Mutex
	mine  map[string]context.CancelFunc // guests this machine sponsors
	hosts sync.Map                      // member -> []string: the hosts it said it can start guests on
}

// ErrMember is returned by AddGuest for the name of a member.
var ErrMember = errors.New("mesh: a member of the mesh has this name")

func (m *Mesh) isGuest(name string) bool {
	m.guests.mu.Lock()
	defer m.guests.mu.Unlock()
	_, ok := m.guests.mine[name]
	return ok
}

// AddGuest links to the guest called name and keeps the link up until RemoveGuest. dial opens the connection (over
// SSH); cfg pins the guest's certificate.
func (m *Mesh) AddGuest(name string, cfg *tls.Config, dial func(context.Context) (net.Conn, error)) error {
	if name == m.cfg.Machine || m.memberName(name) {
		return fmt.Errorf("%w: %s", ErrMember, name)
	}
	m.kmu.Lock()
	parent := m.ctx
	m.kmu.Unlock()
	if parent == nil {
		return errors.New("mesh: not started")
	}
	ctx, cancel := context.WithCancel(parent)
	m.guests.mu.Lock()
	if m.guests.mine == nil {
		m.guests.mine = map[string]context.CancelFunc{}
	}
	if old := m.guests.mine[name]; old != nil {
		old()
	}
	m.guests.mine[name] = cancel
	m.guests.mu.Unlock()
	o := m.linkOptions()
	o.HandshakeTimeout = 45 * time.Second // ssh connects within it, and may have to start the guest
	o.Dialer = func(ctx context.Context, _ string) (net.Conn, error) { return dial(ctx) }
	m.goRun(func() {
		link.Maintain(ctx, "guest "+name, cfg, o,
			func(c *link.Conn) { m.reach.dialErrs.Delete("guest " + name); m.linkUpAs(ctx, c, false, true) },
			func(err error) { m.log.Debug("guest link down", "guest", name, "err", err) })
	})
	return nil
}

// RemoveGuest drops the link to a guest and tells the mesh that it has gone.
func (m *Mesh) RemoveGuest(name string) {
	m.guests.mu.Lock()
	cancel := m.guests.mine[name]
	delete(m.guests.mine, name)
	m.guests.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	if c := m.connTo(name); c != nil {
		c.Close()
		<-c.Done()
	}
	if m.sponsorOf(name) == m.cfg.Machine { // else another member has taken it over: it lives on
		_, inc := m.memberState(name)
		m.swimMerge(name, meshproto.MemberLeft, inc)
	}
	m.broadcastGossip()
}

// WaitLinked waits until there is a link to name.
func (m *Mesh) WaitLinked(ctx context.Context, name string) error {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		if m.connTo(name) != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			if why, ok := m.reach.dialErrs.Load("guest " + name); ok {
				return errors.New(why.(string))
			}
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Renew raises this machine's incarnation, so that what it says from now on beats everything said about it before.
func (m *Mesh) Renew() { m.refute(m.selfIncarnation()) }

// AnnounceHosts passes a changed Config.Hosts on.
func (m *Mesh) AnnounceHosts() { m.broadcastGossip() }

func (m *Mesh) sponsorOf(name string) string {
	m.kmu.Lock()
	defer m.kmu.Unlock()
	if k := m.known[name]; k != nil {
		return k.sponsor
	}
	return ""
}

// SponsorOf names the member that speaks for name, "" when name is a member itself or not known.
func (m *Mesh) SponsorOf(name string) string { return m.sponsorOf(name) }

// IsMember reports whether name is a member of the mesh that has not left.
func (m *Mesh) IsMember(name string) bool { return name == m.cfg.Machine || m.memberName(name) }

// Linked reports whether there is a link to name.
func (m *Mesh) Linked(name string) bool { return m.connTo(name) != nil }

// memberName reports whether name belongs to a member that has not left.
func (m *Mesh) memberName(name string) bool {
	m.kmu.Lock()
	defer m.kmu.Unlock()
	k := m.known[name]
	return k != nil && k.sponsor == "" && k.state != meshproto.MemberLeft && k.state != meshproto.MemberDead
}

// noteHosts records the hosts member can start guests on and reports whether they changed.
func (m *Mesh) noteHosts(member string, hosts []string) bool {
	old, _ := m.guests.hosts.Swap(member, hosts)
	was, _ := old.([]string)
	return !slices.Equal(was, hosts)
}

// hostMembers are the members whose hosts can be used now: the linked ones, then those behind another machine.
func (m *Mesh) hostMembers() []string {
	out := m.sortedPeers()
	var far []string
	m.guests.hosts.Range(func(k, _ any) bool {
		if n := k.(string); m.connTo(n) == nil && m.memberName(n) && m.relayPeer(n) != "" {
			far = append(far, n)
		}
		return true
	})
	slices.Sort(far)
	return append(out, far...)
}

// HostSponsor names a member that can start a guest on host ("" if none).
func (m *Mesh) HostSponsor(host string) string {
	for _, p := range m.hostMembers() {
		if v, ok := m.guests.hosts.Load(p); ok && slices.Contains(v.([]string), host) {
			return p
		}
	}
	return ""
}

// HostsOf lists the hosts members can start guests on, with the member.
func (m *Mesh) HostsOf() map[string]string {
	out := map[string]string{}
	for _, p := range m.hostMembers() {
		if v, ok := m.guests.hosts.Load(p); ok {
			for _, h := range v.([]string) {
				if out[h] == "" {
					out[h] = p
				}
			}
		}
	}
	return out
}

func (m *Mesh) sortedPeers() []string {
	p := m.Peers()
	slices.Sort(p)
	return p
}

func (m *Mesh) ownHost(name string) bool {
	return m.cfg.EnsureGuest != nil && m.cfg.Hosts != nil && slices.Contains(m.cfg.Hosts(), name)
}

// verifyOrigin checks the signature of something that machine is said to have said: its own, or for a guest its
// sponsor's.
func (m *Mesh) verifyOrigin(machine string, payload, sig, cert []byte) error {
	if s := m.sponsorOf(machine); s != "" {
		if m.IsRevoked(s) {
			return fmt.Errorf("its sponsor %s is revoked", s)
		}
		return m.cfg.VerifyFrame(s, payload, sig, cert)
	}
	return m.cfg.VerifyFrame(machine, payload, sig, cert)
}

// handleGuest registers what a guest may say and ask.
func (m *Mesh) handleGuest(peer string, c *link.Conn) {
	gossip := m.handleGuestGossip(peer)
	c.Handle(meshproto.KindGossip, gossip)
	c.Handle(meshproto.KindSync, func(ctx context.Context, body []byte) ([]byte, error) {
		if _, err := gossip(ctx, body); err != nil {
			return nil, err
		}
		return m.gossipBody(), nil
	})
	c.Handle(meshproto.KindProbe, m.handleProbe(peer))
	c.Handle(meshproto.KindProbeReq, m.handleProbeReq(peer)) // is a member alive: the guest can ask nobody else
	registry := m.handleRegistry(peer)
	c.Handle(meshproto.KindRegistry, func(ctx context.Context, body []byte) ([]byte, error) {
		var r meshproto.Registry
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, coded("bad_request", "registry: "+err.Error())
		}
		for _, e := range r.Entities {
			if machineOf(e.ID) != peer {
				return nil, coded("forbidden", "a guest announces only its own sessions")
			}
		}
		return registry(ctx, body)
	})
	digest := m.handleRegDigest(peer, c)
	c.Handle(meshproto.KindRegDigest, func(ctx context.Context, body []byte) ([]byte, error) {
		var d meshproto.RegDigest
		if err := json.Unmarshal(body, &d); err != nil {
			return nil, coded("bad_request", "regdigest: "+err.Error())
		}
		own := meshproto.RegDigest{Machine: d.Machine, Digests: map[string]string{}}
		if v, ok := d.Digests[peer]; ok {
			own.Digests[peer] = v
		}
		b, _ := json.Marshal(own)
		return digest(ctx, b)
	})
	c.Handle(meshproto.KindRegPull, m.handleRegPull(peer, c))
	deliver := m.handleDeliver(peer)
	c.Handle(meshproto.KindDeliver, func(ctx context.Context, body []byte) ([]byte, error) {
		var d struct {
			Origin string `json:"origin"`
		}
		if json.Unmarshal(body, &d) != nil || (d.Origin != "" && d.Origin != peer) {
			return nil, coded("forbidden", "a guest sends only its own messages")
		}
		return deliver(ctx, body)
	})
	if offerBatch {
		c.Handle(meshproto.KindDeliverBatch, m.handleDeliverBatch(peer))
	}
	if m.offersBin() {
		c.Handle(meshproto.KindDeliverBin, m.handleDeliverBin(peer))
	}
	c.Handle(meshproto.KindAliasReserve, m.handleGuestAlias(peer))
	c.Handle(KindSeen, m.handleSeen())
}

// handleGuestGossip takes a guest's word about itself, and leaves the rest of its table unread.
func (m *Mesh) handleGuestGossip(peer string) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var g meshproto.Gossip
		if err := json.Unmarshal(body, &g); err != nil {
			return nil, coded("bad_request", "gossip: "+err.Error())
		}
		if g.Self.Name != peer {
			return nil, coded("forbidden", "gossip for "+g.Self.Name+" from "+peer)
		}
		if len(g.Inv) > 0 {
			m.kmu.Lock()
			m.invs[peer] = PeerInv{JSON: append([]byte(nil), g.Inv...), At: m.cfg.Now()}
			m.kmu.Unlock()
		}
		changed := m.learnMember(meshproto.Member{Name: peer, State: g.Self.State, ReachInc: g.Self.ReachInc, NoListen: true, Sponsor: m.cfg.Machine}, true)
		if m.swimMerge(peer, g.Self.State, g.Self.Inc) || changed {
			m.broadcastGossip()
		}
		return nil, nil
	}
}

// handleGuestAlias answers for the whole mesh: the guest can ask nobody else.
func (m *Mesh) handleGuestAlias(peer string) link.Handler {
	own := m.handleAliasReserve(peer)
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var q meshproto.AliasReserve
		if err := json.Unmarshal(body, &q); err != nil || machineOf(q.ID) != peer {
			return nil, coded("bad_request", "alias_reserve: not a session of "+peer)
		}
		rep, err := own(ctx, body)
		if err != nil {
			return nil, err
		}
		if q.Cancel {
			m.ReleaseAliasGrants(q.Alias, q.ID)
			return rep, nil
		}
		var r meshproto.AliasReserveReply
		if json.Unmarshal(rep, &r) != nil || !r.Granted {
			return rep, nil
		}
		if _, _, err := m.ReserveAliasQuorum(ctx, q.Alias, q.ID); err != nil {
			m.cancelAliasBy(peer, q)
			return reply(meshproto.AliasReserveReply{})
		}
		return rep, nil
	}
}
