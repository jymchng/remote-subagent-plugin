package sim

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/spool"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

const (
	stateAlive   = "alive"
	stateSuspect = "suspect"
	stateDead    = "dead"
)

// rank is swim.go's merge order at equal incarnation: alive < suspect < dead.
func rank(s string) int {
	switch s {
	case stateSuspect:
		return 1
	case stateDead:
		return 2
	}
	return 0
}

// suspicionTimeout is swim.go's: the base scaled by max(1, log2 N).
func suspicionTimeout(n int) time.Duration {
	return time.Duration(float64(suspicionBase) * math.Max(1, math.Log2(float64(n))))
}

type swimMem struct {
	state string
	inc   uint64
	since time.Duration
}

// flight is the one message in flight toward a machine (deliver.go keeps one per machine, which is
// what keeps per-pair order across retries).
type flight struct {
	msg  spool.Message
	fail func()
}

type node struct {
	w    *world
	idx  int
	name string
	dir  string
	skew atomic.Int64 // wall-clock offset in ns: a small fixed skew, plus a clock jump while one lasts

	up           bool
	ep           int // run number: bumped by every start, so timers and packets of a dead run are dropped
	stalledUntil time.Duration
	diskFull     atomic.Bool
	// crashInHandler makes the next delivery handled here crash the daemon, after the dedup Begin and
	// before (or, with crashAfterDeliver, after) the local delivery: the documented crash window.
	crashInHandler, crashAfterDeliver bool

	reg    *registry.Registry
	sp     *spool.Spool
	dd     *spool.Dedup
	stable entity.ID // the session messages are sent to and from; it lives as long as the run
	vclk   int64     // virtual hybrid clock for alias claims

	inflight map[string]*flight
	retryAt  map[string]time.Duration
	backoff  map[string]time.Duration

	regSeq    uint64
	regDirty  bool
	lastFrame map[string][2]uint64

	inc     uint64
	mem     map[string]*swimMem
	seeds   map[string]bool // every machine ever learned; persisted, as mesh.json is
	order   []string
	probing map[string]bool
}

func (n *node) after(d time.Duration, fn func()) { n.w.schedule(d, n, fn) }

func (n *node) every(period, first time.Duration, fn func()) {
	var tick func()
	tick = func() {
		fn()
		n.after(period, tick)
	}
	n.after(first, tick)
}

func (n *node) wall() time.Time { return n.w.wall(n) }

func (n *node) regPath() string { return filepath.Join(n.dir, "registry.json") }

func (n *node) sock(id entity.ID) string { return "uds:/sim/peers/" + id.FileSafe() + ".sock" }

func (n *node) byName(name string) *node {
	i, err := strconv.Atoi(name[1:])
	if err != nil || i < 0 || i >= len(n.w.nodes) {
		return nil
	}
	return n.w.nodes[i]
}

// ---------------------------------------------------------------- lifecycle

