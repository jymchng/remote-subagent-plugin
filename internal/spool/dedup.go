package spool

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/maphash"
	"sort"
	"sync"
	"sync/atomic"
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
	mu      sync.RWMutex // read-held by every use of db, write-held by Close
	closed  bool

	// filter answers "never recorded" without reading the DB. nil until it covers the whole table.
	filter atomic.Pointer[idFilter]
	// rebuild, while Prune or the first load reads the table, is the filter that will replace it.
	// recMu makes the two consistent: a record is added to the filters and applied to the DB under its
	// read lock, so the reader of the table, which sets rebuild under the write lock, sees every record
	// that rebuild did not get.
	recMu   sync.RWMutex
	rebuild *idFilter
	pruneMu sync.Mutex // one rebuild at a time
}

// idFilter is a Bloom filter over the hashes of the recorded ids: 1 MiB, 0.1% false positives at 400,000
// ids. A false positive costs a read of the DB and never a wrong answer.
type idFilter struct{ bits [1 << 17]atomic.Uint64 }

func (f *idFilter) add(h uint64) {
	for i := 0; i < 4; i++ {
		b := uint32(h) + uint32(i)*uint32(h>>32|1)
		if w, m := &f.bits[b>>6&(1<<17-1)], uint64(1)<<(b&63); w.Load()&m == 0 {
			w.Or(m)
		}
	}
}

func (f *idFilter) has(h uint64) bool {
	for i := 0; i < 4; i++ {
		b := uint32(h) + uint32(i)*uint32(h>>32|1)
		if f.bits[b>>6&(1<<17-1)].Load()&(1<<(b&63)) == 0 {
			return false
		}
	}
	return true
}

var dedupSeed = maphash.MakeSeed()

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
	d := &Dedup{db: db, opts: opts}
	d.mu.RLock() // Close waits for the first load
	go func() {  // up to 100,000 records per machine: not on the way to a ready daemon
		defer d.mu.RUnlock()
		d.scan(nil)
	}()
	return d, nil
}

// scan reads the whole table into a new filter and then uses it. each, when set, sees every record and
// says whether it stays. The caller holds mu for reading.
func (d *Dedup) scan(each func(k, v []byte) bool) {
	d.pruneMu.Lock()
	defer d.pruneMu.Unlock()
	f := &idFilter{}
	d.recMu.Lock()
	d.rebuild = f
	it, err := d.db.NewIter(nil)
	d.recMu.Unlock()
	if err == nil {
		for ok := it.First(); ok; ok = it.Next() {
			if each == nil || each(it.Key(), it.Value()) {
				f.add(maphash.Bytes(dedupSeed, it.Key()))
			}
		}
		err = it.Close()
	}
	d.recMu.Lock()
	d.rebuild = nil
	if err == nil {
		d.filter.Store(f)
	}
	d.recMu.Unlock()
}

// record applies b, whose keys are ks, to the DB and the filters. With opts.Sync it returns before the
// fsync is done: the caller waits for it with b.SyncWait.
func (d *Dedup) record(b *pebble.Batch, opts *pebble.WriteOptions, hs ...uint64) error {
	d.recMu.RLock()
	defer d.recMu.RUnlock()
	for _, f := range []*idFilter{d.filter.Load(), d.rebuild} {
		if f != nil {
			for _, h := range hs {
				f.add(h)
			}
		}
	}
	if opts.Sync {
		return d.db.ApplyNoSyncWait(b, opts)
	}
	return b.Commit(opts)
}

