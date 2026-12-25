package mesh

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/wheel"
)

// Registry replication through a relay (PRD-07 P07-R2, W3).
//
// A machine announces its own entities to the machines it is linked to. A machine that is not linked
// to X would never learn X's entities, so `Send` could not even name a destination there. To fix
// that, every machine that receives X's frame directly passes it on to its other peers as a
// registry_relay frame, and they pass it on again.
//
// Rules:
//   - A relayed frame is applied only if it is strictly newer, by (Epoch, Seq), than the newest
//     frame we hold for that machine, so a copy that comes round a second time (or arrives late
//     by a longer path) is dropped. This is also what stops loops: a frame is forwarded only when it
//     was applied, and never back to the peer it came from or to the machine it describes.
//   - Only for a machine we know (a link, gossip or its entities), never for ourselves, never for a
//     revoked machine, and never when we have a live link to it: that link is authoritative.
//   - Hop limit maxRelayHops.
//   - Trust (D15): any mesh member is trusted by the CA, so a relay could lie about another machine's
//     entities. The mesh has no per-machine signing of registry frames; it is a known limit.
//   - Liveness: a machine we hear about only through relays is marked unreachable when its frames
//     stop (3 heartbeats), the way a dropped link marks a direct peer.

type relayedRegistries struct {
	mu      sync.Mutex
	seen    map[string]regVersion         // newest (epoch, seq) per machine, direct or relayed
	last    map[string]meshproto.Registry // newest frame per machine, resent to a peer that links up
	applied int                           // relayed frames applied (tests)
	at      map[string]time.Time          // when a RELAYED frame for the machine last arrived
}

type regVersion struct {
	epoch int64
	seq   uint64
}

func (v regVersion) newerThan(o regVersion) bool {
	if v.epoch != o.epoch {
		return v.epoch > o.epoch
	}
	return v.seq > o.seq
}

func (rr *relayedRegistries) init() {
	if rr.seen == nil {
		rr.seen = map[string]regVersion{}
		rr.last = map[string]meshproto.Registry{}
		rr.at = map[string]time.Time{}
	}
}

// regPayload is the byte string a registry frame's signature covers: the frame with Sig and Cert
// empty. Struct field order makes the encoding deterministic across machines.
func regPayload(r meshproto.Registry) []byte {
	r.Sig, r.Cert = nil, nil
	b, _ := json.Marshal(r)
	return b
}

// signRegistry makes r verifiable by machines that receive it through a relay.
func (m *Mesh) signRegistry(r *meshproto.Registry) {
	if m.cfg.SignFrame == nil {
		return
	}
	sig, cert, err := m.cfg.SignFrame(regPayload(*r))
	if err != nil {
		m.log.Warn("cannot sign registry frame", "err", err)
		return
	}
	r.Sig, r.Cert = sig, cert
}

// noteDirectRegistry records a frame that came straight from its owner, applies it (apply runs
// under the same lock that claims the version, so two frames cannot apply out of order) and passes
// it on. It reports false, doing nothing, for a frame older than one already applied.
func (m *Mesh) noteDirectRegistry(peer string, r meshproto.Registry, apply func()) bool {
	if m.isGuest(peer) {
		m.signRegistry(&r) // the copy kept for the others carries our signature: the guest's means nothing to them
	}
	v := regVersion{r.Epoch, r.Seq}
	m.rr.mu.Lock()
	m.rr.init()
	if cur, ok := m.rr.seen[peer]; ok && !v.newerThan(cur) {
		m.rr.mu.Unlock()
		return false
	}
	m.rr.seen[peer] = v
	m.rr.last[peer] = r
	delete(m.rr.at, peer)
	apply()
	m.rr.mu.Unlock()
	m.forwardRegistry(r, 0, peer, "")
	return true
}

// forwardRegistry sends r on to every live peer except `except` (where it came from) and the
// machine it describes.
func (m *Mesh) forwardRegistry(r meshproto.Registry, hops int, except, _ string) {
	if hops >= maxRelayHops {
		return
	}
	body, err := json.Marshal(meshproto.RelayedRegistry{Reg: r, Hops: hops + 1})
	if err != nil {
		return
	}
	m.mu.RLock()
	conns := make([]*link.Conn, 0, len(m.peers))
	for name, p := range m.peers {
		if p.conn != nil && name != except && name != r.Machine {
			conns = append(conns, p.conn)
		}
	}
	m.mu.RUnlock()
	for _, c := range conns {
		_ = c.Send(meshproto.ClassReg, meshproto.KindRegistryRelay, body)
	}
}