func (n *node) start() {
	w := n.w
	n.ep++
	n.up = true
	n.stalledUntil = 0
	n.crashInHandler = false
	wall := func() time.Time { return epoch.Add(time.Duration(w.nowA.Load()) + time.Duration(n.skew.Load())) }
	var err error
	n.sp, err = spool.Open(filepath.Join(n.dir, "spool"), spool.Options{Now: wall, FreeDisk: func(string) (uint64, error) {
		if n.diskFull.Load() {
			return 0, nil
		}
		return 1 << 40, nil
	}})
	if err != nil {
		w.violate("%s: spool open: %v", n.name, err)
		n.up = false
		return
	}
	n.dd, err = spool.OpenDedup(filepath.Join(n.dir, "dedup"), spool.DedupOptions{Now: wall})
	if err != nil {
		w.violate("%s: dedup open: %v", n.name, err)
		n.sp.Close()
		n.up = false
		return
	}
	n.reg = registry.New(n.name)
	if err := n.reg.Load(n.regPath()); err != nil {
		w.violate("%s: registry load: %v", n.name, err)
	}
	if n.stable == "" {
		n.stable = n.newID()
		if err := n.reg.Put(entity.Entity{ID: n.stable, Machine: n.name, Role: entity.RoleBG, Status: entity.StatusIdle,
			SessionID: string(n.stable), Name: "stable"}); err != nil {
			w.violate("%s: put stable session: %v", n.name, err)
		}
		n.save()
	} else if _, ok := n.reg.Get(n.stable); !ok {
		w.violate("%s: registry lost its own session %s across a restart", n.name, n.stable)
	}
	n.inflight, n.retryAt, n.backoff = map[string]*flight{}, map[string]time.Duration{}, map[string]time.Duration{}
	n.lastFrame = map[string][2]uint64{}
	n.regDirty = false
	// SWIM incarnation starts at the start time in milliseconds (swim.go), so it beats the last run's.
	n.inc = max(n.inc+1, uint64(n.wall().UnixMilli()))
	n.mem = map[string]*swimMem{}
	n.order, n.probing = nil, map[string]bool{}
	if n.seeds == nil {
		n.seeds = map[string]bool{}
		if n.idx != 0 {
			n.seeds["n0"] = true // the join token names the seed
		}
	}
	w.topo = true
	w.trace("start %s run %d", n.name, n.ep)
	n.every(probeInterval, time.Duration(w.rng.IntN(1000))*time.Millisecond, n.probeTick)
	n.every(antiEntropy, time.Duration(w.rng.IntN(30000))*time.Millisecond, n.antiEntropy)
	n.every(registryEach, time.Duration(w.rng.IntN(5000))*time.Millisecond, n.broadcastRegistry)
	n.every(senderEach, time.Duration(w.rng.IntN(1000))*time.Millisecond, n.pump)
}

// crash stops the process without any goodbye. What is on disk stays: the spool and dedup table
// (every write was fsynced) and the registry file (saved after every change of its own).
func (n *node) crash(why string) {
	n.w.trace("crash %s (%s)", n.name, why)
	n.stop()
	n.w.topo = true
}

func (n *node) stop() {
	if !n.up {
		return
	}
	n.up = false
	if n.sp != nil {
		n.sp.Close()
	}
	if n.dd != nil {
		n.dd.Close()
	}
	n.inflight = nil
}

func (n *node) newID() entity.ID {
	return entity.ID(fmt.Sprintf("%s/%08x", n.name, n.w.rng.Uint32()))
}

func (n *node) save() {
	if err := n.reg.Save(n.regPath()); err != nil {
		n.w.violate("%s: registry save: %v", n.name, err)
	}
}

// stamp is a virtual hybrid-clock stamp for an alias claim. It is below anything the registry stamps
// from the real wall clock (see epoch), and deterministic.
func (n *node) stamp() int64 {
	v := n.wall().UnixMilli() << 16
	if v <= n.vclk {
		v = n.vclk + 1
	}
	n.vclk = v
	return v
}

// ---------------------------------------------------------------- links

func (n *node) knows(o *node) bool { return n.seeds[o.name] }

func (n *node) linkedPeers() []*node {
	var out []*node
	for _, o := range n.w.nodes {
		if n.w.linked[n.idx][o.idx] {
			out = append(out, o)
		}
	}
	return out
}

// linkUp is mesh.linkUp: gossip, our registry, and wake the sender.
func (n *node) linkUp(o *node) {
	n.w.trace("link %s->%s up", n.name, o.name)
	n.sendGossip(o)
	n.sendRegistry(o)
	n.after(0, n.pump)
}

// linkDown is mesh.linkDown: the peer's sessions become unreachable (D14), and a Deliver call in
// flight on the link fails at once.
func (n *node) linkDown(o *node) {
	n.w.trace("link %s->%s down", n.name, o.name)
	n.reg.MarkMachine(o.name, entity.StatusUnreachable)
	if f := n.inflight[o.name]; f != nil {
		f.fail()
	}
}

