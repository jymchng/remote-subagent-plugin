package spool

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/bloom"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

var (
	ErrQueueFull  = errors.New("spool: queue_full")
	ErrDiskLow    = errors.New("spool: disk_low")
	ErrClosed     = errors.New("spool: closed")
	ErrBadMessage = errors.New("spool: bad message")
)

// Message is one queued line. Seq is assigned by Append per (From, Dest) pair.
// Enqueued is set by Append when zero.
type Message struct {
	MsgID    string
	Dest     entity.ID
	From     entity.ID
	Seq      uint64
	Line     []byte
	Hops     int
	Enqueued time.Time

	// set by Pending: where the record is stored and its size, so AckMany can delete it
	// without reading it back (Ref)
	gseq uint64
	size int64
}

// Ref names m for AckMany. A Message from Pending carries its storage position, which lets the
// delete skip reading the record back; a hand-made one is looked up as by Ack.
func (m Message) Ref() AckRef {
	return AckRef{Dest: m.Dest, MsgID: m.MsgID, gseq: m.gseq, size: m.size}
}

// Options configure a Spool. Zero values select the defaults of PRD-09 P09-R7/R12.
type Options struct {
	MaxPerDest      int    // messages per destination, default 10,000
	MaxBytesPerDest int64  // stored bytes per destination, default 256 MiB
	MinFreeDisk     uint64 // default 512 MiB; ErrDiskLow below it
	FreeDisk        func(dir string) (uint64, error)
	TTL             time.Duration // default 24h, used by Expire
	Now             func() time.Time
	MaxBatch        int // most ops committed under one fsync, default 4096
}

