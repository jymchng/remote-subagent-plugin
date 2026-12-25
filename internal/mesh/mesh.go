// Package mesh keeps the mTLS links between machines (PRD-05, PRD-06): it finds members by gossip
// (gossip.go), exchanges registries, carries SendMessage lines to entities on other machines through
// the durable spool (PRD-09), relays through a third machine when there is no direct link
// (relay.go), enforces the signed revocation list (revoke.go), and runs the spawn, stop and
// inventory RPCs (PRD-13).
//
// Failure detection is SWIM (swim.go); registries replicate directly and through relays
// (regrelay.go). What is not built is listed in prds/WAVE3.md.
package mesh

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
	"github.com/jymchng/remote-subagent-plugin/internal/spool"
	"github.com/jymchng/remote-subagent-plugin/internal/wheel"
)

// Peer is one machine we dial. Addr is host:port of its mesh listener.
type Peer struct {
	Machine string `json:"machine"`
	Addr    string `json:"addr"`
}

// Local is what the mesh needs from the daemon that is not itself part of the mesh. The daemon
// supplies it; tests supply fakes.
type Local struct {
	// Deliver hands one Claude cross-session line to an entity THIS machine owns, through the
	// router, which rewrites `from` for this machine and writes into the session (PRD-08).
	// It returns the router result code.
	Deliver func(ctx context.Context, to entity.ID, line []byte, env DeliverEnv) (result, detail string)
	// DeliverMany hands over several lines for one entity at once and returns their results in order. After a
	// result that is not final (delivered or unknown destination) it must not deliver a later line. It lets
	// the daemon merge what waits for the session's next slot (PRD-23). Used while Paced reports true.
	DeliverMany func(ctx context.Context, to entity.ID, lines []DeliverLine) []DeliverResult
	Paced       func() bool
	// Inventory returns this machine's compact line and JSON record.
	Inventory func() (line string, json []byte)
	// Server answers the spawn/stop/inventory RPCs for sessions on this machine.
	Server *rpc.Server
}

// DeliverLine is one line of DeliverMany.
type DeliverLine struct {
	Line []byte
	Env  DeliverEnv
}

// DeliverResult is the router result code of one line.
type DeliverResult struct{ Result, Detail string }

// DeliverEnv is the router metadata that travels with a delivery.
type DeliverEnv struct {
	Hops   int
	From   entity.ID // sender, as the origin machine knows it
	Origin string
	Trace  string // trace ID the origin gave the message ("" from an older origin)
	MsgID  string
}