// call sends a request; handle runs on the receiver and answers through respond (possibly later,
// possibly never). cb runs once: with the first answer, or with ok=false when timeout expires.
func (n *node) call(to *node, kind string, timeout time.Duration, handle func(respond func(any)), cb func(reply any, ok bool)) func() {
	w := n.w
	done := false
	fire := func(r any, ok bool) {
		if done {
			return
		}
		done = true
		cb(r, ok)
	}
	n.after(timeout, func() { fire(nil, false) })
	w.send(n, to, kind, func() {
		handle(func(r any) { w.send(to, n, kind+"-reply", func() { fire(r, true) }) })
	})
	return func() { fire(nil, false) }
}

// ---------------------------------------------------------------- clients and session churn

// clientSend is a session on n calling SendMessage to the stable session on `to`: mesh.Send.
func (n *node) clientSend(to *node) {
	w := n.w
	if !n.up || n.stalledUntil > w.now {
		w.trace("client %s->%s: daemon not answering", n.name, to.name)
		return
	}
	dest := to.stable
	if _, ok := n.reg.Get(dest); !ok {
		w.stats.Refused++
		w.trace("client %s->%s: unknown_destination", n.name, to.name)
		return
	}
	msgID := fmt.Sprintf("%016x", w.rng.Uint64())
	body := "msg " + msgID + " \"quoted\" ünïcode\n"
	line := mkLine(n.sock(n.stable), "stable", msgID, body)
	seq, err := n.sp.Append(spool.Message{MsgID: msgID, Dest: dest, From: n.stable, Line: line})
	if err != nil {
		w.stats.Refused++
		w.trace("client %s->%s: refused %v", n.name, to.name, err)
		if !n.diskFull.Load() || !errors.Is(err, spool.ErrDiskLow) {
			w.violate("%s: append refused without a full disk: %v", n.name, err)
		}
		return
	}
	w.or.acked(n.stable, dest, msgID, body, seq, w)
	w.trace("client %s->%s: queued %s seq %d", n.name, to.name, msgID, seq)
	n.pump()
}

// churn is an owner changing its sessions: 0 add (maybe with an alias), 1 rename, 2 remove.
func (n *node) churn(op int) {
	w := n.w
	if !n.up || n.stalledUntil > w.now {
		return
	}
	var mine []entity.Entity
	for _, e := range n.reg.Snapshot().All() {
		if e.Machine == n.name && e.ID != n.stable {
			mine = append(mine, *e)
		}
	}
	alias := ""
	if w.rng.IntN(4) != 0 {
		alias = fmt.Sprintf("a%d", w.rng.IntN(4))
	}
	if op >= 10 { // an alias race: several owners claim the same alias at about the same time
		alias, op = fmt.Sprintf("r%d", op-10), 0
	}
	switch {
	case op == 0 || len(mine) == 0:
		e := entity.Entity{ID: n.newID(), Machine: n.name, Role: entity.RoleBG, Status: entity.StatusIdle, Alias: alias, Name: "churn"}
		if alias != "" {
			e.AliasAt = n.stamp()
		}
		err := n.reg.Put(e)
		if errors.Is(err, registry.ErrAliasTaken) {
			e.Alias, e.AliasAt = "", 0
			err = n.reg.Put(e)
		}
		w.trace("session %s add %s alias=%q err=%v", n.name, e.ID, e.Alias, err)
	case op == 1:
		e := mine[w.rng.IntN(len(mine))]
		e.Alias = alias
		e.AliasAt = 0
		if alias != "" {
			e.AliasAt = n.stamp()
		}
		err := n.reg.Put(e)
		w.trace("session %s rename %s alias=%q err=%v", n.name, e.ID, alias, err)
	default:
		e := mine[w.rng.IntN(len(mine))]
		err := n.reg.Remove(e.ID)
		w.trace("session %s remove %s err=%v", n.name, e.ID, err)
	}
	n.save()
	n.markDirty()
}

// ---------------------------------------------------------------- delivery (mesh/deliver.go)