func (o *Options) fill() {
	if o.MaxPerDest <= 0 {
		o.MaxPerDest = 10000
	}
	if o.MaxBytesPerDest <= 0 {
		o.MaxBytesPerDest = 256 << 20
	}
	if o.MinFreeDisk == 0 {
		o.MinFreeDisk = 512 << 20
	}
	if o.FreeDisk == nil {
		o.FreeDisk = freeDisk
	}
	if o.TTL <= 0 {
		o.TTL = 24 * time.Hour
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.MaxBatch <= 0 {
		o.MaxBatch = 4096
	}
}

type DestStats struct {
	Depth     int
	Bytes     int64 // stored bytes (encoded values)
	OldestAge time.Duration
}

type Stats struct {
	Dests          map[entity.ID]DestStats
	TotalDepth     int
	TotalBytes     int64
	Appends        uint64
	Acks           uint64
	Expired        uint64
	Rejected       uint64
	Replayed       int           // messages found by the last Open
	ReplayDuration time.Duration // time Open spent rebuilding counters
}

// Key layout (single pebble DB):
//
//	'm' dest 0x00 gseq(8 BE)      -> encoded message       (prefix scan = one destination, arrival order)
//	'i' dest 0x00 msgID           -> gseq(8)               (Ack lookup, duplicate-append detection)
//	'q' from 0x00 dest            -> last seq(8)           (per-pair sequence, survives acks and restarts)
//
// gseq is a process-wide counter assigned by the single committer, so arrival order equals
// per-pair Seq order and Enqueued order.
const (
	pM = 'm'
	pI = 'i'
	pQ = 'q'
)

func mPrefix(dest entity.ID) []byte {
	b := make([]byte, 0, len(dest)+2)
	b = append(b, pM)
	b = append(b, dest...)
	return append(b, 0)
}

func mKey(dest entity.ID, g uint64) []byte {
	b := mPrefix(dest)
	return binary.BigEndian.AppendUint64(b, g)
}

func iKey(dest entity.ID, id string) []byte {
	b := make([]byte, 0, len(dest)+len(id)+2)
	b = append(b, pI)
	b = append(b, dest...)
	b = append(b, 0)
	return append(b, id...)
}

func qKey(from, dest entity.ID) []byte {
	b := make([]byte, 0, len(from)+len(dest)+2)
	b = append(b, pQ)
	b = append(b, from...)
	b = append(b, 0)
	return append(b, dest...)
}

// prefixEnd is the smallest key greater than every key with the given prefix (which ends in 0).
func prefixEnd(p []byte) []byte {
	e := append([]byte(nil), p...)
	e[len(e)-1]++
	return e
}

// encodedSize is len(encode(m)) without building it.
func encodedSize(m *Message) int {
	return 1 + 8 + 8 + 4 + 2 + 2 + len(m.MsgID) + len(m.From) + len(m.Line)
}

func encode(m *Message) []byte {
	b := make([]byte, 0, encodedSize(m))
	b = append(b, 1)
	b = binary.BigEndian.AppendUint64(b, m.Seq)
	b = binary.BigEndian.AppendUint64(b, uint64(m.Enqueued.UnixNano()))
	b = binary.BigEndian.AppendUint32(b, uint32(m.Hops))
	b = binary.BigEndian.AppendUint16(b, uint16(len(m.MsgID)))
	b = binary.BigEndian.AppendUint16(b, uint16(len(m.From)))
	b = append(b, m.MsgID...)
	b = append(b, m.From...)
	return append(b, m.Line...)
}

// recordMsgID returns the MsgID stored in an encoded record without decoding the rest.
func recordMsgID(v []byte) ([]byte, bool) {
	if len(v) < 25 || v[0] != 1 {
		return nil, false
	}
	il := int(binary.BigEndian.Uint16(v[21:]))
	if 25+il > len(v) {
		return nil, false
	}
	return v[25 : 25+il], true
}

func decode(dest entity.ID, v []byte) (Message, error) {
	if len(v) < 25 || v[0] != 1 {
		return Message{}, fmt.Errorf("spool: corrupt record")
	}
	m := Message{Dest: dest}
	m.Seq = binary.BigEndian.Uint64(v[1:])
	m.Enqueued = time.Unix(0, int64(binary.BigEndian.Uint64(v[9:])))
	m.Hops = int(binary.BigEndian.Uint32(v[17:]))
	il := int(binary.BigEndian.Uint16(v[21:]))
	fl := int(binary.BigEndian.Uint16(v[23:]))
	if 25+il+fl > len(v) {
		return Message{}, fmt.Errorf("spool: corrupt record")
	}
	m.MsgID = string(v[25 : 25+il])
	m.From = entity.ID(v[25+il : 25+il+fl])
	m.Line = append([]byte(nil), v[25+il+fl:]...)
	return m, nil
}

type quiet struct{}

func (quiet) Infof(string, ...interface{})  {}
func (quiet) Errorf(string, ...interface{}) {}
func (quiet) Fatalf(f string, a ...interface{}) {
	panic(fmt.Sprintf(f, a...))
}

// testFS, when set (tests only), is the filesystem pebble uses: a strict in-memory FS lets a
// test cut power (keep only what was synced) and reopen.
var testFS vfs.FS

func pebbleOptions() *pebble.Options {
	o := &pebble.Options{Logger: quiet{}}
	if testFS != nil {
		o.FS = testFS
	}
	o.Levels = make([]pebble.LevelOptions, 7)
	for i := range o.Levels {
		o.Levels[i].FilterPolicy = bloom.FilterPolicy(10)
	}
	return o
}

type destCount struct {
	n     int
	bytes int64
}

type opKind int

const (
	opAppend opKind = iota
	opDelete
	opPurge
)

type delKey struct {
	dest entity.ID
	id   string
	gseq uint64 // known storage position (Message.Ref), 0 = look it up
	size int64
}

type result struct {
	seq  uint64
	n    int
	msgs []Message
	err  error
}

type op struct {
	kind opKind
	msg  Message
	dels []delKey
	dest entity.ID
	// wantMsgs asks a delete to return the decoded messages it removed (Expire does; Ack does not).
	wantMsgs bool
	res      chan result
}

// idxEntry is the in-memory index of pending messages, keyed by a seeded hash of the message's
// 'i' key (destination and MsgID). n counts the pending messages with that hash; g is the gseq of
// the only one when n == 1 and it is known, else 0 (consult the DB). An absent hash proves the
// message is not pending, so a new Append and an Ack of an unknown id read nothing from the DB;
// a present hash is always verified against the stored record, so a collision costs a read and
// never a wrong answer.
type idxEntry struct {
	g uint64
	n uint32
}

// idxOp is one change to the index, applied in order only after the batch commits.
type idxOp struct {
	h   uint64
	g   uint64
	del bool
}

// Spool is the durable per-destination queue.
type Spool struct {
	dir  string
	opts Options
	db   *pebble.DB

	// minFree is opts.MinFreeDisk, changeable at runtime (SetMinFreeDisk, `rsap config reload`).
	minFree atomic.Uint64

	// closeMu guards closed and sending on ops. Senders hold the read lock only to enqueue.
	closeMu sync.RWMutex
	closed  bool
	ops     chan *op
	done    chan struct{}

	// mu guards counters and stats; written only by the committer, read by anyone.
	mu       sync.RWMutex
	dests    map[entity.ID]*destCount
	appends  uint64
	acks     uint64
	expired  uint64
	rejected uint64
	replayed int
	replayD  time.Duration

	// committer-owned
	gseq    uint64
	pairSeq map[string]uint64
	seed    maphash.Seed
	idx     map[uint64]idxEntry
}

// Open opens (or creates) the spool in dir and rebuilds the per-destination counters from the DB.
func Open(dir string, opts Options) (*Spool, error) {
	opts.fill()
	db, err := pebble.Open(dir, pebbleOptions())
	if err != nil {
		return nil, err
	}
	s := &Spool{
		dir: dir, opts: opts, db: db,
		ops:     make(chan *op, 8192),
		done:    make(chan struct{}),
		dests:   map[entity.ID]*destCount{},
		pairSeq: map[string]uint64{},
		seed:    maphash.MakeSeed(),
		idx:     map[uint64]idxEntry{},
	}
	s.minFree.Store(opts.MinFreeDisk)
	t0 := time.Now()
	if err := s.replay(); err != nil {
		db.Close()
		return nil, err
	}
	s.replayD = time.Since(t0)
	go s.commitLoop()
	return s, nil
}

// SetMinFreeDisk changes the free-disk floor below which appends fail with ErrDiskLow; 0 means
// the default, 512 MiB. It takes effect from the next batch.
func (s *Spool) SetMinFreeDisk(n uint64) {
	if n == 0 {
		n = 512 << 20
	}
	s.minFree.Store(n)
}

// MinFreeDisk is the free-disk floor in force.
func (s *Spool) MinFreeDisk() uint64 { return s.minFree.Load() }

func (s *Spool) replay() error {
	it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: []byte{pM}, UpperBound: []byte{pM + 1}})
	if err != nil {
		return err
	}
	var last entity.ID
	var dc *destCount
	var kb []byte
	for ok := it.First(); ok; ok = it.Next() {
		k := it.Key()
		if len(k) < 11 {
			it.Close()
			return fmt.Errorf("spool: corrupt key %q", k)
		}
		d := k[1 : len(k)-9]
		if id, ok := recordMsgID(it.Value()); ok {
			kb = append(append(append(append(kb[:0], pI), d...), 0), id...)
			s.idxApply(idxOp{h: s.hash(kb), g: binary.BigEndian.Uint64(k[len(k)-8:])})
		}
		if dc == nil || string(d) != string(last) {
			last = entity.ID(d)
			dc = s.dests[last]
			if dc == nil {
				dc = &destCount{}
				s.dests[last] = dc
			}
		}
		dc.n++
		dc.bytes += int64(len(it.Value()))
		s.replayed++
		if g := binary.BigEndian.Uint64(k[len(k)-8:]); g > s.gseq {
			s.gseq = g
		}
	}
	if err := it.Close(); err != nil {
		return err
	}
	it, err = s.db.NewIter(&pebble.IterOptions{LowerBound: []byte{pQ}, UpperBound: []byte{pQ + 1}})
	if err != nil {
		return err
	}
	for ok := it.First(); ok; ok = it.Next() {
		if len(it.Value()) == 8 {
			s.pairSeq[string(it.Key()[1:])] = binary.BigEndian.Uint64(it.Value())
		}
	}
	return it.Close()
}