// Config configures a Mesh.
type Config struct {
	Machine  string
	MeshID   string
	Build    string
	Registry *registry.Registry
	Spool    *spool.Spool // outbound queue; required
	Dedup    *spool.Dedup // inbound duplicate filter; required
	Local    Local
	Logger   *slog.Logger

	// Ready is closed once this machine knows its own sessions (the first reconcile and discovery
	// scan are done). Links come up before that, so until then "unknown destination" is answered as
	// transient, because the origin drops a message on a final answer, and the incomplete entity
	// set is not announced, because peers would forget the sessions missing from it. nil: ready.
	Ready <-chan struct{}

	// OnOutcome, when set, is told how a message this machine spooled ended: ResultDelivered,
	// ResultUnknownDestination (dropped) or ResultExpired (dropped). It must not block.
	OnOutcome func(msg spool.Message, result string)
	// OnMoved, when set, is told that a message is now on its way to the session's new ID.
	OnMoved func(msg spool.Message, to entity.ID)

	// Seen answers another machine's question whether a message shows in the transcript of a session here
	// (seen.go). nil: not known.
	Seen func(to entity.ID, msgID string) bool

	// Peers are dialled and kept up (Maintain). Peers that dial US need no entry here.
	Peers []Peer

	// Advertise is the host:port other machines should dial to reach us. Empty: the listener's
	// own address, with an unspecified host completed by whoever receives it from the link.
	Advertise string

	// Revocations returns the stored CA-signed revocation list as JSON (nil: none) and
	// StoreRevocations verifies and stores a list received from a peer, reporting whether it
	// was newer (P04-R7). RevokePoll is how often the stored list is re-read (default 1 s).
	Revocations      func() []byte
	StoreRevocations func(raw []byte) (changed bool, err error)
	RevokePoll       time.Duration

	// SignFrame signs a registry frame as this machine and VerifyFrame checks one that came through a
	// relay (pki.Identity.SignFrame / VerifyFrame). A relayed registry frame is refused when
	// VerifyFrame is nil: without it nobody could tell a relay from a liar.
	SignFrame   func(payload []byte) (sig, cert []byte, err error)
	VerifyFrame func(machine string, payload, sig, cert []byte) error

	// SignRenewal answers a certificate renewal request; set only on the signer (pki.Mesh.HandleRenew).
	SignRenewal func(req []byte) ([]byte, error)

	// GrantsFile keeps the alias grants given to other machines across a restart (aliasquorum.go).
	// Empty: memory only.
	GrantsFile string

	// NoGossipDial stops dialling machines learned by gossip (tests that need a partial mesh).
	NoGossipDial bool

	// SWIM failure detection (PRD-05 P05-R1, R6, R9, swim.go). Zero values take the PRD defaults:
	// probe every 1 s, answer within 500 ms, 3 indirect probes (negative: none), suspicion 5 s
	// times log2(members), dead machines kept 24 h, full table sync with a random peer every 30 s.
	ProbeInterval    time.Duration
	ProbeTimeout     time.Duration
	ProbeIndirect    int
	SuspicionTimeout time.Duration
	DeadTTL          time.Duration
	AntiEntropyEvery time.Duration

	// ListenAddr, when set, accepts links from other machines ("host:port", ":0" picks a port).
	ListenAddr string
	// Listener, set instead of ListenAddr, supplies the inbound connections (an SSH guest's socket, PRD-35).
	Listener net.Listener
	// Hosts lists the SSH hosts this machine can start guests on, and EnsureGuest makes sure one's guest is linked
	// (guest.go). Both nil: none.
	Hosts       func() []string
	EnsureGuest func(ctx context.Context, host string) error
	// NoListen: nobody can dial this machine. It says so in its gossip and dials every member that listens.
	NoListen bool
	// ReachEvery is how often peers are asked to dial us back; two failures in a row make this machine
	// outbound-only until a probe succeeds (P32-R2). 0: never.
	ReachEvery time.Duration
	// JoinRPC serves the join_* kinds, for a signer that joiners cannot dial (P32-R6).
	JoinRPC func(ctx context.Context, kind string, body []byte) ([]byte, error)

	// ClientTLS(peerName) and ServerTLS come from pki.Identity; PeerName extracts the verified
	// machine name from a connection state.
	ClientTLS func(expectPeer string) *tls.Config
	ServerTLS *tls.Config
	PeerName  func(tls.ConnectionState) (string, error)

	// Link tuning, passed through (tests shorten the timeouts).
	LinkOptions link.Options

	// Delivery tuning.
	RetryMin     time.Duration // first retry of an unacknowledged message, default 200 ms
	RetryMax     time.Duration // cap, default 30 s
	DeliverWait  time.Duration // how long one Deliver call may take, default 30 s
	ExpireEvery  time.Duration // spool expiry sweep, default 1 min
	RegistryEach time.Duration // registry digest heartbeat period, default 5 s
	// FullRegistryResend also re-sends the whole registry on every heartbeat, as W2 did. Off by
	// default: the heartbeat is a digest and a differing machine is pulled (regsync.go).
	FullRegistryResend bool
	Now                func() time.Time

	// Tracer records the span events of messages that cross machines (PRD-18 P18-R5); nil: none.
	Tracer *obs.Tracer

	noDeliverBin bool // tests: play a build from before deliver_bin
}