// pump is senderLoop + machineWorker: for every machine with something queued and nothing in
// flight, send the oldest message. A machine without a link holds (D14) until link up wakes it.
func (n *node) pump() {
	w := n.w
	if !n.up {
		return
	}
	var last string
	for _, d := range n.sp.Dests() {
		m, _, _ := d.Split()
		if m == last || m == "" {
			continue // Dests is sorted: the first destination of a machine holds its oldest pending head
		}
		last = m
		if n.inflight[m] != nil || w.now < n.retryAt[m] {
			continue
		}
		t := n.byName(m)
		if t == nil || !w.linked[n.idx][t.idx] {
			continue
		}
		if p := n.sp.Pending(d, 1); len(p) > 0 {
			n.deliver(t, p[0])
		}
	}
}

func (n *node) deliver(t *node, msg spool.Message) {
	w := n.w
	m := t.name
	f := &flight{msg: msg}
	n.inflight[m] = f
	if w.cfg.Bug == "ack-early" {
		_ = n.sp.Ack(msg.Dest, msg.MsgID)
	}
	origin := n.name
	w.trace("deliver %s->%s %s", n.name, m, msg.MsgID)
	f.fail = n.call(t, "deliver", deliverWait, func(respond func(any)) {
		t.handleDeliver(origin, msg, respond)
	}, func(r any, ok bool) {
		if n.inflight[m] != f {
			return
		}
		delete(n.inflight, m)
		res, _ := r.(string)
		switch {
		case ok && res == "delivered":
			_ = n.sp.Ack(msg.Dest, msg.MsgID)
			n.backoff[m] = 0
			n.retryAt[m] = 0
			w.trace("acked %s at %s", msg.MsgID, n.name)
			n.after(0, n.pump)
		case ok && res == "unknown_destination":
			_ = n.sp.Ack(msg.Dest, msg.MsgID)
			w.or.dropped[msg.MsgID] = true
			w.trace("dropped %s: unknown destination", msg.MsgID)
			n.after(0, n.pump)
		default:
			b := n.backoff[m]
			if b == 0 {
				b = retryMin
			}
			n.retryAt[m] = w.now + b
			n.backoff[m] = min(2*b, retryMax)
			w.trace("retry %s->%s %s in %v (%v)", n.name, m, msg.MsgID, b, res)
			n.after(b, n.pump)
		}
	})
}

// handleDeliver is mesh.handleDeliver on the owner: dedup Begin, local delivery, dedup Done.
func (n *node) handleDeliver(origin string, msg spool.Message, respond func(any)) {
	w := n.w
	if _, ok := n.reg.Get(msg.Dest); !ok {
		respond("unknown_destination")
		return
	}
	if w.cfg.Bug != "no-dedup" {
		st, err := n.dd.Begin(origin, msg.MsgID)
		if err != nil {
			respond("internal")
			return
		}
		if st == spool.DedupDelivered {
			w.trace("dup %s at %s", msg.MsgID, n.name)
			respond("delivered")
			return
		}
	}
	if n.crashInHandler && !n.crashAfterDeliver {
		n.handlerCrash("before delivering " + msg.MsgID)
		return
	}
	// Local delivery: rewrite `from` to the peer socket for the sender, then the stub receiver
	// parses exactly the line Claude Code would read.
	sock := n.sock(msg.From)
	line, err := wire.RewriteFrom(msg.Line, sock, "")
	if err != nil {
		w.violate("%s: rewrite of %s: %v", n.name, msg.MsgID, err)
		respond("internal")
		return
	}
	pm, err := wire.Parse(line)
	if err != nil || pm.From != sock || pm.TagFrom != sock || pm.MsgID != msg.MsgID {
		w.violate("%s: delivered line of %s does not parse back: %+v %v", n.name, msg.MsgID, pm, err)
	}
	w.or.observe(msg.From, msg.Dest, pm.MsgID, pm.Body, w)
	w.trace("observed %s at %s", msg.MsgID, n.name)
	if n.crashInHandler {
		w.or.crashWindow[msg.MsgID] = true
		n.handlerCrash("after delivering " + msg.MsgID + " before dedup Done")
		return
	}
	if w.cfg.Bug != "no-dedup" {
		if err := n.dd.Done(origin, msg.MsgID); err != nil {
			w.violate("%s: dedup done: %v", n.name, err)
		}
	}
	respond("delivered")
}

