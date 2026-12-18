package sim

import (
	"fmt"
	"sort"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

type pair struct{ from, to entity.ID }

// oracle is what the clients and the stub receivers saw, independent of any node's state.
type oracle struct {
	order       map[pair][]string // acknowledged msg_ids per pair, in acceptance order
	lastSeq     map[pair]uint64   // the spool's per-pair Seq must keep growing, restarts included
	body        map[string]string // msg_id -> body the client sent
	pairOf      map[string]pair   // msg_id -> pair
	seen        map[string]int    // msg_id -> times the stub receiver got it
	firstSeen   map[pair][]string // per pair, msg_ids in the order first observed
	crashWindow map[string]bool   // a crash hit between local delivery and dedup Done
	dropped     map[string]bool   // dropped by the sender as unknown_destination
}

func (o *oracle) init() {
	o.order, o.lastSeq = map[pair][]string{}, map[pair]uint64{}
	o.body, o.pairOf, o.seen = map[string]string{}, map[string]pair{}, map[string]int{}
	o.firstSeen, o.crashWindow, o.dropped = map[pair][]string{}, map[string]bool{}, map[string]bool{}
}

func (o *oracle) acked(from, to entity.ID, msgID, body string, seq uint64, w *world) {
	p := pair{from, to}
	if seq <= o.lastSeq[p] {
		w.violate("spool: per-pair seq for %s->%s went from %d to %d", from, to, o.lastSeq[p], seq)
	}
	o.lastSeq[p] = seq
	o.order[p] = append(o.order[p], msgID)
	o.body[msgID], o.pairOf[msgID] = body, p
	w.stats.Acked++
}

func (o *oracle) observe(from, to entity.ID, msgID, body string, w *world) {
	p, ok := o.pairOf[msgID]
	if !ok {
		w.violate("delivery: %s observed at %s but never acknowledged to a client", msgID, to)
		return
	}
	if p != (pair{from, to}) {
		w.violate("delivery: %s observed as %s->%s, sent as %s->%s", msgID, from, to, p.from, p.to)
	}
	if body != o.body[msgID] {
		w.violate("delivery: %s body changed in transit: %q != %q", msgID, body, o.body[msgID])
	}
	o.seen[msgID]++
	w.stats.Observed++
	if o.seen[msgID] == 1 {
		o.firstSeen[p] = append(o.firstSeen[p], msgID)
		return
	}
	w.stats.Duplicates++
}

// checkSettled runs at the end of the settle phase, when every node is up and nothing is faulty.
func (w *world) checkSettled() {
	if len(w.liveNodes()) != len(w.nodes) {
		w.violate("settle: not every node is up")
		return
	}
	if w.stats.HealConverge < 0 {
		w.violate("membership: after the heal the live nodes never all saw each other alive within %v", w.cfg.SettlePhase)
	}
	w.checkDelivery()
	w.checkRegistry()
	w.trace("settled: acked=%d observed=%d dups=%d crashwin=%d heal=%v",
		w.stats.Acked, w.stats.Observed, w.stats.Duplicates, len(w.or.crashWindow), w.stats.HealConverge)
}

// checkDelivery: at least once, per-pair order, exactly once outside crash windows, spools empty.
func (w *world) checkDelivery() {
	o := &w.or
	w.stats.CrashWindows = len(o.crashWindow)
	pairs := make([]pair, 0, len(o.order))
	for p := range o.order {
		pairs = append(pairs, p)
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].from != pairs[j].from {
			return pairs[i].from < pairs[j].from
		}
		return pairs[i].to < pairs[j].to
	})
	for _, p := range pairs {
		var want []string
		for _, id := range o.order[p] {
			if o.dropped[id] {
				w.violate("delivery: %s to a live session was dropped as unknown_destination", id)
				continue
			}
			want = append(want, id)
			switch n := o.seen[id]; {
			case n == 0:
				w.violate("delivery: acknowledged %s (%s->%s) never observed", id, p.from, p.to)
			case n > 1 && !o.crashWindow[id]:
				w.violate("delivery: %s observed %d times outside a crash window", id, n)
			}
		}
		got := o.firstSeen[p]
		if fmt.Sprint(got) != fmt.Sprint(want) && len(got) == len(want) {
			w.violate("delivery: %s->%s observed out of order: %v, accepted as %v", p.from, p.to, got, want)
		} else if len(got) == len(want) {
			continue
		} else {
			// some never arrived (reported above); the ones that did must still be in order
			idx := map[string]int{}
			for i, id := range want {
				idx[id] = i
			}
			last := -1
			for _, id := range got {
				if idx[id] < last {
					w.violate("delivery: %s->%s observed out of order: %v, accepted as %v", p.from, p.to, got, want)
					break
				}
				last = idx[id]
			}
		}
	}
	for _, n := range w.nodes {
		if d := n.sp.Dests(); len(d) > 0 {
			w.violate("delivery: %s still has messages queued after the settle phase for %v", n.name, d)
		}
	}
}

// norm is an entity without the fields that are only versions or local clocks.
func norm(e entity.Entity) entity.Entity {
	e.UpdatedAt, e.Ver, e.Incarnation = 0, 0, 0
	return e
}

// checkRegistry: every replica of a machine's entities equals the owner's own view, and no alias
// has two holders anywhere.
func (w *world) checkRegistry() {
	truth := map[string][]entity.Entity{}
	holders := map[string][]entity.ID{}
	for _, n := range w.nodes {
		for _, e := range n.own() {
			truth[n.name] = append(truth[n.name], norm(e))
			if e.Alias != "" {
				holders[e.Alias] = append(holders[e.Alias], e.ID)
			}
		}
	}
	for _, a := range sortedKeys(holders) {
		if len(holders[a]) > 1 {
			w.violate("registry: alias %q has %d live holders: %v", a, len(holders[a]), holders[a])
		}
	}
	for _, n := range w.nodes {
		got := map[string][]entity.Entity{}
		byAlias := map[string]entity.ID{}
		for _, e := range n.reg.Snapshot().All() {
			got[e.Machine] = append(got[e.Machine], norm(*e))
			if e.Alias == "" {
				continue
			}
			if prev, dup := byAlias[e.Alias]; dup {
				w.violate("registry: on %s alias %q is held by both %s and %s", n.name, e.Alias, prev, e.ID)
			}
			byAlias[e.Alias] = e.ID
		}
		for _, owner := range w.nodes {
			if owner == n {
				continue
			}
			if a, b := fmt.Sprintf("%+v", got[owner.name]), fmt.Sprintf("%+v", truth[owner.name]); a != b {
				w.violate("registry: %s's replica of %s has not converged:\n    replica %s\n    owner   %s", n.name, owner.name, a, b)
			}
		}
		for m := range got {
			if n.byName(m) == nil {
				w.violate("registry: %s holds entities of unknown machine %q", n.name, m)
			}
		}
	}
	// the deterministic part of the registry state goes into the trace
	for _, n := range w.nodes {
		s := ""
		for _, e := range n.reg.Snapshot().All() {
			s += fmt.Sprintf("%s=%s/%s ", e.ID, e.Alias, e.Status)
		}
		w.trace("registry %s: %s", n.name, s)
	}
}