func (s *Spool) submit(o *op) result {
	o.res = make(chan result, 1)
	s.closeMu.RLock()
	if s.closed {
		s.closeMu.RUnlock()
		return result{err: ErrClosed}
	}
	s.ops <- o
	s.closeMu.RUnlock()
	return <-o.res
}

// Close drains queued operations, commits them and closes the DB. Further calls return ErrClosed.
func (s *Spool) Close() error {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return ErrClosed
	}
	s.closed = true
	close(s.ops)
	s.closeMu.Unlock()
	<-s.done
	return s.db.Close()
}

type batchState struct {
	b       *pebble.Batch
	idxOps  []idxOp
	added   map[string]uint64 // iKey -> seq, appended in this batch
	deleted map[string]bool   // iKey deleted in this batch
	pair    map[string]uint64 // pair -> latest seq in this batch
	delta   map[entity.ID]destCount
	nApp    uint64
	nAck    uint64
	nExp    uint64
	nRej    uint64
	nOps    int
	gseq    uint64
	// The disk check (a statfs syscall) is made once per batch, not once per append: it is the
	// same answer for every message in a batch that commits within milliseconds.
	diskChecked bool
	diskErr     error
}

func (s *Spool) newBatch() *batchState {
	return &batchState{
		b: s.db.NewBatch(), added: map[string]uint64{}, deleted: map[string]bool{},
		pair: map[string]uint64{}, delta: map[entity.ID]destCount{}, gseq: s.gseq,
	}
}

