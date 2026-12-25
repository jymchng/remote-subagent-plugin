package mesh

import (
	"context"
	"encoding/json"
	"sort"
	"sync/atomic"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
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
// machines that differ. The answer is the sender's own frame for itself, or the newest relayed frame
// it holds for another machine.
//
// The pull names the bucket hashes of the frame the asker already holds (registry/digest.go), and the
// answer then carries only the buckets that differ. A frame is signed as a whole, so the asker puts
// the parts together with its older copy and checks the owner's signature on the result; if that
// fails for any reason it asks again for the complete frame.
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
	parts   atomic.Int64 // partial frames completed and applied (tests)
	partEnt atomic.Int64 // entities those partial frames carried (tests)
	full    atomic.Int64 // partial frames that did not verify, so the complete one was asked for (tests)
}

// digestBody is what we tell a peer: our own digest, and the digest of every other machine we hold
// entities for.
func (m *Mesh) digestBody() []byte {
	d := m.cfg.Registry.Digests()
	if !m.ready() { // our own set is incomplete: say nothing about it
		delete(d, m.cfg.Machine)
	} else if d[m.cfg.Machine] == "" {
		d[m.cfg.Machine] = m.cfg.Registry.DigestFor(m.cfg.Machine) // we have no sessions, which the others must hear too
	}
	b, _ := json.Marshal(meshproto.RegDigest{Machine: m.cfg.Machine, Digests: d, Links: m.Peers()})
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
		m.noteLinks(peer, d.Links)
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
		pb, _ := json.Marshal(meshproto.RegPull{Machines: want, Have: m.haveBuckets(want)})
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
				if m.swim.frozen.Load() || !m.ready() {
					continue
				}
				if r := m.ownFrame(); !m.sendPart(c, r, p.Have[mach]) {
					m.sendFrame(c, r)
				}
			case mach == peer || m.IsRevoked(mach):
			default:
				m.rr.mu.Lock()
				m.rr.init()
				r, ok := m.rr.last[mach]
				m.rr.mu.Unlock()
				if !ok || m.sendPart(c, r, p.Have[mach]) {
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

// haveBuckets are the bucket hashes of the frames we hold for the given machines. Without a verifier
// we could not check a completed frame, so we ask for complete ones.
func (m *Mesh) haveBuckets(machines []string) map[string][]string {
	if m.cfg.VerifyFrame == nil {
		return nil
	}
	out := map[string][]string{}
	for _, mach := range machines {
		if r, ok := m.heldFrame(mach); ok && !m.isGuest(mach) { // a guest sends complete frames: ours is re-signed
			out[mach] = registry.FrameBuckets(r.Entities)
		}
	}
	return out
}

func (m *Mesh) heldFrame(machine string) (meshproto.Registry, bool) {
	m.rr.mu.Lock()
	defer m.rr.mu.Unlock()
	m.rr.init()
	r, ok := m.rr.last[machine]
	return r, ok
}

// sendPart answers a pull with only the buckets of r that differ from have. It reports false, sending
// nothing, when a complete frame is needed or is no larger.
func (m *Mesh) sendPart(c *link.Conn, r meshproto.Registry, have []string) bool {
	if len(have) != registry.DigestBuckets || len(r.Sig) == 0 {
		return false
	}
	part := meshproto.RegistryPart{Reg: r}
	differs := map[int]bool{}
	for i, h := range registry.FrameBuckets(r.Entities) {
		if h != have[i] {
			differs[i] = true
			part.Buckets = append(part.Buckets, i)
		}
	}
	part.Reg.Entities = nil
	for _, e := range r.Entities {
		if differs[registry.BucketOf(e.ID)] {
			part.Reg.Entities = append(part.Reg.Entities, e)
		}
	}
	// Nothing differs: the asker's registry strayed from the frame it holds, so it needs all of it.
	if len(differs) == 0 || 2*len(part.Reg.Entities) > len(r.Entities) {
		return false
	}
	b, err := json.Marshal(part)
	return err == nil && c.Send(meshproto.ClassReg, meshproto.KindRegistryPart, b) == nil
}

// completeFrame puts a partial frame together with the older frame we hold, in the owner's order.
func completeFrame(base meshproto.Registry, p meshproto.RegistryPart) meshproto.Registry {
	replaced := map[int]bool{}
	for _, b := range p.Buckets {
		replaced[b] = true
	}
	r := p.Reg
	r.Entities = append([]entity.Entity(nil), p.Reg.Entities...)
	for _, e := range base.Entities {
		if !replaced[registry.BucketOf(e.ID)] {
			r.Entities = append(r.Entities, e)
		}
	}
	sort.Slice(r.Entities, func(i, j int) bool { return r.Entities[i].ID < r.Entities[j].ID })
	return r
}

func (m *Mesh) handleRegistryPart(peer string, c *link.Conn) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var p meshproto.RegistryPart
		if err := json.Unmarshal(body, &p); err != nil {
			return nil, coded("bad_request", "registry_part: "+err.Error())
		}
		mach := p.Reg.Machine
		if mach == m.cfg.Machine || m.IsRevoked(mach) || m.cfg.VerifyFrame == nil {
			return nil, nil
		}
		base, ok := m.heldFrame(mach)
		r := completeFrame(base, p)
		if !ok || m.verifyOrigin(mach, regPayload(r), r.Sig, r.Cert) != nil {
			m.regsync.full.Add(1)
			pb, _ := json.Marshal(meshproto.RegPull{Machines: []string{mach}})
			_ = c.Send(meshproto.ClassReg, meshproto.KindRegPull, pb)
			return nil, nil
		}
		m.regsync.parts.Add(1)
		m.regsync.partEnt.Add(int64(len(p.Reg.Entities)))
		// From here on it is an ordinary frame, under the ordinary rules.
		if mach == peer {
			fb, err := json.Marshal(r)
			if err != nil {
				return nil, err
			}
			return m.handleRegistry(peer)(ctx, fb)
		}
		fb, err := json.Marshal(meshproto.RelayedRegistry{Reg: r, Hops: 1})
		if err != nil {
			return nil, err
		}
		return m.handleRelayedRegistry(peer)(ctx, fb)
	}
}
