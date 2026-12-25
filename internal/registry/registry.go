// Package registry is the single-node entity registry (PRD-07, W1 subset): lock-free
// reads from a copy-on-write snapshot, one serialised writer, alias uniqueness, a watch
// stream. Replication is a W3 concern and is not here.
package registry

import (
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

var (
	ErrAliasTaken = errors.New("registry: alias_taken")
	ErrTombstoned = errors.New("registry: entity was removed (tombstone)")
	ErrNotFound   = errors.New("registry: not found")
)

// Snapshot is immutable. Never modify it; call Registry.Snapshot() again after a change.
//
// Storage is 256 buckets per index. A write copies the bucket array (256 pointers) and the
// touched buckets only, so publication costs O(n/256), not O(n) (PRD-07 P07-R3).
type Snapshot struct {
	ids     [nShards]*idShard
	aliases [nShards]*aliasShard
	n       int
	Version uint64
}

const nShards = 256

type idShard struct{ m map[entity.ID]*entity.Entity }
type aliasShard struct{ m map[string]entity.ID }

func hash(s string) uint8 { // FNV-1a folded to one byte
	h := uint32(2166136261)
	for i := 0; i < len(s); i++ {
		h = (h ^ uint32(s[i])) * 16777619
	}
	return uint8(h ^ h>>8 ^ h>>16 ^ h>>24)
}

func (s *Snapshot) Get(id entity.ID) (*entity.Entity, bool) {
	sh := s.ids[hash(string(id))]
	if sh == nil {
		return nil, false
	}
	e, ok := sh.m[id]
	return e, ok
}

func (s *Snapshot) aliasHolder(alias string) (entity.ID, bool) {
	sh := s.aliases[hash(alias)]
	if sh == nil {
		return "", false
	}
	id, ok := sh.m[alias]
	return id, ok
}

// Follow is Get for an address: when the session has moved, the entity it is now. A session whose new entity has not
// arrived here yet is returned as what it left behind.
func (s *Snapshot) Follow(id entity.ID) (*entity.Entity, bool) {
	e, ok := s.Get(id)
	for range 16 { // moves there and back leave no loop; this is for frames that arrive out of order
		if !ok || e.MovedTo() == "" {
			break
		}
		next, have := s.Get(e.MovedTo())
		if !have {
			break
		}
		e = next
	}
	return e, ok
}

func (s *Snapshot) ByAlias(alias string) (*entity.Entity, bool) {
	id, ok := s.aliasHolder(alias)
	if !ok {
		return nil, false
	}
	return s.Get(id)
}

func (s *Snapshot) Len() int { return s.n }

// All returns entities sorted by ID. It allocates; use it for listings, not hot paths.
func (s *Snapshot) All() []*entity.Entity {
	out := make([]*entity.Entity, 0, s.n)
	for _, sh := range s.ids {
		if sh == nil {
			continue
		}
		for _, e := range sh.m {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// EventKind says what changed.
type EventKind int

const (
	Added EventKind = iota
	Updated
	Removed
)

type Event struct {
	Kind   EventKind
	Entity entity.Entity // copy; for Removed it is the last known value
}

// Registry owns the snapshot. Reads (Snapshot, Get, ByAlias) are lock-free.
type Registry struct {
	snap    atomic.Pointer[Snapshot]
	digestC atomic.Pointer[digestCache] // see digests

	groupMu  sync.Mutex // serialises changes to this machine's group records; taken before mu
	mu       sync.Mutex // serialises writers only
	machine  string
	version  uint64
	watchers map[uint64]chan Event
	nextW    uint64
	now      func() time.Time
	clk      hlc

	// Tombstones (PRD-07 P07-R7): a removed entity's last version, kept for TombstoneTTL so a
	// late registry frame that still lists it cannot bring it back. Guarded by mu.
	tombs        map[entity.ID]tomb
	TombstoneTTL time.Duration

	// inc is this machine's incarnation (see New and Load): a restarted daemon announces a higher
	// one than its previous run. peerInc is the highest one seen per machine
	// (P07-R8). Guarded by mu.
	inc     uint64
	peerInc map[string]uint64

	// OnAliasRenamed, when set, is told (after the change is published) that an entity THIS machine
	// owns lost an alias race and was renamed, so its session can be told. Set before use.
	OnAliasRenamed func(e entity.Entity, oldAlias string)
}

type tomb struct {
	ver int64     // UpdatedAt of the removed entity; only a strictly newer version revives it
	at  time.Time // when it was removed, for pruning
}

// DefaultTombstoneTTL is how long a tombstone is kept (P07-R7).
const DefaultTombstoneTTL = 24 * time.Hour

func New(machine string) *Registry {
	r := &Registry{machine: machine, watchers: map[uint64]chan Event{}, now: time.Now,
		tombs: map[entity.ID]tomb{}, TombstoneTTL: DefaultTombstoneTTL, peerInc: map[string]uint64{}}
	// Incarnation starts at the start time in milliseconds, so a daemon that lost its registry.db
	// still announces a higher one than its previous run did; Load raises it to at least saved+1.
	r.inc = uint64(time.Now().UnixMilli())
	r.snap.Store(&Snapshot{})
	return r
}

func (r *Registry) Machine() string     { return r.machine }
func (r *Registry) Snapshot() *Snapshot { return r.snap.Load() }

// Get and ByAlias are on the path of every message: keep them free of bookkeeping (see
// SampleLookups).
func (r *Registry) Get(id entity.ID) (*entity.Entity, bool) { return r.snap.Load().Get(id) }
func (r *Registry) ByAlias(a string) (*entity.Entity, bool) { return r.snap.Load().ByAlias(a) }

// Put inserts or replaces an entity. An alias already held by a different live entity
// returns ErrAliasTaken and changes nothing.
func (r *Registry) Put(e entity.Entity) error { return r.put(e, false) }

// put is Put. A replica is an entity another machine owns and announced: it keeps the owner's
// UpdatedAt (its version, which tombstones compare against) and may not revive a tombstoned entity
// unless it is strictly newer.
func (r *Registry) put(e entity.Entity, replica bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if replica {
		if t, dead := r.tombs[e.ID]; dead && verOf(e) <= t.ver {
			return ErrTombstoned
		}
		r.clk.observe(e.AliasAt, r.now())
	}
	old := r.snap.Load()
	if e.Alias != "" {
		if holder, ok := old.aliasHolder(e.Alias); ok && holder != e.ID {
			return ErrAliasTaken
		}
	}
	if !replica || e.UpdatedAt == 0 {
		e.UpdatedAt = r.now().UnixMilli()
	}
	if !replica && e.Machine == r.machine {
		// the owner's write: stamp it with the hybrid clock, which never goes backwards even when the
		// wall clock does, so a tombstone made earlier cannot hide this version (P07-R5, R7)
		e.Ver = r.clk.now(r.now())
		e.Incarnation = r.inc
	} else if e.Ver != 0 {
		r.clk.observe(e.Ver, r.now())
	}
	delete(r.tombs, e.ID)
	next := clone(old)
	prev, existed := old.Get(e.ID)
	switch {
	case e.Alias == "":
		e.AliasAt = 0
	case existed && prev.Alias == e.Alias && e.AliasAt == 0:
		e.AliasAt = prev.AliasAt
	case e.AliasAt == 0:
		e.AliasAt = r.clk.now(r.now())
	}
	if existed && prev.Alias != "" && prev.Alias != e.Alias {
		next.delAlias(prev.Alias)
	}
	cp := e
	next.setID(e.ID, &cp, existed)
	if e.Alias != "" {
		next.setAlias(e.Alias, e.ID)
	}
	r.publish(next)
	kind := Added
	if existed {
		kind = Updated
	}
	r.notify(Event{Kind: kind, Entity: e})
	return nil
}

// Update applies fn to a copy of the entity and stores the result.
func (r *Registry) Update(id entity.ID, fn func(*entity.Entity)) error {
	cur, ok := r.Get(id)
	if !ok {
		return ErrNotFound
	}
	e := *cur
	fn(&e)
	return r.Put(e)
}

func (r *Registry) SetStatus(id entity.ID, st entity.Status) error {
	return r.Update(id, func(e *entity.Entity) { e.Status = st })
}

func (r *Registry) Remove(id entity.ID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.snap.Load()
	prev, ok := old.Get(id)
	if !ok {
		return ErrNotFound
	}
	r.tombs[id] = tomb{ver: verOf(*prev), at: r.now()}
	next := clone(old)
	next.delID(id)
	if prev.Alias != "" {
		if h, _ := next.aliasHolder(prev.Alias); h == id {
			next.delAlias(prev.Alias)
		}
	}
	r.publish(next)
	r.notify(Event{Kind: Removed, Entity: *prev})
	return nil
}

// ReserveAlias claims an alias for an ID that will be Put later (spawn path). It is
// released by Release, or replaced by the Put that uses it. Single-node: no quorum.
func (r *Registry) ReserveAlias(alias string, id entity.ID) error {
	if err := entity.ValidAlias(alias); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.snap.Load()
	if holder, ok := old.aliasHolder(alias); ok && holder != id {
		return ErrAliasTaken
	}
	next := clone(old)
	next.setAlias(alias, id)
	r.publish(next)
	return nil
}

func (r *Registry) ReleaseAlias(alias string, id entity.ID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.snap.Load()
	if h, _ := old.aliasHolder(alias); h != id {
		return
	}
	if _, live := old.Get(id); live {
		return // a real entity owns it now
	}
	next := clone(old)
	next.delAlias(alias)
	r.publish(next)
}

// Watch returns a channel of changes. It is buffered; a watcher that falls behind has
// events dropped and receives a Resync marker via the dropped counter, so it should re-read
// Snapshot. cancel must be called to release it.
func (r *Registry) Watch() (events <-chan Event, cancel func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch := make(chan Event, 256)
	id := r.nextW
	r.nextW++
	r.watchers[id] = ch
	return ch, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if c, ok := r.watchers[id]; ok {
			delete(r.watchers, id)
			close(c)
		}
	}
}

func (r *Registry) publish(next *Snapshot) {
	r.version++
	next.Version = r.version
	r.snap.Store(next)
}

func (r *Registry) notify(ev Event) {
	for _, ch := range r.watchers {
		select {
		case ch <- ev:
		default: // slow watcher: drop; it must re-read the snapshot
		}
	}
}

// clone copies the two 256-pointer arrays. Buckets are shared with the old snapshot until
// a mutator below replaces the one it touches (copy on write per bucket).
func clone(s *Snapshot) *Snapshot {
	n := *s
	return &n
}

func (s *Snapshot) setID(id entity.ID, e *entity.Entity, existed bool) {
	h := hash(string(id))
	old := s.ids[h]
	m := make(map[entity.ID]*entity.Entity, bucketLen(old)+1)
	if old != nil {
		for k, v := range old.m {
			m[k] = v
		}
	}
	m[id] = e
	s.ids[h] = &idShard{m}
	if !existed {
		s.n++
	}
}

func (s *Snapshot) delID(id entity.ID) {
	h := hash(string(id))
	old := s.ids[h]
	if old == nil {
		return
	}
	m := make(map[entity.ID]*entity.Entity, len(old.m))
	for k, v := range old.m {
		if k != id {
			m[k] = v
		}
	}
	s.ids[h] = &idShard{m}
	s.n--
}

func (s *Snapshot) setAlias(a string, id entity.ID) {
	h := hash(a)
	old := s.aliases[h]
	m := make(map[string]entity.ID, aliasBucketLen(old)+1)
	if old != nil {
		for k, v := range old.m {
			m[k] = v
		}
	}
	m[a] = id
	s.aliases[h] = &aliasShard{m}
}

func (s *Snapshot) delAlias(a string) {
	h := hash(a)
	old := s.aliases[h]
	if old == nil {
		return
	}
	m := make(map[string]entity.ID, len(old.m))
	for k, v := range old.m {
		if k != a {
			m[k] = v
		}
	}
	s.aliases[h] = &aliasShard{m}
}

func bucketLen(b *idShard) int {
	if b == nil {
		return 0
	}
	return len(b.m)
}

func aliasBucketLen(b *aliasShard) int {
	if b == nil {
		return 0
	}
	return len(b.m)
}

// sameIgnoringTime reports whether two records differ at most in UpdatedAt, so a machine that
// re-sends its whole entity set does not cause a snapshot and a watch event per entity.
func sameIgnoringTime(a, b entity.Entity) bool {
	a.UpdatedAt, b.UpdatedAt = 0, 0
	a.Ver, b.Ver = 0, 0
	if b.AliasAt == 0 { // b is the incoming copy; an unstamped claim is stamped on arrival
		a.AliasAt = 0
	}
	return a == b
}

// ReplaceMachine makes the entities this registry holds for `machine` equal to ents. It is what
// a machine's registry broadcast does on the receiving side (PRD-07 P07-R1: a machine is the
// only writer of its own entities, so the receiver replaces rather than merges).
//
//   - Entities of `machine` that are not in ents are removed.
//   - An entity whose Machine is not `machine` is ignored (a machine cannot write for another).
//   - An entity whose alias is already held by a different entity is an alias race. Every machine
//     picks the same winner: the earlier claim (AliasAt), the smaller ID on a tie. The loser keeps
//     living without the alias and is listed in the returned conflicts. When the loser is an
//     entity of THIS machine it really loses the alias, so it stops announcing it.
//   - Unchanged entities cause no snapshot and no watch event.
func (r *Registry) ReplaceMachine(machine string, ents []entity.Entity) (conflicts []entity.ID) {
	return r.ReplaceMachineInc(machine, 0, ents)
}

// ReplaceMachineInc is ReplaceMachine for a frame that states the sender's incarnation (0 = not
// stated: the highest Incarnation among its entities is used). A frame from a LOWER incarnation
// than one already seen is a leftover of the machine's previous run and is ignored; a higher one
// supersedes (P07-R8).
func (r *Registry) ReplaceMachineInc(machine string, inc uint64, ents []entity.Entity) (conflicts []entity.ID) {
	if inc == 0 {
		for _, e := range ents {
			if e.Machine == machine && e.Incarnation > inc {
				inc = e.Incarnation
			}
		}
	}
	if inc != 0 {
		r.mu.Lock()
		if inc < r.peerInc[machine] {
			r.mu.Unlock()
			return nil
		}
		r.peerInc[machine] = inc
		r.mu.Unlock()
	}
	keep := make(map[entity.ID]bool, len(ents))
	for _, e := range ents {
		if e.Machine == machine {
			keep[e.ID] = true
		}
	}
	// Stale entities of this machine go FIRST: its latest announcement wins over its own earlier
	// ones, so a new incarnation (P04-R8, after --replace) is not out-raced for its alias by the
	// orphan it replaces.
	for _, cur := range r.Snapshot().All() {
		if cur.Machine == machine && !keep[cur.ID] {
			_ = r.Remove(cur.ID)
		}
	}
	for _, e := range ents {
		if e.Machine != machine {
			continue
		}
		if cur, ok := r.Get(e.ID); ok && sameIgnoringTime(*cur, e) {
			r.adoptVersion(e) // same content, newer stamp: keep the owner's version so digests agree
			continue
		}
		if e.Alias != "" && e.AliasAt == 0 {
			e.AliasAt = r.stamp() // an unstamped claim counts from its arrival
		}
		if err := r.put(e, true); err == ErrAliasTaken {
			if holder, ok := r.ByAlias(e.Alias); ok && aliasWins(e, *holder) {
				h := *holder
				old := h.Alias
				h.Alias, h.AliasAt = "", 0
				renamed := false
				if h.Machine == r.machine {
					// the loser is ours: it keeps a usable name, <alias>-<4hex> (P07-R4), and its
					// session is told. A replica of someone else's loser just loses the alias here;
					// its owner renames it and the new name arrives with its next announcement.
					if na := r.freeRename(old, h.ID, e.ID); na != "" {
						h.Alias, renamed = na, true
					}
				}
				_ = r.put(h, h.Machine != r.machine) // the earlier claim wins; the holder is the loser
				conflicts = append(conflicts, h.ID)
				_ = r.put(e, true)
				if renamed && r.OnAliasRenamed != nil {
					if cur, ok := r.Get(h.ID); ok {
						r.OnAliasRenamed(*cur, old)
					}
				}
				continue
			}
			conflicts = append(conflicts, e.ID)
			e.Alias = ""
			_ = r.put(e, true)
		}
	}
	return conflicts
}

// MarkMachine sets the status of every entity owned by `machine` (for example Unreachable when
// the link to it dies, PRD-05 P05-R5, D14). The entities stay in the registry so messages to
// them can be queued.
func (r *Registry) MarkMachine(machine string, st entity.Status) {
	for _, cur := range r.Snapshot().All() {
		if cur.Machine == machine && cur.Status != st {
			_ = r.SetStatus(cur.ID, st)
		}
	}
}

// freeRename picks <alias>-<4hex> from the entity's own ID (two windows tried) that is valid and
// not held by anyone; "" if none is. winner is the entity that took the alias, never reused.
func (r *Registry) freeRename(alias string, id, winner entity.ID) string {
	_, short, _ := strings.Cut(string(id), "/")
	if len(short) < 8 {
		return ""
	}
	base := alias
	if len(base) > 32-5 {
		base = base[:32-5]
	}
	snap := r.snap.Load()
	for _, sfx := range []string{short[:4], short[4:8]} {
		c := base + "-" + sfx
		if entity.ValidAlias(c) != nil {
			continue
		}
		if h, taken := snap.aliasHolder(c); taken && h != id {
			continue
		}
		return c
	}
	return ""
}

// Observe pulls the hybrid clock up to a stamp another machine used (P07-R5).
func (r *Registry) Observe(stamp int64) {
	r.mu.Lock()
	r.clk.observe(stamp, r.now())
	r.mu.Unlock()
}

// aliasWins reports whether claim a beats claim b for the same alias: the earlier AliasAt, and on
// a tie the smaller ID, so every machine reaches the same answer.
func aliasWins(a, b entity.Entity) bool {
	if a.AliasAt != b.AliasAt {
		return a.AliasAt < b.AliasAt
	}
	return a.ID < b.ID
}

func (r *Registry) stamp() int64 { return r.clk.now(r.now()) }

// Stamp returns a fresh hybrid-clock stamp: later than anything this registry has seen, so a claim
// made with it loses to every claim it already knows of (P07-R5).
func (r *Registry) Stamp() int64 { return r.stamp() }

// Incarnation is this machine's incarnation (P07-R8).
func (r *Registry) Incarnation() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inc
}

// AliasHeld reports who holds an alias, including a reservation whose entity is not stored yet.
func (r *Registry) AliasHeld(alias string) (entity.ID, bool) { return r.snap.Load().aliasHolder(alias) }

// verOf is an entity's version for tombstone comparison. A frame from a build that sent no Ver
// falls back to its wall-clock UpdatedAt placed on the hybrid scale.
func verOf(e entity.Entity) int64 {
	if e.Ver != 0 {
		return e.Ver
	}
	return e.UpdatedAt << hlcShift
}

// PruneTombstones drops tombstones older than TombstoneTTL and returns how many it dropped.
func (r *Registry) PruneTombstones() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for id, t := range r.tombs {
		if r.now().Sub(t.at) > r.TombstoneTTL {
			delete(r.tombs, id)
			n++
		}
	}
	return n
}

// Tombstones is the number of removed entities currently remembered (tests, status).
func (r *Registry) Tombstones() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.tombs)
}

// adoptVersion records the owner's newer UpdatedAt on a replica whose content did not change. It
// publishes a snapshot but no watch event: nothing a reader sees is different, only the version
// that DigestOf and tombstones compare. An owner re-puts an entity (a refresh) without changing it
// all the time; without this, every such refresh would leave the replica's digest different for good.
func (r *Registry) adoptVersion(e entity.Entity) {
	if e.UpdatedAt == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.snap.Load()
	cur, ok := old.Get(e.ID)
	if !ok || cur.Machine == r.machine || cur.UpdatedAt >= e.UpdatedAt {
		return
	}
	next := clone(old)
	cp := *cur
	cp.UpdatedAt = e.UpdatedAt
	if e.Ver > cp.Ver {
		cp.Ver = e.Ver
	}
	next.setID(e.ID, &cp, true)
	r.publish(next)
}