func (s *Spool) effective(bs *batchState, d entity.ID) destCount {
	var c destCount
	s.mu.RLock()
	if dc := s.dests[d]; dc != nil {
		c = *dc
	}
	s.mu.RUnlock()
	x := bs.delta[d]
	return destCount{c.n + x.n, c.bytes + x.bytes}
}

func (s *Spool) commitLoop() {
	defer close(s.done)
	for first := range s.ops {
		group := []*op{first}
	fill:
		for len(group) < s.opts.MaxBatch {
			select {
			case o, ok := <-s.ops:
				if !ok {
					break fill
				}
				group = append(group, o)
			default:
				break fill
			}
		}
		s.process(group)
	}
}

type pending struct {
	o *op
	r result
}

func (s *Spool) process(group []*op) {
	bs := s.newBatch()
	var out []pending
	durable := false // the batch holds an append: it must be on disk before anyone hears "ok"
	flush := func() {
		if bs.nOps == 0 && len(out) == 0 {
			return
		}
		var err error
		if bs.nOps > 0 {
			// Persist before ack: a batch with an append is synced before Append returns. A
			// batch of deletes only (Ack, Expire) is not: losing it in a power cut brings the
			// message back, the sender delivers it again and the receiver's durable dedup record
			// answers "delivered" without a second delivery. The next synced batch (WAL order)
			// makes the deletes durable too. This keeps an fsync off the serial delivery path.
			wo := pebble.NoSync
			if durable {
				wo = pebble.Sync
			}
			err = bs.b.Commit(wo)
		}
		durable = false
		bs.b.Close()
		if err != nil {
			for i := range out {
				out[i].r = result{err: err}
			}
		} else {
			s.applyBatch(bs)
		}
		for _, p := range out {
			p.o.res <- p.r
		}
		out = out[:0]
		bs = s.newBatch()
	}
	for _, o := range group {
		switch o.kind {
		case opAppend:
			durable = true
			out = append(out, pending{o, s.doAppend(bs, o)})
		case opDelete:
			out = append(out, pending{o, s.doDelete(bs, o)})
		case opPurge:
			flush()
			n, err := s.doPurge(o.dest)
			o.res <- result{n: n, err: err}
		}
	}
	flush()
}