// Mesh owns the links. Create with New, run with Start, stop with Close.
type Mesh struct {
	cfg Config
	log *slog.Logger

	mu    sync.RWMutex
	peers map[string]*peerState // by machine name

	rmu        sync.Mutex
	revSet     map[string]bool
	revVersion int64

	kmu        sync.Mutex
	known      map[string]*member // learned by gossip (gossip.go)
	invs       map[string]PeerInv // inventory records gossiped by each machine
	staticAddr map[string]bool    // addresses of Config.Peers, which Maintain already dials
	ctx        context.Context

	ln     *link.Listener
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed atomic.Bool
	gmu    sync.Mutex  // orders goRun's wg.Add before Close's wg.Wait
	alias  aliasBook   // grants given to claimants of an alias (aliasquorum.go)
	left   atomic.Bool // the leave announcement has been sent

	regSeq  atomic.Uint64
	swim    swimState
	regsync regSync // digest anti-entropy counters and the test drop switch (regsync.go)
	epoch   int64   // unix nanos at New: orders our registry frames across daemon restarts
	rr      relayedRegistries
	notify  chan struct{} // wakes the sender loop (link up, a new session)
	lanes   lanes         // the delivery workers (deliver.go)
	noBatch sync.Map      // machine → the *link.Conn whose peer refused deliver_batch (an older build)

	stats Stats

	rtt     sync.Map    // peer -> time.Duration of the last direct probe (obs.go)
	traffic linkTraffic // frame and byte totals over every link, closed ones included (obs.go)
	guests  guestState  // SSH guests this machine sponsors, and the hosts others can start one on (guest.go)
	reach   reachState  // whether others can dial us (reach.go)
	lnDown  atomic.Bool // the listener was closed or stopped accepting
	traces  msgTraces   // msg_id -> trace ID of queued messages (obs.go)
}

// Stats are counters for status output and tests.
type Stats struct {
	Delivered, Duplicates, Retries, LinksUp, LinksDown atomic.Int64
	BatchesIn                                          atomic.Int64 // deliver_batch and deliver_bin frames served
	BinBatchesIn                                       atomic.Int64 // of these, deliver_bin
}

type peerState struct {
	name  string
	conn  *link.Conn // nil while down
	since time.Time
	// inbound is true when the link was accepted from the peer, false when we dialled it.
	inbound bool
}