// handlerCrash kills the daemon in the middle of a delivery; the service manager restarts it.
func (n *node) handlerCrash(where string) {
	w := n.w
	n.crashInHandler = false
	n.crash("inside the delivery handler, " + where)
	w.schedule(time.Duration(1000+w.rng.IntN(4000))*time.Millisecond, nil, func() {
		if !n.up {
			n.start()
		}
	})
}

// mkLine is a cross-session line as Claude Code's SendMessage writes it (AGENTS.md).
func mkLine(from, name, msgID, body string) []byte {
	content := `<cross-session-message from="` + from + `" from-name="` + name + `">` + body + `</cross-session-message>`
	cj, _ := json.Marshal(content)
	return []byte(`{"msgV":1,"msg_id":"` + msgID + `","type":"user","priority":"next","from":"` + from +
		`","message":{"role":"user","content":` + string(cj) + `}}`)
}

// ---------------------------------------------------------------- registry (mesh.go, regrelay.go)

func (n *node) own() []entity.Entity { return n.ownIn(n.reg.Snapshot()) }

func (n *node) ownIn(snap *registry.Snapshot) []entity.Entity {
	var out []entity.Entity
	for _, e := range snap.All() {
		if e.Machine == n.name {
			out = append(out, *e)
		}
	}
	return out
}

// markDirty is watchRegistry's coalesced re-announcement (50 ms).
func (n *node) markDirty() {
	if n.regDirty {
		return
	}
	n.regDirty = true
	n.after(50*time.Millisecond, func() {
		n.regDirty = false
		n.broadcastRegistry()
	})
}

func (n *node) broadcastRegistry() {
	peers := n.linkedPeers()
	if len(peers) == 0 {
		return
	}
	ents := n.own()
	for _, o := range peers {
		n.sendFrame(o, ents)
	}
}

func (n *node) sendRegistry(o *node) { n.sendFrame(o, n.own()) }

func (n *node) sendFrame(o *node, ents []entity.Entity) {
	n.regSeq++
	ver := [2]uint64{uint64(n.ep), n.regSeq}
	inc, from := n.reg.Incarnation(), n.name
	n.w.send(n, o, "registry", func() { o.handleRegistry(from, ver, inc, ents) })
}

// handleRegistry is mesh.handleRegistry: frames older than the newest applied one are ignored
// (noteDirectRegistry), "unreachable" in an owner's own frame reads as idle, then ReplaceMachineInc.
func (n *node) handleRegistry(peer string, ver [2]uint64, inc uint64, ents []entity.Entity) {
	if cur, ok := n.lastFrame[peer]; ok && (ver[0] < cur[0] || ver[0] == cur[0] && ver[1] <= cur[1]) && n.w.cfg.Bug != "no-frame-order" {
		return
	}
	n.lastFrame[peer] = ver
	in := make([]entity.Entity, len(ents))
	copy(in, ents)
	for i := range in {
		in[i].Machine = peer
		if in[i].Status == entity.StatusUnreachable {
			in[i].Status = entity.StatusIdle
		}
	}
	old := n.reg.Snapshot()
	if c := n.reg.ReplaceMachineInc(peer, inc, in); len(c) > 0 {
		n.w.trace("%s: alias conflict in frame from %s: %v", n.name, peer, c)
	}
	if cur := n.reg.Snapshot(); cur == old {
		return // nothing changed (snapshots are copy-on-write)
	}
	if before, after := aliasesOf(n.ownIn(old)), aliasesOf(n.own()); after != before {
		n.w.trace("%s: own aliases now %s", n.name, after)
		n.save()
		n.markDirty()
	}
	n.after(0, n.pump)
}