func (s *Spool) applyBatch(bs *batchState) {
	s.mu.Lock()
	for d, x := range bs.delta {
		dc := s.dests[d]
		if dc == nil {
			dc = &destCount{}
			s.dests[d] = dc
		}
		dc.n += x.n
		dc.bytes += x.bytes
		if dc.n <= 0 {
			delete(s.dests, d)
		}
	}
	s.appends += bs.nApp
	s.acks += bs.nAck
	s.expired += bs.nExp
	s.rejected += bs.nRej
	s.mu.Unlock()
	for _, x := range bs.idxOps {
		s.idxApply(x)
	}
	for p, q := range bs.pair {
		s.pairSeq[p] = q
	}
	s.gseq = bs.gseq
}

// hashFor, when set (tests only), replaces the index hash so collisions can be forced.
var hashFor func(ik []byte) uint64

func (s *Spool) hash(ik []byte) uint64 {
	if hashFor != nil {
		return hashFor(ik)
	}
	return maphash.Bytes(s.seed, ik)
}

// idxApply records one committed append or delete in the index.
func (s *Spool) idxApply(x idxOp) {
	e, ok := s.idx[x.h]
	switch {
	case x.del && !ok:
	case x.del && e.n <= 1:
		delete(s.idx, x.h)
	case x.del:
		// The survivors' gseqs are not tracked: fall back to the DB for this hash.
		s.idx[x.h] = idxEntry{n: e.n - 1}
	case !ok:
		s.idx[x.h] = idxEntry{g: x.g, n: 1}
	default:
		s.idx[x.h] = idxEntry{n: e.n + 1}
	}
}

// lookup finds the pending message with 'i' key ik and hash h in the committed state: its gseq
// and stored record (valid until closer.Close; closer is nil when not found).
func (s *Spool) lookup(dest entity.ID, id string, ik []byte, h uint64) (g uint64, v []byte, closer interface{ Close() error }, err error) {
	e, ok := s.idx[h]
	if !ok {
		return 0, nil, nil, nil
	}
	if e.n == 1 && e.g != 0 {
		v, c, err := s.db.Get(mKey(dest, e.g))
		if errors.Is(err, pebble.ErrNotFound) {
			return 0, nil, nil, nil
		}
		if err != nil {
			return 0, nil, nil, err
		}
		if mid, ok := recordMsgID(v); ok && string(mid) == id {
			return e.g, v, c, nil
		}
		c.Close()
		return 0, nil, nil, nil // another message with the same hash
	}
	gv, c, err := s.db.Get(ik)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil, nil, nil
	}
	if err != nil {
		return 0, nil, nil, err
	}
	if len(gv) != 8 {
		c.Close()
		return 0, nil, nil, fmt.Errorf("spool: corrupt index record")
	}
	g = binary.BigEndian.Uint64(gv)
	c.Close()
	v, c, err = s.db.Get(mKey(dest, g))
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil, nil, nil
	}
	if err != nil {
		return 0, nil, nil, err
	}
	return g, v, c, nil
}

func (s *Spool) reject(bs *batchState, err error) result {
	bs.nRej++
	return result{err: err}
}