// New validates cfg and builds a Mesh. It does not start any goroutine.
func New(cfg Config) (*Mesh, error) {
	if !entity.ValidMachine(cfg.Machine) {
		return nil, fmt.Errorf("mesh: invalid machine name %q", cfg.Machine)
	}
	if cfg.Registry == nil || cfg.Spool == nil || cfg.Dedup == nil {
		return nil, errors.New("mesh: Registry, Spool and Dedup are required")
	}
	if cfg.PeerName == nil {
		return nil, errors.New("mesh: PeerName is required")
	}
	if cfg.Local.Deliver == nil {
		return nil, errors.New("mesh: Local.Deliver is required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(discard{}, nil))
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&cfg.RetryMin, 200*time.Millisecond)
	def(&cfg.RetryMax, 30*time.Second)
	def(&cfg.DeliverWait, 30*time.Second)
	def(&cfg.ExpireEvery, time.Minute)
	def(&cfg.RegistryEach, 5*time.Second)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	m := &Mesh{epoch: time.Now().UnixNano(), cfg: cfg, log: cfg.Logger, peers: map[string]*peerState{}, known: map[string]*member{}, invs: map[string]PeerInv{}, staticAddr: map[string]bool{}, notify: make(chan struct{}, 1)}
	m.loadGrants()
	return m, nil
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// offersBin: a build from before deliver_bin, or from before deliver_batch, does not have it (tests play them).
func (m *Mesh) offersBin() bool { return offerBatch && !m.cfg.noDeliverBin }

func (m *Mesh) linkOptions() link.Options {
	o := m.cfg.LinkOptions
	o.Machine, o.MeshID, o.Build, o.PeerName = m.cfg.Machine, m.cfg.MeshID, m.cfg.Build, m.cfg.PeerName
	o.Dialer = dialer(o.Dialer)
	o.OnDialError = m.dialFailed
	if m.offersBin() {
		o.Features = []string{meshproto.FeatureDeliverBin}
	}
	return o
}

// Start opens the listener (if configured) and starts dialling the listed peers.
func (m *Mesh) Start(ctx context.Context) error {
	ctx, m.cancel = context.WithCancel(ctx)
	m.kmu.Lock()
	m.ctx = ctx
	for _, p := range m.cfg.Peers {
		m.staticAddr[p.Addr] = true
	}
	m.kmu.Unlock()
	if m.cfg.ListenAddr != "" {
		if m.cfg.ServerTLS == nil {
			return errors.New("mesh: ListenAddr set without ServerTLS")
		}
		ln, err := link.Listen(m.cfg.ListenAddr, m.cfg.ServerTLS, m.linkOptions())
		if err != nil {
			return fmt.Errorf("mesh: listen: %w", err)
		}
		m.ln = ln
		m.goRun(func() { m.acceptLoop(ctx) })
	}
	if m.cfg.Listener != nil {
		ln, err := link.ListenOn(m.cfg.Listener, m.cfg.ServerTLS, m.linkOptions())
		if err != nil {
			return fmt.Errorf("mesh: listen: %w", err)
		}
		m.ln = ln
		m.goRun(func() { m.acceptLoop(ctx) })
	}
	for _, p := range m.cfg.Peers {
		p := p
		if p.Machine == m.cfg.Machine || p.Addr == "" {
			continue
		}
		if m.cfg.ClientTLS == nil {
			return errors.New("mesh: Peers set without ClientTLS")
		}
		m.dialPeer(ctx, p)
	}
	m.lanes.ctx = ctx
	m.goRun(func() { m.senderLoop(ctx) })
	m.goRun(func() { m.housekeeping(ctx) })
	m.goRun(func() { m.watchRegistry(ctx) })
	m.goRun(func() { m.swimLoop(ctx) })
	m.goRun(func() { m.reachLoop(ctx) })
	m.goRun(func() { m.watchRelayedRegistries(ctx) })
	if m.cfg.Revocations != nil {
		if m.cfg.RevokePoll <= 0 {
			m.cfg.RevokePoll = time.Second
		}
		m.goRun(func() { m.revokeWatch(ctx.Done()) })
	}
	return nil
}

// ListenAddr is the address the listener is bound to ("" if not listening).
func (m *Mesh) ListenAddr() string {
	if m.ln == nil {
		return ""
	}
	return m.ln.Addr().String()
}

func (m *Mesh) goRun(f func()) {
	m.gmu.Lock()
	if m.closed.Load() { // Close is (or will be) in wg.Wait: Add now would race with it
		m.gmu.Unlock()
		return
	}
	m.wg.Add(1)
	m.gmu.Unlock()
	go func() { defer m.wg.Done(); f() }()
}

// Close stops everything. Messages still in the spool stay there for the next run.
func (m *Mesh) Close() {
	if !m.closed.CompareAndSwap(false, true) {
		return
	}
	m.announceLeave()
	if m.cancel != nil {
		m.cancel()
	}
	if m.ln != nil {
		m.ln.Close()
	}
	m.mu.Lock()
	for _, p := range m.peers {
		if p.conn != nil {
			p.conn.Close()
		}
	}
	m.mu.Unlock()
	m.gmu.Lock() // no goRun can Add after this point (closed is set)
	//lint:ignore SA2001 taking the lock waits for a goRun that is already past its closed check
	m.gmu.Unlock()
	m.wg.Wait()
}

func (m *Mesh) acceptLoop(ctx context.Context) {
	for {
		c, err := m.ln.Accept(ctx)
		if err != nil {
			if ctx.Err() == nil {
				m.lnDown.Store(true) // the listener died while the mesh runs: healthz reports it
			}
			return
		}
		m.linkUp(ctx, c, true)
	}
}

// linkUp registers handlers on a new link, records it, announces our registry and wakes the
// sender. P06-R1: if both machines dialled each other, the link initiated by the
// lexicographically smaller name is kept.
func (m *Mesh) linkUp(ctx context.Context, c *link.Conn, inbound bool) {
	m.linkUpAs(ctx, c, inbound, false)
}

// linkUpAs is linkUp; asGuest says that the link was made with a guest's pinned certificate, not with a member's.
func (m *Mesh) linkUpAs(ctx context.Context, c *link.Conn, inbound, asGuest bool) {
	peer := c.Peer().Machine
	if peer == "" || peer == m.cfg.Machine {
		c.Close()
		return
	}
	if m.IsRevoked(peer) { // P04-R7: a revoked machine gets no link
		m.log.Warn("refusing link from revoked machine", "peer", peer)
		c.Close()
		return
	}
	if m.isGuest(peer) != asGuest {
		m.log.Warn("refusing link: the name belongs to an SSH guest", "peer", peer)
		c.Close()
		return
	}
	if asGuest {
		m.handleGuest(peer, c)
	} else {
		m.handleMember(peer, c)
	}

	m.mu.Lock()
	ps := m.peers[peer]
	if ps == nil {
		ps = &peerState{name: peer}
		m.peers[peer] = ps
	}
	if old := ps.conn; old != nil {
		select {
		case <-old.Done():
			old = nil
		default:
		}
		if old != nil {
			// two live links: keep the one whose initiator has the smaller machine name
			keepNew := initiatorName(m.cfg.Machine, peer, c) < initiatorName(m.cfg.Machine, peer, old)
			if !keepNew {
				m.mu.Unlock()
				m.retire(ctx, c)
				return
			}
			m.retire(ctx, old)
		}
	}
	ps.conn, ps.since, ps.inbound = c, m.cfg.Now(), inbound
	m.traffic.open(c)
	m.mu.Unlock()
	m.stats.LinksUp.Add(1)
	m.log.Info("link up", "peer", peer, "inbound", inbound)

	m.sendGossip(c)
	m.sendRegistry(c)
	m.sendRelayedCache(c)
	m.wake()
	m.pathFound()
	if asGuest || m.outboundOnly(peer) {
		m.tellLinks()
	}
	m.goRun(func() {
		select {
		case <-c.Done():
		case <-ctx.Done():
			return
		}
		m.linkDown(peer, c)
	})
}

func (m *Mesh) dialPeer(ctx context.Context, p Peer) {
	m.goRun(func() {
		link.Maintain(ctx, p.Addr, m.cfg.ClientTLS(p.Machine), m.linkOptions(),
			func(c *link.Conn) { m.reach.dialErrs.Delete(p.Addr); m.linkUp(ctx, c, false) },
			func(err error) { m.log.Debug("link dial failed", "peer", p.Machine, "err", err) })
	})
}

// AddPeer dials p from now on, as if it had been in Config.Peers.
func (m *Mesh) AddPeer(p Peer) {
	m.kmu.Lock()
	ctx := m.ctx
	m.staticAddr[p.Addr] = true
	m.kmu.Unlock()
	m.dialPeer(ctx, p)
}

// handleMember registers everything a member of the mesh may ask.
func (m *Mesh) handleMember(peer string, c *link.Conn) {
	c.Handle(meshproto.KindGossip, m.handleGossip(peer, c))
	c.Handle(meshproto.KindProbe, m.handleProbe(peer))
	c.HandleNow(meshproto.KindProbe, m.probeNow)
	c.Handle(meshproto.KindProbeReq, m.handleProbeReq(peer))
	c.Handle(meshproto.KindSync, m.handleSync(peer, c))
	c.Handle(meshproto.KindRegistry, m.handleRegistry(peer))
	c.Handle(meshproto.KindRegDigest, m.handleRegDigest(peer, c))
	c.Handle(meshproto.KindRegPull, m.handleRegPull(peer, c))
	c.Handle(meshproto.KindRegistryPart, m.handleRegistryPart(peer, c))
	c.Handle(meshproto.KindRegistryRelay, m.handleRelayedRegistry(peer))
	c.Handle(meshproto.KindDeliver, m.handleDeliver(peer))
	if offerBatch {
		c.Handle(meshproto.KindDeliverBatch, m.handleDeliverBatch(peer))
	}
	if m.offersBin() {
		c.Handle(meshproto.KindDeliverBin, m.handleDeliverBin(peer))
	}
	c.Handle(meshproto.KindInventory, m.handleRPC(peer, meshproto.KindInventory))
	c.Handle(meshproto.KindSpawn, m.handleRPC(peer, meshproto.KindSpawn))
	c.Handle(meshproto.KindStop, m.handleRPC(peer, meshproto.KindStop))
	c.Handle(meshproto.KindResult, m.handleRPC(peer, meshproto.KindResult))
	c.Handle(meshproto.KindWorkspace, m.handleRPC(peer, meshproto.KindWorkspace))
	c.Handle(meshproto.KindRelayRPC, m.handleRelayRPC(peer))
	c.Handle(meshproto.KindCertRenew, m.handleCertRenew(peer))
	c.Handle(meshproto.KindAliasReserve, m.handleAliasReserve(peer))
	c.Handle(meshproto.KindReachProbe, m.handleReachProbe(peer, c))
	for _, k := range []string{meshproto.KindJoinOpen, meshproto.KindJoinUp, meshproto.KindJoinDown} {
		c.Handle(k, m.handleRPC(peer, k))
	}
	c.Handle(KindTrace, m.handleTrace())
	c.Handle(KindSeen, m.handleSeen())
}

// Retiring a duplicate link: it stays open, with its handlers, until it carries no work, so that a
// call the peer (or we) sent on it before both sides chose the other link still gets its answer.
// New traffic goes to the kept link. retireGrace lets the peer see the kept link too before the
// close; retireMax bounds a link that never goes idle.
var (
	retireGrace = 500 * time.Millisecond
	retireMax   = 2 * time.Minute
	retirePoll  = 50 * time.Millisecond
)

func (m *Mesh) retire(ctx context.Context, c *link.Conn) {
	m.goRun(func() {
		defer c.Close()
		start := m.cfg.Now()
		t := time.NewTicker(retirePoll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.Done():
				return
			case <-t.C:
			}
			age := m.cfg.Now().Sub(start)
			if (age >= retireGrace && c.Idle()) || age >= retireMax {
				return
			}
		}
	})
}

func initiatorName(self, peer string, c *link.Conn) string {
	if c.Initiator() {
		return self
	}
	return peer
}

func (m *Mesh) linkDown(peer string, c *link.Conn) {
	m.mu.Lock()
	m.traffic.closed(c)
	if ps := m.peers[peer]; ps != nil && ps.conn == c {
		ps.conn = nil
	}
	still := m.peers[peer] != nil && m.peers[peer].conn != nil
	m.mu.Unlock()
	if still {
		return // a replacement link is already up
	}
	m.stats.LinksDown.Add(1)
	m.log.Info("link down", "peer", peer, "err", c.Err())
	// D14: its sessions keep running; we mark them unreachable and keep spooling.
	if m.IsRevoked(peer) {
		m.cfg.Registry.MarkMachine(peer, entity.StatusOrphaned) // P04-R8: not merely away
		return
	}
	m.cfg.Registry.MarkMachine(peer, entity.StatusUnreachable)
	if m.isGuest(peer) || m.outboundOnly(peer) {
		m.tellLinks()
	}
}

// Peers returns the machines we have a live link to.
func (m *Mesh) Peers() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []string
	for n, p := range m.peers {
		if p.conn != nil {
			select {
			case <-p.conn.Done():
			default:
				out = append(out, n)
			}
		}
	}
	sort.Strings(out)
	return out
}