func aliasesOf(es []entity.Entity) string {
	s := ""
	for _, e := range es {
		s += string(e.ID) + "=" + e.Alias + " "
	}
	return s
}

// ---------------------------------------------------------------- SWIM (mesh/swim.go, gossip.go)

func (n *node) stateOf(name string) string {
	if v := n.mem[name]; v != nil {
		return v.state
	}
	return ""
}

// learn records a machine we were told about. A new one is persisted and dialled.
func (n *node) learn(name string) bool {
	if name == n.name || n.seeds[name] || n.byName(name) == nil {
		return false
	}
	n.seeds[name] = true
	n.w.topo = true
	return true
}

// merge is swimMerge.
func (n *node) merge(name, state string, inc uint64) bool {
	if name == n.name {
		if (state == stateSuspect || state == stateDead) && inc >= n.inc {
			return n.refute(inc)
		}
		return false
	}
	cur := n.mem[name]
	if cur == nil {
		if state != stateAlive {
			return false // dead or left machines are never learned from hearsay
		}
		n.mem[name] = &swimMem{state: state, inc: inc, since: n.w.now}
		n.w.trace("%s: %s %s inc %d", n.name, name, state, inc)
		return true
	}
	if inc < cur.inc || (inc == cur.inc && rank(state) <= rank(cur.state)) {
		return false
	}
	cur.state, cur.inc, cur.since = state, inc, n.w.now
	n.w.trace("%s: %s %s inc %d", n.name, name, state, inc)
	if state == stateDead {
		n.reg.MarkMachine(name, entity.StatusUnreachable)
	}
	return true
}

func (n *node) refute(seen uint64) bool {
	if n.inc > seen {
		return false
	}
	n.inc = seen + 1
	n.w.trace("%s: refutes at inc %d", n.name, n.inc)
	n.broadcastGossip()
	return true
}

type member struct {
	name, state string
	inc         uint64
}

type gossip struct {
	self    string
	inc     uint64
	members []member
}

func (n *node) gossipBody() gossip {
	g := gossip{self: n.name, inc: n.inc}
	for _, name := range sortedKeys(n.seeds) {
		st, inc := stateAlive, uint64(0)
		if v := n.mem[name]; v != nil {
			st, inc = v.state, v.inc
		}
		g.members = append(g.members, member{name, st, inc})
	}
	return g
}

func (n *node) sendGossip(o *node) {
	g := n.gossipBody()
	from := n.name
	n.w.send(n, o, "gossip", func() { o.handleGossip(from, g) })
}

func (n *node) broadcastGossip() {
	for _, o := range n.linkedPeers() {
		n.sendGossip(o)
	}
}

// handleGossip: the sender speaks for itself first-hand; others are hearsay.
func (n *node) handleGossip(peer string, g gossip) {
	changed := n.learn(peer)
	changed = n.merge(peer, stateAlive, g.inc) || changed
	for _, mb := range g.members {
		if mb.name == peer {
			continue
		}
		if mb.state == stateAlive || mb.state == stateSuspect {
			changed = n.learn(mb.name) || changed
		}
		changed = n.merge(mb.name, mb.state, mb.inc) || changed
	}
	if changed {
		n.broadcastGossip()
	}
}

// probeTick is one swimLoop tick: expire suspicions, then probe the next member.
func (n *node) probeTick() {
	w := n.w
	timeout := suspicionTimeout(len(n.mem) + 1)
	died := false
	for _, name := range sortedKeys(n.mem) {
		v := n.mem[name]
		if v.state == stateSuspect && w.now-v.since >= timeout {
			v.state, v.since = stateDead, w.now
			w.trace("%s: %s dead", n.name, name)
			n.reg.MarkMachine(name, entity.StatusUnreachable)
			died = true
		}
	}
	if died {
		n.broadcastGossip()
	}
	if len(n.order) == 0 {
		for _, name := range sortedKeys(n.mem) {
			o := n.byName(name)
			if n.mem[name].state == stateDead && !w.linked[n.idx][o.idx] {
				continue
			}
			n.order = append(n.order, name)
		}
		w.rng.Shuffle(len(n.order), func(i, j int) { n.order[i], n.order[j] = n.order[j], n.order[i] })
	}
	if len(n.order) == 0 {
		return
	}
	target := n.order[0]
	n.order = n.order[1:]
	if n.probing[target] {
		return
	}
	n.probing[target] = true
	n.probeTarget(target)
}