func (s *Spool) doAppend(bs *batchState, o *op) result {
	m := o.msg
	if m.MsgID == "" || m.Dest == "" || m.From == "" || len(m.MsgID) > 0xffff || len(m.From) > 0xffff ||
		strings.IndexByte(string(m.Dest), 0) >= 0 || strings.IndexByte(string(m.From), 0) >= 0 ||
		strings.IndexByte(m.MsgID, 0) >= 0 {
		return result{err: ErrBadMessage}
	}
	ik := iKey(m.Dest, m.MsgID)
	// Duplicate MsgID (sender retry): idempotent, return the sequence already assigned.
	if q, ok := bs.added[string(ik)]; ok {
		return result{seq: q}
	}
	h := s.hash(ik)
	if !bs.deleted[string(ik)] {
		_, v, closer, err := s.lookup(m.Dest, m.MsgID, ik, h)
		if err != nil {
			return result{err: err}
		}
		if closer != nil {
			_, valid := recordMsgID(v)
			var seq uint64
			if valid {
				seq = binary.BigEndian.Uint64(v[1:])
			}
			closer.Close()
			if valid {
				return result{seq: seq}
			}
		}
	}
	if !bs.diskChecked {
		bs.diskChecked = true
		if free, err := s.opts.FreeDisk(s.dir); err == nil && free < s.minFree.Load() {
			bs.diskErr = ErrDiskLow
		}
	}
	if bs.diskErr != nil {
		return s.reject(bs, bs.diskErr)
	}
	if m.Enqueued.IsZero() {
		m.Enqueued = s.opts.Now()
	}
	// size is known only after Seq is set, but Seq has a fixed-width encoding.
	size := int64(encodedSize(&m))
	c := s.effective(bs, m.Dest)
	if c.n >= s.opts.MaxPerDest || c.bytes+size > s.opts.MaxBytesPerDest {
		return s.reject(bs, ErrQueueFull)
	}
	pk := string(m.From) + "\x00" + string(m.Dest)
	prev, ok := bs.pair[pk]
	if !ok {
		prev = s.pairSeq[pk]
	}
	m.Seq = prev + 1
	bs.pair[pk] = m.Seq
	bs.gseq++
	g := bs.gseq
	var gb [8]byte
	binary.BigEndian.PutUint64(gb[:], g)
	var sb [8]byte
	binary.BigEndian.PutUint64(sb[:], m.Seq)
	bs.b.Set(mKey(m.Dest, g), encode(&m), nil)
	bs.b.Set(ik, gb[:], nil)
	bs.b.Set(qKey(m.From, m.Dest), sb[:], nil)
	bs.added[string(ik)] = m.Seq
	bs.idxOps = append(bs.idxOps, idxOp{h: h, g: g})
	x := bs.delta[m.Dest]
	bs.delta[m.Dest] = destCount{x.n + 1, x.bytes + size}
	bs.nApp++
	bs.nOps++
	return result{seq: m.Seq}
}

func (s *Spool) doDelete(bs *batchState, o *op) result {
	var r result
	for _, d := range o.dels {
		ik := iKey(d.dest, d.id)
		if bs.deleted[string(ik)] {
			continue
		}
		if _, ok := bs.added[string(ik)]; ok {
			continue // appended in this very batch; cannot be acked before Append returned
		}
		h := s.hash(ik)
		if e, ok := s.idx[h]; ok && !o.wantMsgs && d.gseq != 0 && e.g == d.gseq {
			// The index names a position only while exactly one live message has this hash (idxApply),
			// and it is the position the caller read this id from: it is the message, no need to
			// read it back (S6).
			s.deleteAt(bs, d.dest, ik, h, d.gseq, d.size)
			r.n++
			continue
		}
		g, v, closer, err := s.lookup(d.dest, d.id, ik, h)
		if err != nil {
			return result{err: err}
		}
		if closer == nil {
			continue
		}
		size := int64(len(v))
		if o.wantMsgs {
			if m, derr := decode(d.dest, v); derr == nil {
				r.msgs = append(r.msgs, m)
			}
		}
		closer.Close()
		mk := mKey(d.dest, g)
		bs.idxOps = append(bs.idxOps, idxOp{h: h, del: true})
		bs.b.Delete(mk, nil)
		bs.b.Delete(ik, nil)
		bs.deleted[string(ik)] = true
		x := bs.delta[d.dest]
		bs.delta[d.dest] = destCount{x.n - 1, x.bytes - size}
		bs.nOps++
		r.n++
	}
	switch o.kind {
	case opDelete:
		if o.msg.MsgID == "expire" {
			bs.nExp += uint64(r.n)
		} else {
			bs.nAck += uint64(r.n)
		}
	}
	return r
}