func (m *Mesh) connTo(machine string) *link.Conn {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if p := m.peers[machine]; p != nil && p.conn != nil {
		select {
		case <-p.conn.Done():
			return nil
		default:
			return p.conn
		}
	}
	return nil
}

func (m *Mesh) wake() {
	select {
	case m.notify <- struct{}{}:
	default:
	}
}

// Stats returns the counters.
func (m *Mesh) Stats() *Stats { return &m.stats }

// ---------------------------------------------------------------- registry exchange

// ownEntities are the entities this machine owns, which is all it ever announces (P07-R1).
func (m *Mesh) ownEntities() []entity.Entity {
	var out []entity.Entity
	for _, e := range m.cfg.Registry.Snapshot().All() {
		if e.Machine == m.cfg.Machine && e.Role != entity.RoleExt {
			out = append(out, *e)
		}
	}
	return out
}

// ownFrame is a new signed registry frame of this machine.
func (m *Mesh) ownFrame() meshproto.Registry {
	reg := meshproto.Registry{Machine: m.cfg.Machine, Epoch: m.epoch, Seq: m.regSeq.Add(1), Inc: m.cfg.Registry.Incarnation(), Entities: m.ownEntities()}
	m.signRegistry(&reg)
	return reg
}

// ready reports whether this machine knows its own sessions (Config.Ready).
func (m *Mesh) ready() bool {
	if m.cfg.Ready == nil {
		return true
	}
	select {
	case <-m.cfg.Ready:
		return true
	default:
		return false
	}
}