func (m *Mesh) handleRelayedRegistry(peer string) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var rf meshproto.RelayedRegistry
		if err := json.Unmarshal(body, &rf); err != nil {
			return nil, coded("bad_request", "registry_relay: "+err.Error())
		}
		r := rf.Reg
		if r.Machine == "" || r.Machine == m.cfg.Machine || r.Machine == peer || rf.Hops > maxRelayHops {
			return nil, nil // about us, about the sender (it speaks for itself on its own frame), or too far
		}
		if m.IsRevoked(r.Machine) || !m.knownMachine(r.Machine) || m.connTo(r.Machine) != nil {
			return nil, nil
		}
		// A machine that said goodbye, or was declared dead, is not brought back to life by a frame
		// that was still in flight through a relay: its sessions stay unreachable until it announces
		// itself again (D14).
		if m.stateOf(r.Machine) == meshproto.MemberLeft || m.swimStateOf(r.Machine) == meshproto.MemberDead {
			return nil, nil
		}
		// A relay is not trusted to tell the truth about another machine (D15 trusts members, but a
		// member can still lie or be lied to): the origin's own signature must verify, with a
		// certificate that is the origin's, chains to the mesh CA and is not revoked.
		if m.cfg.VerifyFrame == nil {
			m.log.Warn("relayed registry refused: no frame verifier configured", "machine", r.Machine, "via", peer)
			return nil, nil
		}
		if err := m.verifyOrigin(r.Machine, regPayload(r), r.Sig, r.Cert); err != nil {
			m.log.Warn("relayed registry refused", "machine", r.Machine, "via", peer, "err", err)
			return nil, nil
		}
		v := regVersion{r.Epoch, r.Seq}
		m.rr.mu.Lock()
		m.rr.init()
		if cur, ok := m.rr.seen[r.Machine]; ok && !v.newerThan(cur) {
			m.rr.mu.Unlock()
			return nil, nil // already have it (or something newer): this is also the loop stop
		}
		m.rr.seen[r.Machine] = v
		m.rr.last[r.Machine] = r
		m.rr.at[r.Machine] = m.cfg.Now()
		m.rr.applied++
		m.rr.mu.Unlock()

		ents := make([]entity.Entity, len(r.Entities))
		copy(ents, r.Entities)
		for i := range ents {
			ents[i].Machine = r.Machine
			if ents[i].Status == entity.StatusUnreachable {
				ents[i].Status = entity.StatusIdle
			}
		}
		if c := m.cfg.Registry.ReplaceMachineInc(r.Machine, r.Inc, ents); len(c) > 0 {
			m.log.Warn("alias conflict in relayed registry", "machine", r.Machine, "entities", c)
		}
		m.wake()
		m.forwardRegistry(r, rf.Hops, peer, "")
		return nil, nil
	}
}

// sendRelayedCache gives a peer that just linked up the newest frame we hold for every other machine.
func (m *Mesh) sendRelayedCache(c *link.Conn) {
	peer := c.Peer().Machine
	m.rr.mu.Lock()
	frames := make([]meshproto.Registry, 0, len(m.rr.last))
	for name, r := range m.rr.last {
		if name != peer {
			frames = append(frames, r)
		}
	}
	m.rr.mu.Unlock()
	for _, r := range frames {
		if body, err := json.Marshal(meshproto.RelayedRegistry{Reg: r, Hops: 1}); err == nil {
			_ = c.Send(meshproto.ClassReg, meshproto.KindRegistryRelay, body)
		}
	}
}

// watchRelayedRegistries marks machines we know only through relays unreachable once their frames
// stop, and prunes tombstones.
func (m *Mesh) watchRelayedRegistries(ctx context.Context) {
	every := m.cfg.RegistryEach
	t := wheel.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			now := m.cfg.Now()
			var stale []string
			m.rr.mu.Lock()
			for name, at := range m.rr.at {
				if now.Sub(at) > 3*every+time.Second {
					stale = append(stale, name)
					delete(m.rr.at, name)
				}
			}
			m.rr.mu.Unlock()
			for _, name := range stale {
				if m.connTo(name) == nil {
					m.cfg.Registry.MarkMachine(name, entity.StatusUnreachable)
				}
			}
			m.cfg.Registry.PruneTombstones()
		}
	}
}

func (rr *relayedRegistries) appliedCount() int {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	return rr.applied
}