// deleteAt removes the message stored at g with index key ik, size bytes, in bs.
func (s *Spool) deleteAt(bs *batchState, dest entity.ID, ik []byte, h, g uint64, size int64) {
	bs.idxOps = append(bs.idxOps, idxOp{h: h, del: true})
	bs.b.Delete(mKey(dest, g), nil)
	bs.b.Delete(ik, nil)
	bs.deleted[string(ik)] = true
	x := bs.delta[dest]
	bs.delta[dest] = destCount{x.n - 1, x.bytes - size}
	bs.nOps++
}

func (s *Spool) doPurge(dest entity.ID) (int, error) {
	s.mu.RLock()
	n := 0
	if dc := s.dests[dest]; dc != nil {
		n = dc.n
	}
	s.mu.RUnlock()
	mp := mPrefix(dest)
	// Collect the index hashes of the destination's messages (purge is rare; this reads them once).
	var hs []uint64
	it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: mp, UpperBound: prefixEnd(mp)})
	if err != nil {
		return 0, err
	}
	var kb []byte
	for ok := it.First(); ok; ok = it.Next() {
		if id, ok := recordMsgID(it.Value()); ok {
			kb = append(append(append(append(kb[:0], pI), dest...), 0), id...)
			hs = append(hs, s.hash(kb))
		}
	}
	if err := it.Close(); err != nil {
		return 0, err
	}
	b := s.db.NewBatch()
	defer b.Close()
	b.DeleteRange(mp, prefixEnd(mp), nil)
	ip := append([]byte{pI}, mp[1:]...)
	b.DeleteRange(ip, prefixEnd(ip), nil)
	if err := b.Commit(pebble.Sync); err != nil {
		return 0, err
	}
	s.mu.Lock()
	delete(s.dests, dest)
	s.acks += uint64(n)
	s.mu.Unlock()
	for _, h := range hs {
		s.idxApply(idxOp{h: h, del: true})
	}
	return n, nil
}

// Append persists m (fsync, shared with concurrent callers) and returns its per-(From,Dest) Seq.
// A repeated MsgID for the same destination is not queued twice: the original Seq is returned.
func (s *Spool) Append(m Message) (uint64, error) {
	r := s.submit(&op{kind: opAppend, msg: m})
	return r.seq, r.err
}

// Ack deletes the message durably. Unknown ids are not an error.
func (s *Spool) Ack(dest entity.ID, msgID string) error {
	return s.submit(&op{kind: opDelete, dels: []delKey{{dest: dest, id: msgID}}}).err
}

// AckRef names one queued message for AckMany.
type AckRef struct {
	Dest  entity.ID
	MsgID string
	gseq  uint64 // from Message.Ref
	size  int64
}

// AckMany deletes every message in refs with one trip through the commit loop: a delivered batch
// costs one commit instead of one per message (S6). Unknown ids are not an error.
func (s *Spool) AckMany(refs []AckRef) error {
	if len(refs) == 0 {
		return nil
	}
	dels := make([]delKey, len(refs))
	for i, a := range refs {
		dels[i] = delKey{a.Dest, a.MsgID, a.gseq, a.size}
	}
	return s.submit(&op{kind: opDelete, dels: dels}).err
}

