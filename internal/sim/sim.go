package sim

import (
	"container/heap"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// Config is one simulation run. Everything not set is drawn from the seed, so a seed alone names a
// run. The fault knobs apply to the fault phase only; the settle phase has delay but no faults.
type Config struct {
	Seed int64
	Dir  string // where the nodes keep their spool, dedup table and registry file (required)

	Nodes       int           // default 3 to 6, from the seed
	FaultPhase  time.Duration // default 60 s: clients send while faults are injected
	SettlePhase time.Duration // default 90 s: faults healed, everything must converge
	KillPhase   time.Duration // default 40 s: one node is killed for good, the rest must notice

	// Probabilities and counts for the fault phase. Negative means "draw from the seed".
	Drop, Dup                      float64
	Partitions, Crashes, Stalls    int
	DiskFull, HandlerCrashes, Msgs int
	// ClockJumps moves one node's wall clock forward or back by up to 2 h for a while (P20-R3, the
	// clock jump of real processes needs root; here the real registry, spool and dedup read it).
	ClockJumps int

	// Bug deliberately breaks one rule so tests can prove the checker catches it:
	// "no-dedup" (the receiver skips the duplicate filter), "ack-early" (the sender removes a message
	// from its spool when it sends it, not when the owner confirms it), "no-frame-order" (a registry
	// frame older than one already applied is applied anyway).
	Bug string

	Trace io.Writer // when set, every trace line is written here as well
}

// Result is what a run found. Hash is the SHA-256 of the whole event trace: two runs of one seed
// must produce the same Hash.
type Result struct {
	Seed       int64
	Hash       string
	Events     int
	Violations []string
	Stats      Stats
	Tail       []string // the last trace lines, for a failure report
}

// Stats are the measurements of one run.
type Stats struct {
	Nodes, Acked, Observed, Duplicates, Refused, CrashWindows int
	Sent, Dropped, Duplicated                                 int
	JoinConverge, HealConverge                                time.Duration // until every live node sees every other alive
	FailKnown, FailDead                                       time.Duration // final kill: until all hold it suspect/dead, and dead
}

// Err is nil for a clean run. Otherwise it names the seed and how to replay it.
func (r Result) Err() error {
	if len(r.Violations) == 0 {
		return nil
	}
	return fmt.Errorf("sim: seed=%d failed (trace %s, %d events): %s\nreplay: RSAP_SIM_SEED=%d go test ./internal/sim -run TestSimReplaySeed -v\nlast events:\n  %s",
		r.Seed, r.Hash[:16], r.Events, strings.Join(r.Violations, "; "), r.Seed, strings.Join(r.Tail, "\n  "))
}

// Defaults of the modelled code (mesh.Config and swim.go), so the simulation runs the protocol with
// the parameters production uses.
const (
	probeInterval = time.Second
	probeTimeout  = 500 * time.Millisecond
	probeK        = 3
	suspicionBase = 5 * time.Second
	antiEntropy   = 30 * time.Second
	retryMin      = 200 * time.Millisecond
	retryMax      = 30 * time.Second
	deliverWait   = 30 * time.Second
	registryEach  = 5 * time.Second
	senderEach    = time.Second

	// MembershipBound is P05-R7: a join or failure is known by all machines within 5 s (p99).
	MembershipBound = 5 * time.Second
)

// epoch is the virtual wall clock's zero. It is in the past so the registry's hybrid clock, which
// reads the real wall clock, always ranks a stamp made here below one it makes itself.
var epoch = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

type event struct {
	at   time.Duration
	seq  uint64
	node *node // nil: a world event
	ep   int   // the node's run the event belongs to; events of a dead run are dropped
	fn   func()
}

type evHeap []*event

func (h evHeap) Len() int { return len(h) }
func (h evHeap) Less(i, j int) bool {
	if h[i].at != h[j].at {
		return h[i].at < h[j].at
	}
	return h[i].seq < h[j].seq
}
func (h evHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *evHeap) Push(x any)   { *h = append(*h, x.(*event)) }
func (h *evHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	*h = old[:len(old)-1]
	return e
}

type world struct {
	cfg    Config
	rng    *rand.Rand
	now    time.Duration
	seq    uint64
	q      evHeap
	nodes  []*node
	faults bool // fault phase: drop and duplicate apply
	side   []int
	split  bool
	linked [][]bool
	topo   bool         // knowledge or liveness changed: recompute links after this event
	nowA   atomic.Int64 // w.now for the spool's and dedup's clocks, which run on their own goroutines

	h      hash.Hash
	events int
	tail   []string
	viol   []string
	stats  Stats
	or     oracle
}

// Run executes one simulation and checks it. It never panics on a property violation: violations
// are returned in Result.
func Run(cfg Config) (res Result) {
	w := &world{cfg: cfg, h: sha256.New()}
	w.rng = rand.New(rand.NewPCG(uint64(cfg.Seed), 0x5eed_5eed_5eed_5eed))
	w.or.init()
	defer func() {
		for _, n := range w.nodes {
			n.stop()
		}
		res = Result{Seed: cfg.Seed, Hash: hex.EncodeToString(w.h.Sum(nil)), Events: w.events,
			Violations: w.viol, Stats: w.stats, Tail: w.tail}
	}()
	w.setup()
	w.runPhases()
	return
}

func (w *world) pick(set int, lo, hi int) int {
	if set >= 0 {
		return set
	}
	return lo + w.rng.IntN(hi-lo+1)
}

func (w *world) pickF(set float64, hi float64) float64 {
	if set >= 0 {
		return set
	}
	return w.rng.Float64() * hi
}

func (w *world) setup() {
	c := &w.cfg
	if c.Nodes <= 0 {
		c.Nodes = 3 + w.rng.IntN(4)
	}
	if c.FaultPhase <= 0 {
		c.FaultPhase = 60 * time.Second
	}
	if c.SettlePhase <= 0 {
		c.SettlePhase = 90 * time.Second
	}
	if c.KillPhase <= 0 {
		c.KillPhase = 40 * time.Second
	}
	if c.Drop == 0 && c.Dup == 0 && c.Partitions == 0 && c.Crashes == 0 && c.Stalls == 0 && c.DiskFull == 0 && c.HandlerCrashes == 0 && c.Msgs == 0 && c.ClockJumps == 0 {
		c.Drop, c.Dup = -1, -1
		c.Partitions, c.Crashes, c.Stalls, c.DiskFull, c.HandlerCrashes, c.Msgs = -1, -1, -1, -1, -1, -1
		c.ClockJumps = -1
	}
	c.Drop = w.pickF(c.Drop, 0.15)
	c.Dup = w.pickF(c.Dup, 0.10)
	c.Partitions = w.pick(c.Partitions, 0, 3)
	c.Crashes = w.pick(c.Crashes, 0, 3)
	c.Stalls = w.pick(c.Stalls, 0, 2)
	c.DiskFull = w.pick(c.DiskFull, 0, 2)
	c.HandlerCrashes = w.pick(c.HandlerCrashes, 0, 2)
	c.Msgs = w.pick(c.Msgs, 20, 60)
	c.ClockJumps = w.pick(c.ClockJumps, 0, 2)
	w.stats.Nodes = c.Nodes
	w.trace("config nodes=%d drop=%.3f dup=%.3f part=%d crash=%d stall=%d disk=%d hcrash=%d msgs=%d jumps=%d bug=%q",
		c.Nodes, c.Drop, c.Dup, c.Partitions, c.Crashes, c.Stalls, c.DiskFull, c.HandlerCrashes, c.Msgs, c.ClockJumps, c.Bug)
	w.side = make([]int, c.Nodes)
	w.linked = make([][]bool, c.Nodes)
	for i := range w.linked {
		w.linked[i] = make([]bool, c.Nodes)
	}
	for i := 0; i < c.Nodes; i++ {
		n := &node{w: w, idx: i, name: fmt.Sprintf("n%d", i), dir: filepath.Join(c.Dir, fmt.Sprintf("n%d", i))}
		n.skew.Store(int64(time.Duration(w.rng.IntN(400)-200) * time.Millisecond))
		if err := os.MkdirAll(n.dir, 0o700); err != nil {
			w.violate("setup: %v", err)
			return
		}
		w.nodes = append(w.nodes, n)
	}
}

// ---------------------------------------------------------------- events and trace

func (w *world) schedule(d time.Duration, n *node, fn func()) {
	if d < 0 {
		d = 0
	}
	w.seq++
	ev := &event{at: w.now + d, seq: w.seq, node: n, fn: fn}
	if n != nil {
		ev.ep = n.ep
	}
	heap.Push(&w.q, ev)
}

// runUntil processes events up to (and including) time t.
func (w *world) runUntil(t time.Duration) {
	for len(w.q) > 0 && w.q[0].at <= t && len(w.viol) < 20 {
		ev := heap.Pop(&w.q).(*event)
		w.now = ev.at
		w.nowA.Store(int64(w.now))
		if n := ev.node; n != nil {
			if !n.up || n.ep != ev.ep {
				continue // the process this timer or packet belonged to is gone
			}
			if n.stalledUntil > w.now { // SIGSTOP: nothing runs until it is continued
				w.seq++
				ev.at, ev.seq = n.stalledUntil, w.seq
				heap.Push(&w.q, ev)
				continue
			}
		}
		w.events++
		ev.fn()
		if w.topo {
			w.relink()
		}
	}
	if w.now < t {
		w.now = t
		w.nowA.Store(int64(t))
	}
}

func (w *world) trace(format string, a ...any) {
	line := fmt.Sprintf("%9.3f ", w.now.Seconds()) + fmt.Sprintf(format, a...)
	w.h.Write([]byte(line))
	w.h.Write([]byte{'\n'})
	if w.cfg.Trace != nil {
		fmt.Fprintln(w.cfg.Trace, line)
	}
	if len(w.tail) == 40 {
		w.tail = w.tail[1:]
	}
	w.tail = append(w.tail, line)
}

func (w *world) violate(format string, a ...any) {
	v := fmt.Sprintf(format, a...)
	w.trace("VIOLATION %s", v)
	w.viol = append(w.viol, v)
}

// wall is the virtual wall clock a node reads (with its own skew).
func (w *world) wall(n *node) time.Time { return epoch.Add(w.now + time.Duration(n.skew.Load())) }

// ---------------------------------------------------------------- network

// reachable is the physical network: both processes up and on the same side of any partition.
func (w *world) reachable(a, b *node) bool {
	return a != b && a.up && b.up && (!w.split || w.side[a.idx] == w.side[b.idx])
}

// packet is one frame on the fake network. Every packet is delivered as a node event of the
// receiver's current run, so a restart drops what was in flight to the old process.
func (w *world) send(from, to *node, kind string, fn func()) {
	w.stats.Sent++
	if !w.linked[from.idx][to.idx] {
		w.stats.Dropped++
		return
	}
	copies := 1
	if w.faults {
		if w.rng.Float64() < w.cfg.Drop {
			w.stats.Dropped++
			w.trace("drop %s %s->%s", kind, from.name, to.name)
			return
		}
		if w.rng.Float64() < w.cfg.Dup {
			copies = 2
			w.stats.Duplicated++
		}
	}
	fromEp := from.ep
	for i := 0; i < copies; i++ {
		d := time.Duration(200+w.rng.IntN(4800)) * time.Microsecond // 0.2 to 5 ms: a LAN
		if w.faults && w.rng.IntN(10) == 0 {
			d += time.Duration(w.rng.IntN(300)) * time.Millisecond // a late packet: reorders
		}
		w.schedule(d, to, func() {
			if !w.linked[from.idx][to.idx] || from.ep != fromEp {
				return // the link broke while it was in flight
			}
			fn()
		})
	}
}

// relink recomputes which pairs are linked and tells both ends of every change, as link up and
// link down do in mesh.go.
func (w *world) relink() {
	w.topo = false
	for i, a := range w.nodes {
		for _, b := range w.nodes[i+1:] {
			// a link exists where the network allows one and one side knows the other (it dials)
			now := w.reachable(a, b) && (a.knows(b) || b.knows(a))
			if now == w.linked[a.idx][b.idx] {
				continue
			}
			w.linked[a.idx][b.idx], w.linked[b.idx][a.idx] = now, now
			for _, p := range [][2]*node{{a, b}, {b, a}} {
				switch {
				case now:
					p[0].linkUp(p[1])
				case p[0].up:
					p[0].linkDown(p[1])
				}
			}
		}
	}
}

// ---------------------------------------------------------------- phases

func (w *world) runPhases() {
	c := w.cfg
	// Join: node 0 is the seed; the others start a little later each and know only the seed.
	var lastStart time.Duration
	for i, n := range w.nodes {
		n := n
		d := time.Duration(i) * time.Duration(100+w.rng.IntN(400)) * time.Millisecond
		lastStart = max(lastStart, d)
		w.schedule(d, nil, func() { n.start(); w.relink() })
	}
	w.stats.JoinConverge = -1
	for t := time.Duration(0); t < 15*time.Second; t += 50 * time.Millisecond {
		w.runUntil(t)
		if t >= lastStart && w.allAlive() && len(w.liveNodes()) == c.Nodes {
			w.stats.JoinConverge = t - lastStart
			break
		}
	}
	if w.stats.JoinConverge < 0 {
		w.violate("membership: the initial join did not converge within 15 s")
	}
	w.trace("joined after %v", w.stats.JoinConverge)
	faultStart := w.now
	// Clients: messages spread over the fault phase, each between two random stable sessions.
	for i := 0; i < c.Msgs; i++ {
		at := time.Duration(w.rng.Int64N(int64(c.FaultPhase - 5*time.Second)))
		a, b := w.rng.IntN(c.Nodes), w.rng.IntN(c.Nodes-1)
		if b >= a {
			b++
		}
		from, to := w.nodes[a], w.nodes[b]
		w.schedule(at+time.Second, nil, func() { from.clientSend(to) })
	}
	// Session churn: owners add, rename and remove sessions, aliases from a small pool so races happen.
	for i := 0; i < 4*c.Nodes; i++ {
		at := time.Duration(w.rng.Int64N(int64(c.FaultPhase)))
		n := w.nodes[w.rng.IntN(c.Nodes)]
		op := w.rng.IntN(3)
		w.schedule(at, nil, func() { n.churn(op) })
	}
	// Concurrent claims without a partition: two owners claim one alias within a few milliseconds.
	for i := 0; i < 2; i++ {
		at := time.Duration(w.rng.Int64N(int64(c.FaultPhase)))
		a, b := w.nodes[w.rng.IntN(c.Nodes)], w.nodes[w.rng.IntN(c.Nodes)]
		race := 20 + i
		w.schedule(at, nil, func() { a.churn(race) })
		w.schedule(at+time.Duration(w.rng.IntN(3000))*time.Microsecond, nil, func() { b.churn(race) })
	}
	w.planFaults()
	w.faults = true
	w.runUntil(faultStart + c.FaultPhase)

	// Settle: heal everything, restart every crashed node, then let it converge.
	w.faults = false
	w.split = false
	for _, n := range w.nodes {
		n.stalledUntil = 0
		n.crashInHandler = false
		n.diskFull.Store(false)
		if !n.up {
			n.start()
		}
	}
	w.relink()
	w.trace("settle")
	healAt := w.now
	w.stats.HealConverge = -1
	for t := healAt; t < healAt+c.SettlePhase; t += 100 * time.Millisecond {
		w.runUntil(t)
		if w.stats.HealConverge < 0 && w.allAlive() {
			w.stats.HealConverge = w.now - healAt
		}
	}
	w.runUntil(healAt + c.SettlePhase)
	w.checkSettled()

	// Kill one node for good: every other node must notice (P05-R7 for a failure).
	w.killPhase()
}

// planFaults schedules partitions, crashes, stalls, full disks and crashes inside the delivery
// handler, all within the fault phase.
func (w *world) planFaults() {
	c := w.cfg
	span := func(min, max time.Duration) (time.Duration, time.Duration) {
		d := min + time.Duration(w.rng.Int64N(int64(max-min)))
		at := time.Duration(w.rng.Int64N(int64(c.FaultPhase - d)))
		return at, d
	}
	for i := 0; i < c.Partitions; i++ {
		at, d := span(2*time.Second, 20*time.Second)
		sides := make([]int, c.Nodes)
		for j := range sides {
			sides[j] = w.rng.IntN(2)
		}
		w.schedule(at, nil, func() {
			copy(w.side, sides)
			w.split = true
			w.trace("partition %v", sides)
			w.relink()
		})
		// both sides claim the same alias while they cannot see each other
		race := 10 + i
		for j, n := range w.nodes {
			if j == 0 || sides[j] != sides[0] {
				n := n
				w.schedule(at+time.Second+time.Duration(w.rng.IntN(1000))*time.Millisecond, nil, func() { n.churn(race) })
			}
		}
		w.schedule(at+d, nil, func() {
			w.split = false
			w.trace("heal")
			w.relink()
		})
	}
	for i := 0; i < c.Crashes; i++ {
		at, d := span(time.Second, 15*time.Second)
		n := w.nodes[w.rng.IntN(c.Nodes)]
		w.schedule(at, nil, func() {
			if n.up {
				n.crash("kill")
				w.relink()
			}
		})
		w.schedule(at+d, nil, func() {
			if !n.up {
				n.start()
				w.relink()
			}
		})
	}
	for i := 0; i < c.Stalls; i++ {
		at, d := span(2*time.Second, 14*time.Second)
		n := w.nodes[w.rng.IntN(c.Nodes)]
		w.schedule(at, nil, func() {
			if n.up && n.stalledUntil <= w.now {
				n.stalledUntil = w.now + d
				w.trace("stall %s for %v", n.name, d)
			}
		})
	}
	for i := 0; i < c.DiskFull; i++ {
		at, d := span(time.Second, 15*time.Second)
		n := w.nodes[w.rng.IntN(c.Nodes)]
		w.schedule(at, nil, func() { n.diskFull.Store(true); w.trace("disk full %s", n.name) })
		w.schedule(at+d, nil, func() { n.diskFull.Store(false); w.trace("disk ok %s", n.name) })
	}
	for i := 0; i < c.ClockJumps; i++ {
		at, d := span(time.Second, 20*time.Second)
		n := w.nodes[w.rng.IntN(c.Nodes)]
		jump := time.Minute + time.Duration(w.rng.Int64N(int64(2*time.Hour-time.Minute)))
		if w.rng.IntN(2) == 0 {
			jump = -jump
		}
		w.schedule(at, nil, func() { n.skew.Add(int64(jump)); w.trace("clock jump %s %v", n.name, jump) })
		w.schedule(at+d, nil, func() { n.skew.Add(-int64(jump)); w.trace("clock back %s", n.name) })
	}
	for i := 0; i < c.HandlerCrashes; i++ {
		at := time.Duration(w.rng.Int64N(int64(c.FaultPhase)))
		n := w.nodes[w.rng.IntN(c.Nodes)]
		after := w.rng.IntN(2) == 0
		w.schedule(at, nil, func() { n.crashInHandler, n.crashAfterDeliver = true, after })
	}
}

// liveNodes are the nodes that are up, sorted by index.
func (w *world) liveNodes() []*node {
	var out []*node
	for _, n := range w.nodes {
		if n.up {
			out = append(out, n)
		}
	}
	return out
}

// allAlive: every live node holds every other live node alive.
func (w *world) allAlive() bool {
	live := w.liveNodes()
	for _, a := range live {
		for _, b := range live {
			if a != b && a.stateOf(b.name) != stateAlive {
				return false
			}
		}
	}
	return true
}

func (w *world) killPhase() {
	live := w.liveNodes()
	if len(live) < 3 {
		return
	}
	victim := live[w.rng.IntN(len(live))]
	victim.crash("final kill")
	w.relink()
	start := w.now
	known, dead := time.Duration(-1), time.Duration(-1)
	for t := start; t < start+w.cfg.KillPhase; t += 50 * time.Millisecond {
		w.runUntil(t)
		allKnow, allDead := true, true
		for _, n := range w.liveNodes() {
			st := n.stateOf(victim.name)
			if st != stateSuspect && st != stateDead {
				allKnow = false
			}
			if st != stateDead {
				allDead = false
			}
		}
		if known < 0 && allKnow {
			known = w.now - start
		}
		if dead < 0 && allDead {
			dead = w.now - start
			break
		}
	}
	w.stats.FailKnown, w.stats.FailDead = known, dead
	w.trace("final kill %s: known after %v, dead after %v", victim.name, known, dead)
	if known < 0 || dead < 0 {
		w.violate("membership: the killed node %s was not declared dead by all within %v (known %v, dead %v)",
			victim.name, w.cfg.KillPhase, known, dead)
	}
	if limit := failDeadLimit(len(live)); dead > limit {
		w.violate("membership: the killed node %s took %v to be declared dead, over %v", victim.name, dead, limit)
	}
}

// failDeadLimit is the longest a failure may take to become `dead` everywhere: every other node is
// probed within two probe rounds, then the suspicion timeout (scaled by log2 N) runs out, then the
// news travels one hop.
func failDeadLimit(n int) time.Duration {
	return 2*time.Duration(n-1)*probeInterval + 3*probeTimeout + suspicionTimeout(n) + probeInterval
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