// Delivered reports, for each id, whether it has been delivered. Unlike Begin it records nothing: a
// "seen" record changes no answer (seen and new both mean deliver), so the owner of a batch asks
// once for all of it and writes one record, DoneMany's, after the delivery.
func (d *Dedup) Delivered(senderMachine string, msgIDs []string) ([]bool, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return nil, ErrDedupClosed
	}
	out := make([]bool, len(msgIDs))
	found := false
	k := make([]byte, 0, 128)
	for i, id := range msgIDs {
		k = append(append(append(k[:0], senderMachine...), 0), id...)
		if f := d.filter.Load(); f != nil && !f.has(maphash.Bytes(dedupSeed, k)) {
			continue
		}
		v, c, err := d.db.Get(k)
		if errors.Is(err, pebble.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[i] = len(v) > 0 && v[0] == 2
		found = found || out[i]
		c.Close()
	}
	if found {
		// The origin forgets a message that is answered as delivered, so the record behind the answer
		// must be on disk, and it is visible before its fsync is done. Syncing an empty log entry
		// waits for everything written before it.
		if err := d.db.LogData(nil, pebble.Sync); err != nil {
			return nil, err
		}
	}
	return out, nil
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

func stripeOf(k []byte) uint32 {
	h := uint32(2166136261) // FNV-1a
	for _, c := range k {
		h = (h ^ uint32(c)) * 16777619
	}
	return h % uint32(len(Dedup{}.stripes))
}

// Begin records msgID from senderMachine as seen if it is new (not synced: see below).
func (d *Dedup) Begin(senderMachine, msgID string) (DedupState, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return 0, ErrDedupClosed
	}
	k := dKey(senderMachine, msgID)
	m := &d.stripes[stripeOf(k)]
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
	b := d.db.NewBatch()
	defer b.Close()
	if err := b.Set(k, dVal(1, d.opts.Now()), nil); err != nil {
		return 0, err
	}
	if err := d.record(b, pebble.NoSync, maphash.Bytes(dedupSeed, k)); err != nil {
		return 0, err
	}
	return DedupNew, nil
}

// Done marks msgID delivered (durable). It also records ids it has never seen.
func (d *Dedup) Done(senderMachine, msgID string) error {
	return d.DoneMany(senderMachine, []string{msgID})
}

// DoneMany marks every id from senderMachine delivered with one synced write: the group commit
// of a batch of deliveries. It locks the ids' stripes in index order, so two calls never deadlock, and
// only until the write is visible: nobody waits for another batch's fsync.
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
	val := dVal(2, d.opts.Now())
	hs := make([]uint64, len(msgIDs))
	k := make([]byte, 0, 128)
	for i, id := range msgIDs {
		k = append(append(append(k[:0], senderMachine...), 0), id...)
		hs[i] = maphash.Bytes(dedupSeed, k)
		held[stripeOf(k)] = true
		if err := b.Set(k, val, nil); err != nil {
			return err
		}
	}
	for i := range held {
		if held[i] {
			d.stripes[i].Lock()
		}
	}
	err := d.record(b, pebble.Sync, hs...)
	for i := range held {
		if held[i] {
			d.stripes[i].Unlock()
		}
	}
	if err != nil {
		return err
	}
	if err := b.SyncWait(); err != nil {
		fatalf("pebble: fatal commit error: %v", err)
	}
	return nil
}

// Prune drops entries older than the window, then the oldest entries of any sender holding
// more than MaxPerSender. Deliveries go on meanwhile. An id deleted here can at the same moment be
// recorded again only if it was not recorded as delivered (Delivered would have said so), so only
// records that say "delivered" are deleted unseen; the others are read again under their stripe.
func (d *Dedup) Prune(now time.Time) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return
	}
	type ent struct {
		key  string
		t    int64
		seen bool
	}
	cutoff := now.Add(-d.opts.Window).UnixNano()
	drop := map[string][]ent{} // by sender; its survivors are in by
	by := map[string][]ent{}
	d.scan(func(k, v []byte) bool {
		if len(v) != 9 {
			return true
		}
		sender, _, _ := bytes.Cut(k, []byte{0})
		e := ent{string(k), int64(binary.BigEndian.Uint64(v[1:])), v[0] != 2}
		if e.t < cutoff {
			drop[string(sender)] = append(drop[string(sender)], e)
			return false
		}
		by[string(sender)] = append(by[string(sender)], e)
		return true
	})
	for sender, es := range by {
		if len(es) > d.opts.MaxPerSender {
			sort.Slice(es, func(i, j int) bool { return es[i].t > es[j].t }) // newest first
			drop[sender] = append(drop[sender], es[d.opts.MaxPerSender:]...)
		}
	}
	b := d.db.NewBatch()
	defer b.Close()
	for _, es := range drop {
		for _, e := range es {
			if e.seen {
				d.dropSeen([]byte(e.key))
			} else {
				_ = b.Delete([]byte(e.key), nil)
			}
		}
	}
	if b.Count() > 0 {
		_ = b.Commit(pebble.Sync)
	}
}

// dropSeen deletes k unless it has become a "delivered" record.
func (d *Dedup) dropSeen(k []byte) {
	m := &d.stripes[stripeOf(k)]
	m.Lock()
	defer m.Unlock()
	v, c, err := d.db.Get(k)
	if err != nil {
		return
	}
	delivered := len(v) > 0 && v[0] == 2
	c.Close()
	if !delivered {
		_ = d.db.Delete(k, pebble.NoSync)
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