// Purge drops everything queued for dest and returns how many messages it had.
func (s *Spool) Purge(dest entity.ID) (int, error) {
	r := s.submit(&op{kind: opPurge, dest: dest})
	return r.n, r.err
}

func (s *Spool) iter(dest entity.ID) (*pebble.Iterator, error) {
	p := mPrefix(dest)
	return s.db.NewIter(&pebble.IterOptions{LowerBound: p, UpperBound: prefixEnd(p)})
}

// Next returns the oldest un-acked message for dest without removing it.
func (s *Spool) Next(dest entity.ID) (Message, bool) {
	ms := s.Pending(dest, 1)
	if len(ms) == 0 {
		return Message{}, false
	}
	return ms[0], true
}

// Pending returns up to limit messages for dest, oldest first. limit <= 0 means all.
func (s *Spool) Pending(dest entity.ID, limit int) []Message {
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return nil
	}
	it, err := s.iter(dest)
	if err != nil {
		return nil
	}
	defer it.Close()
	var out []Message
	for ok := it.First(); ok && (limit <= 0 || len(out) < limit); ok = it.Next() {
		if m, err := decode(dest, it.Value()); err == nil {
			if k := it.Key(); len(k) >= 8 {
				m.gseq, m.size = binary.BigEndian.Uint64(k[len(k)-8:]), int64(len(it.Value()))
			}
			out = append(out, m)
		}
	}
	return out
}

// Dests lists the destinations that have pending messages, sorted.
func (s *Spool) Dests() []entity.ID {
	s.mu.RLock()
	out := make([]entity.ID, 0, len(s.dests))
	for d, c := range s.dests {
		if c.n > 0 {
			out = append(out, d)
		}
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// DestsWhere lists the destinations with pending messages that keep accepts, unsorted: a delivery
// worker's view of its own share of the spool, without copying and sorting all of it (S6).
func (s *Spool) DestsWhere(keep func(entity.ID) bool) []entity.ID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []entity.ID
	for d, c := range s.dests {
		if c.n > 0 && keep(d) {
			out = append(out, d)
		}
	}
	return out
}

func (s *Spool) Stats() Stats {
	s.mu.RLock()
	st := Stats{
		Dests: map[entity.ID]DestStats{}, Appends: s.appends, Acks: s.acks, Expired: s.expired,
		Rejected: s.rejected, Replayed: s.replayed, ReplayDuration: s.replayD,
	}
	for d, c := range s.dests {
		if c.n > 0 {
			st.Dests[d] = DestStats{Depth: c.n, Bytes: c.bytes}
			st.TotalDepth += c.n
			st.TotalBytes += c.bytes
		}
	}
	s.mu.RUnlock()
	now := s.opts.Now()
	for d, ds := range st.Dests {
		if m, ok := s.Next(d); ok {
			ds.OldestAge = now.Sub(m.Enqueued)
			st.Dests[d] = ds
		}
	}
	return st
}

// Expire removes and returns every message older than TTL at now, so the caller can tell the
// senders. It scans all pending messages (O(pending)), outside the commit path.
func (s *Spool) Expire(now time.Time) []Message {
	cutoff := now.Add(-s.opts.TTL)
	var dels []delKey
	for _, d := range s.Dests() {
		for _, m := range s.Pending(d, 0) {
			if m.Enqueued.Before(cutoff) {
				dels = append(dels, delKey{dest: d, id: m.MsgID})
			}
		}
	}
	if len(dels) == 0 {
		return nil
	}
	var all []Message
	for i := 0; i < len(dels); i += 2048 {
		j := i + 2048
		if j > len(dels) {
			j = len(dels)
		}
		r := s.submit(&op{kind: opDelete, msg: Message{MsgID: "expire"}, dels: dels[i:j], wantMsgs: true})
		all = append(all, r.msgs...)
	}
	return all
}