func (m *Mesh) sendRegistry(c *link.Conn) {
	if m.swim.frozen.Load() || !m.ready() {
		return // not ready: watchRegistry announces as soon as we are. frozen: tests, a hung daemon
	}
	m.sendFrame(c, m.ownFrame())
}

func (m *Mesh) sendFrame(c *link.Conn, reg meshproto.Registry) {
	body, err := json.Marshal(reg)
	if err != nil {
		return
	}
	if err := c.Send(meshproto.ClassReg, meshproto.KindRegistry, body); err != nil {
		m.log.Debug("registry send failed", "peer", c.Peer().Machine, "err", err)
	}
}

func (m *Mesh) broadcastRegistry() {
	m.mu.RLock()
	conns := make([]*link.Conn, 0, len(m.peers))
	for _, p := range m.peers {
		if p.conn != nil {
			conns = append(conns, p.conn)
		}
	}
	m.mu.RUnlock()
	for _, c := range conns {
		m.sendRegistry(c)
	}
}

func (m *Mesh) handleRegistry(peer string) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var r meshproto.Registry
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, coded("bad_request", "registry: "+err.Error())
		}
		if r.Machine != peer { // a machine announces only for itself (the link proves who it is)
			return nil, coded("forbidden", "registry for "+r.Machine+" from "+peer)
		}
		if m.regsync.drop.Load() {
			return nil, nil // tests: a lost frame
		}
		for i := range r.Entities {
			r.Entities[i].Machine = peer
			if r.Entities[i].Status == entity.StatusUnreachable {
				r.Entities[i].Status = entity.StatusIdle // its own view of itself is never "unreachable"
			}
		}
		// Handlers of one class run concurrently, so a frame the peer sent earlier can be handled
		// after a newer one. Claim the version and apply under one lock: an older frame must never
		// overwrite a newer one (the relayed path has the same (Epoch, Seq) rule).
		if !m.noteDirectRegistry(peer, r, func() {
			if c := m.cfg.Registry.ReplaceMachineInc(peer, r.Inc, r.Entities); len(c) > 0 {
				m.log.Warn("alias conflict in registry from peer", "peer", peer, "entities", c)
			}
		}) {
			return nil, nil
		}
		m.wake() // a destination that was unknown may have just appeared
		return nil, nil
	}
}

