package mesh

import (
	"context"
	"encoding/json"
	"sort"
	"sync/atomic"

	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// Digest anti-entropy for the registry (PRD-07 P07-R2, PRD-05 P05-R9).
//
// The fast path is unchanged: a machine sends its full entity set when a link comes up and, coalesced,
// whenever its own entities change. What this file replaces is the blind slow path, where every
// machine re-sent its whole registry to every peer every RegistryEach whether or not anything had
// changed. Now the tick sends a regdigest: one short hash per machine the sender holds entities
// for. The receiver compares each with its own hash for that machine and asks (regpull) only for the
// machines that differ. The answer is what the normal path would have sent: the sender's own full
// frame for itself, or the newest relayed frame it holds for another machine.
//
// A lost registry frame is therefore repaired within one tick, at the cost of one small frame per
// peer when nothing is wrong.
//
// Liveness: machines we know only through a relay used to be marked unreachable when their relayed
// frames stopped (regrelay.go). A matching digest from a neighbour that holds them counts as a sign
// of life, but only while gossip does not say the machine is dead or has left.

const maxPullMachines = 64

type regSync struct {
	drop    atomic.Bool  // tests: lose every direct registry frame, as a flaky link would
	digests atomic.Int64 // regdigest frames received (tests)
	pulls   atomic.Int64 // regpull frames sent (tests)
	pulled  atomic.Int64 // regpull frames answered (tests)
}

// digestBody is what we tell a peer: our own digest, and the digest of every other machine we hold
// entities for.
func (m *Mesh) digestBody() []byte {
	d := m.cfg.Registry.Digests()
	d[m.cfg.Machine] = registry.DigestOf(m.ownEntities())
	b, _ := json.Marshal(meshproto.RegDigest{Machine: m.cfg.Machine, Digests: d})
	return b
}

func (m *Mesh) broadcastDigest() {
	if m.swim.frozen.Load() {
		return
	}
	body := m.digestBody()
	for _, c := range m.liveConns() {
		_ = c.Send(meshproto.ClassReg, meshproto.KindRegDigest, body)
	}
}

func (m *Mesh) liveConns() []*link.Conn {
	m.mu.RLock()
	defer m.mu.RUnlock()
	conns := make([]*link.Conn, 0, len(m.peers))
	for _, p := range m.peers {
		if p.conn != nil {
			conns = append(conns, p.conn)
		}
	}
	return conns
}

func (m *Mesh) handleRegDigest(peer string, c *link.Conn) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var d meshproto.RegDigest
		if err := json.Unmarshal(body, &d); err != nil {
			return nil, coded("bad_request", "regdigest: "+err.Error())
		}
		if d.Machine != peer {
			return nil, coded("forbidden", "regdigest for "+d.Machine+" from "+peer)
		}
		m.regsync.digests.Add(1)
		var want []string
		for mach, theirs := range d.Digests {
			if mach == m.cfg.Machine || m.IsRevoked(mach) || !m.knownMachine(mach) {
				continue
			}
			// A machine that is away has its replicas overlaid locally (unreachable, new UpdatedAt),
			// so its digest differs from the owner's for good and pulling would change nothing.
			if st := m.swimStateOf(mach); st == meshproto.MemberDead || st == meshproto.MemberSuspect || m.stateOf(mach) == meshproto.MemberLeft {
				continue
			}
			if m.cfg.Registry.DigestFor(mach) == theirs {
				m.noteAlive(mach)
				continue
			}
			if mach != peer && m.connTo(mach) != nil {
				continue // we are linked to it ourselves: its own frames are authoritative, not a neighbour's copy
			}
			want = append(want, mach)
		}
		if len(want) == 0 {
			return nil, nil
		}
		sort.Strings(want)
		if len(want) > maxPullMachines {
			want = want[:maxPullMachines]
		}
		pb, _ := json.Marshal(meshproto.RegPull{Machines: want})
		if err := c.Send(meshproto.ClassReg, meshproto.KindRegPull, pb); err == nil {
			m.regsync.pulls.Add(1)
		}
		return nil, nil
	}
}

// noteAlive counts a matching digest as a sign of life for a machine known only through relays.
func (m *Mesh) noteAlive(mach string) {
	if m.connTo(mach) != nil {
		return
	}
	if st := m.swimStateOf(mach); st == meshproto.MemberDead || st == meshproto.MemberSuspect {
		return
	}
	if m.stateOf(mach) == meshproto.MemberLeft {
		return
	}
	m.rr.mu.Lock()
	m.rr.init()
	if _, tracked := m.rr.at[mach]; tracked {
		m.rr.at[mach] = m.cfg.Now()
	}
	m.rr.mu.Unlock()
}

func (m *Mesh) handleRegPull(peer string, c *link.Conn) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var p meshproto.RegPull
		if err := json.Unmarshal(body, &p); err != nil {
			return nil, coded("bad_request", "regpull: "+err.Error())
		}
		if len(p.Machines) > maxPullMachines {
			p.Machines = p.Machines[:maxPullMachines]
		}
		m.regsync.pulled.Add(1)
		for _, mach := range p.Machines {
			switch {
			case mach == m.cfg.Machine:
				m.sendRegistry(c)
			case mach == peer || m.IsRevoked(mach):
			default:
				m.rr.mu.Lock()
				m.rr.init()
				r, ok := m.rr.last[mach]
				m.rr.mu.Unlock()
				if !ok {
					continue
				}
				if b, err := json.Marshal(meshproto.RelayedRegistry{Reg: r, Hops: 1}); err == nil {
					_ = c.Send(meshproto.ClassReg, meshproto.KindRegistryRelay, b)
				}
			}
		}
		return nil, nil
	}
}
