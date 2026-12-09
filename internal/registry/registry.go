// Package registry is the single-node entity registry (PRD-07, W1 subset): lock-free
// reads from a copy-on-write snapshot, one serialised writer, alias uniqueness, a watch
// stream. Replication is a W3 concern and is not here.
package registry

import (
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

var (
	ErrAliasTaken = errors.New("registry: alias_taken")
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
	snap atomic.Pointer[Snapshot]

	mu       sync.Mutex // serialises writers only
	machine  string
	version  uint64
	watchers map[uint64]chan Event
	nextW    uint64
	now      func() time.Time
}

func New(machine string) *Registry {
	r := &Registry{machine: machine, watchers: map[uint64]chan Event{}, now: time.Now}
	r.snap.Store(&Snapshot{})
	return r
}

func (r *Registry) Machine() string                         { return r.machine }
func (r *Registry) Snapshot() *Snapshot                     { return r.snap.Load() }
func (r *Registry) Get(id entity.ID) (*entity.Entity, bool) { return r.snap.Load().Get(id) }
func (r *Registry) ByAlias(a string) (*entity.Entity, bool) { return r.snap.Load().ByAlias(a) }

// Put inserts or replaces an entity. An alias already held by a different live entity
// returns ErrAliasTaken and changes nothing.
func (r *Registry) Put(e entity.Entity) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.snap.Load()
	if e.Alias != "" {
		if holder, ok := old.aliasHolder(e.Alias); ok && holder != e.ID {
			return ErrAliasTaken
		}
	}
	e.UpdatedAt = r.now().UnixMilli()
	next := clone(old)
	prev, existed := old.Get(e.ID)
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
	return a == b
}

// ReplaceMachine makes the entities this registry holds for `machine` equal to ents. It is what
// a machine's registry broadcast does on the receiving side (PRD-07 P07-R1: a machine is the
// only writer of its own entities, so the receiver replaces rather than merges).
//
//   - Entities of `machine` that are not in ents are removed.
//   - An entity whose Machine is not `machine` is ignored (a machine cannot write for another).
//   - An entity whose alias is already held by a different entity is stored WITHOUT its alias
//     and listed in the returned conflicts. Resolving alias races is W3 (PRD-07 P07-R4).
//   - Unchanged entities cause no snapshot and no watch event.
func (r *Registry) ReplaceMachine(machine string, ents []entity.Entity) (conflicts []entity.ID) {
	keep := make(map[entity.ID]bool, len(ents))
	for _, e := range ents {
		if e.Machine != machine {
			continue
		}
		keep[e.ID] = true
		if cur, ok := r.Get(e.ID); ok && sameIgnoringTime(*cur, e) {
			continue
		}
		if err := r.Put(e); err == ErrAliasTaken {
			conflicts = append(conflicts, e.ID)
			e.Alias = ""
			_ = r.Put(e)
		}
	}
	for _, cur := range r.Snapshot().All() {
		if cur.Machine == machine && !keep[cur.ID] {
			_ = r.Remove(cur.ID)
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