type probeReply struct {
	ok  bool
	inc uint64
}

// answerProbe is handleProbe.
func (n *node) answerProbe(suspect bool, inc uint64) probeReply {
	if suspect && inc >= n.inc {
		n.refute(inc)
	}
	return probeReply{true, n.inc}
}

// probeTarget: directly, then through up to k others, then suspect it.
func (n *node) probeTarget(name string) {
	w := n.w
	v := n.mem[name]
	if v == nil {
		delete(n.probing, name)
		return
	}
	st, inc := v.state, v.inc
	suspect := st == stateSuspect || st == stateDead
	t := n.byName(name)
	finish := func() { delete(n.probing, name) }
	answered := func(r probeReply) {
		if n.merge(name, stateAlive, r.inc) {
			n.broadcastGossip()
		}
		finish()
	}
	giveUp := func() {
		if st == stateAlive && n.merge(name, stateSuspect, inc) {
			w.trace("%s: suspects %s", n.name, name)
			n.broadcastGossip()
		}
		finish()
	}
	indirect := func() {
		var via []*node
		for _, o := range n.linkedPeers() {
			if o != t && n.stateOf(o.name) == stateAlive {
				via = append(via, o)
			}
		}
		w.rng.Shuffle(len(via), func(i, j int) { via[i], via[j] = via[j], via[i] })
		if len(via) > probeK {
			via = via[:probeK]
		}
		if len(via) == 0 {
			giveUp()
			return
		}
		left, done := len(via), false
		for _, o := range via {
			helper := o
			n.call(helper, "probe_req", 2*probeTimeout, func(respond func(any)) {
				helper.probeFor(n, t, suspect, inc, respond)
			}, func(r any, ok bool) {
				if done {
					return
				}
				if pr, _ := r.(probeReply); ok && pr.ok {
					done = true
					answered(pr)
					return
				}
				if left--; left == 0 {
					done = true
					giveUp()
				}
			})
		}
	}
	if !w.linked[n.idx][t.idx] {
		indirect()
		return
	}
	n.call(t, "probe", probeTimeout, func(respond func(any)) {
		respond(t.answerProbe(suspect, inc))
	}, func(r any, ok bool) {
		if pr, _ := r.(probeReply); ok && pr.ok {
			answered(pr)
			return
		}
		indirect()
	})
}

// probeFor is handleProbeReq on a helper: probe the target for the asker.
func (n *node) probeFor(asker, target *node, suspect bool, inc uint64, respond func(any)) {
	if target == n {
		respond(probeReply{true, n.inc})
		return
	}
	if target == asker || !n.w.linked[n.idx][target.idx] {
		respond(probeReply{})
		return
	}
	n.call(target, "probe", probeTimeout, func(r2 func(any)) {
		r2(target.answerProbe(suspect, inc))
	}, func(r any, ok bool) {
		pr, _ := r.(probeReply)
		respond(probeReply{ok && pr.ok, pr.inc})
	})
}

// antiEntropy swaps full member tables with one random linked peer (P05-R9).
func (n *node) antiEntropy() {
	peers := n.linkedPeers()
	if len(peers) == 0 {
		return
	}
	o := peers[n.w.rng.IntN(len(peers))]
	g, from := n.gossipBody(), n.name
	n.call(o, "sync", 2*time.Second, func(respond func(any)) {
		o.handleGossip(from, g)
		respond(o.gossipBody())
	}, func(r any, ok bool) {
		if g2, isG := r.(gossip); ok && isG {
			n.handleGossip(o.name, g2)
		}
	})
}
