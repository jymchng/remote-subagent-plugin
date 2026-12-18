package spool

import (
	"encoding/binary"
	"errors"
	"hash/fnv"
	"sort"
	"sync"
	"time"

	"github.com/cockroachdb/pebble"
)

// DedupState is the receiver's view of a msg_id (PRD-09 P09-R4, two-phase seen -> delivered).
type DedupState int

const (
	// DedupNew: first sight, now durably recorded as seen. The caller may deliver.
	DedupNew DedupState = iota
	// DedupSeen: recorded but Done never confirmed. The caller may redeliver (the documented
	// crash window: at-least-once).
	DedupSeen
	// DedupDelivered: already delivered. The caller acks without redelivering.
	DedupDelivered
)

func (s DedupState) String() string {
	switch s {
	case DedupNew:
		return "new"
	case DedupSeen:
		return "seen"
	case DedupDelivered:
		return "delivered"
	}
	return "?"
}

var ErrDedupClosed = errors.New("spool: dedup closed")

type DedupOptions struct {
	Window       time.Duration // default 1h
	MaxPerSender int           // default 100,000
	Now          func() time.Time
}

// Dedup is the persistent receiver-side set of msg_ids.
type Dedup struct {
	db      *pebble.DB
	opts    DedupOptions
	stripes [64]sync.Mutex
	mu      sync.RWMutex // read-held by Begin/Done, write-held by Prune and Close
	closed  bool
}

// OpenDedup opens the dedup table in its own pebble DB at dir.
func OpenDedup(dir string, opts DedupOptions) (*Dedup, error) {
	if opts.Window <= 0 {
		opts.Window = time.Hour
	}
	if opts.MaxPerSender <= 0 {
		opts.MaxPerSender = 100000
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	db, err := pebble.Open(dir, pebbleOptions())
	if err != nil {
		return nil, err
	}
	return &Dedup{db: db, opts: opts}, nil
}

func dKey(sender, id string) []byte {
	b := make([]byte, 0, len(sender)+len(id)+1)
	b = append(b, sender...)
	b = append(b, 0)
	return append(b, id...)
}

func dVal(state byte, t time.Time) []byte {
	b := make([]byte, 9)
	b[0] = state
	binary.BigEndian.PutUint64(b[1:], uint64(t.UnixNano()))
	return b
}

func (d *Dedup) stripe(k []byte) *sync.Mutex {
	h := fnv.New32a()
	h.Write(k)
	return &d.stripes[h.Sum32()%uint32(len(d.stripes))]
}

// Begin records msgID from senderMachine as seen if it is new (not synced: see below).
func (d *Dedup) Begin(senderMachine, msgID string) (DedupState, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return 0, ErrDedupClosed
	}
	k := dKey(senderMachine, msgID)
	m := d.stripe(k)
	m.Lock()
	defer m.Unlock()
	v, c, err := d.db.Get(k)
	if err == nil {
		st := DedupSeen
		if len(v) > 0 && v[0] == 2 {
			st = DedupDelivered
		}
		c.Close()
		return st, nil
	}
	if !errors.Is(err, pebble.ErrNotFound) {
		return 0, err
	}
	// Not synced: a "seen" record that a power cut loses reads back as new, and the caller
	// treats new and seen alike (it delivers). Only Done's "delivered" stops a redelivery, so
	// only Done pays for an fsync.
	if err := d.db.Set(k, dVal(1, d.opts.Now()), pebble.NoSync); err != nil {
		return 0, err
	}
	return DedupNew, nil
}

// Done marks msgID delivered (durable). It also records ids it has never seen.
func (d *Dedup) Done(senderMachine, msgID string) error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return ErrDedupClosed
	}
	k := dKey(senderMachine, msgID)
	m := d.stripe(k)
	m.Lock()
	defer m.Unlock()
	return d.db.Set(k, dVal(2, d.opts.Now()), pebble.Sync)
}

// DoneMany marks every id from senderMachine delivered with one synced write: the group commit
// of a batch of deliveries. It locks the ids' stripes in index order, so two calls never deadlock.
func (d *Dedup) DoneMany(senderMachine string, msgIDs []string) error {
	if len(msgIDs) == 0 {
		return nil
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return ErrDedupClosed
	}
	var held [len(d.stripes)]bool
	b := d.db.NewBatch()
	defer b.Close()
	now := d.opts.Now()
	for _, id := range msgIDs {
		k := dKey(senderMachine, id)
		h := fnv.New32a()
		h.Write(k)
		held[h.Sum32()%uint32(len(d.stripes))] = true
		if err := b.Set(k, dVal(2, now), nil); err != nil {
			return err
		}
	}
	for i := range held {
		if held[i] {
			d.stripes[i].Lock()
			defer d.stripes[i].Unlock()
		}
	}
	return b.Commit(pebble.Sync)
}

// Prune drops entries older than the window, then the oldest entries of any sender holding
// more than MaxPerSender.
func (d *Dedup) Prune(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	it, err := d.db.NewIter(nil)
	if err != nil {
		return
	}
	type ent struct {
		key []byte
		t   int64
	}
	by := map[string][]ent{}
	for ok := it.First(); ok; ok = it.Next() {
		k := it.Key()
		v := it.Value()
		if len(v) != 9 {
			continue
		}
		i := 0
		for i < len(k) && k[i] != 0 {
			i++
		}
		by[string(k[:i])] = append(by[string(k[:i])], ent{append([]byte(nil), k...), int64(binary.BigEndian.Uint64(v[1:]))})
	}
	it.Close()
	cutoff := now.Add(-d.opts.Window).UnixNano()
	b := d.db.NewBatch()
	defer b.Close()
	for _, es := range by {
		sort.Slice(es, func(i, j int) bool { return es[i].t > es[j].t }) // newest first
		keep := 0
		for _, e := range es {
			if e.t < cutoff || keep >= d.opts.MaxPerSender {
				b.Delete(e.key, nil)
			} else {
				keep++
			}
		}
	}
	if b.Count() > 0 {
		_ = b.Commit(pebble.Sync)
	}
}

func (d *Dedup) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrDedupClosed
	}
	d.closed = true
	return d.db.Close()
}