// watchRegistry re-announces our entities when they change, coalesced, plus a slow heartbeat so
// a peer that missed one converges (W2 has no anti-entropy; W3 adds it).
func (m *Mesh) watchRegistry(ctx context.Context) {
	ev, cancel := m.cfg.Registry.Watch()
	defer cancel()
	t := wheel.NewTicker(m.cfg.RegistryEach)
	defer t.Stop()
	dirty := false
	flush := time.NewTimer(time.Hour)
	flush.Stop()
	ready := m.cfg.Ready // nil blocks for ever: a mesh without Ready announced at link up
	for {
		select {
		case <-ctx.Done():
			return
		case <-ready:
			ready = nil
			m.broadcastRegistry()
		case e, ok := <-ev:
			if !ok {
				return
			}
			if e.Entity.Machine == m.cfg.Machine && e.Entity.Role != entity.RoleExt && !dirty {
				dirty = true
				flush.Reset(50 * time.Millisecond)
			}
		case <-flush.C:
			if dirty {
				dirty = false
				m.broadcastRegistry()
			}
		case <-t.C:
			if m.cfg.FullRegistryResend {
				m.broadcastRegistry()
			}
			m.broadcastDigest()
		}
	}
}

func (m *Mesh) housekeeping(ctx context.Context) {
	t := wheel.NewTicker(m.cfg.ExpireEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			for _, dead := range m.cfg.Spool.Expire(m.cfg.Now()) {
				m.log.Warn("message expired in spool", "msg_id", dead.MsgID, "to", dead.Dest)
				m.traces.done(dead.MsgID)
				m.outcome(dead, ResultExpired)
			}
			m.cfg.Dedup.Prune(m.cfg.Now())
		}
	}
}

// ---------------------------------------------------------------- errors

type codedErr struct{ code, msg string }

func (e *codedErr) Error() string     { return e.msg }
func (e *codedErr) ErrorCode() string { return e.code }
func coded(code, msg string) error    { return &codedErr{code, msg} }

// machineOf returns the machine part of an entity ID.
func machineOf(id entity.ID) string {
	m, _, _ := strings.Cut(string(id), "/")
	return m
}
