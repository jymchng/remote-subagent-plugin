package spool

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"slices"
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
//	'q' from 0x00 dest            -> last seq(8)           (per-pair sequence, survives acks and restarts)
//	'i' dest 0x00 msgID           -> gseq(8)               (up to 2.14 only: the in-memory index replaced it, Open removes them)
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
	return appendMKey(make([]byte, 0, len(dest)+10), dest, g)
}

func appendMKey(b []byte, dest entity.ID, g uint64) []byte {
	b = append(b, pM)
	b = append(b, dest...)
	b = append(b, 0)
	return binary.BigEndian.AppendUint64(b, g)
}

func iKey(dest entity.ID, id string) []byte { return appendIKey(nil, dest, id) }

func appendIKey[T string | []byte](b []byte, dest entity.ID, id T) []byte {
	b = append(b, pI)
	b = append(b, dest...)
	b = append(b, 0)
	return append(b, id...)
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

func encode(m *Message) []byte { return appendRecord(make([]byte, 0, encodedSize(m)), m) }

func appendRecord(b []byte, m *Message) []byte {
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

// fatalf ends the daemon when an fsync has failed, as pebble does for a commit (a variable for tests).
var fatalf = quiet{}.Fatalf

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

// destQueue is what is pending for one destination. q holds its oldest messages in arrival order, so a
// delivery worker reads them back without touching the DB. When the cache is full (cacheMax) later
// messages stay out of q and short is set: those after q's last are read from the DB. A destination
// that has drained starts afresh.
type destQueue struct {
	destCount
	q     []Message
	short bool
}

// cacheMax bounds the stored bytes of the messages held in memory over all destinations (a variable
// for tests). An idle spool holds none.
var cacheMax int64 = 32 << 20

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
// destination and MsgID. n counts the pending messages with that hash; g is the gseq of the only
// one when n == 1, and Spool.more lists them all when there are several. An absent hash proves the
// message is not pending, so a new Append and an Ack of an unknown id read nothing from the DB;
// a present hash is always verified against the stored record, so a collision costs a read and
// never a wrong answer.
type idxEntry struct {
	g uint64
	n uint32
}

// change is one message added or deleted by a batch, applied to the in-memory state in order, and
// only once the batch is in the DB.
type change struct {
	h   uint64
	del bool
	m   Message // of a delete only Dest, gseq and size are set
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
	dests    map[entity.ID]*destQueue
	cached   int64 // stored bytes of the messages held in the destinations' q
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
	more    map[uint64][]uint64 // the gseqs of every hash that several pending messages share
	bs      batchState
	keyBuf  []byte

	syncs    chan syncJob
	syncMu   sync.Mutex
	syncCond *sync.Cond
	synced   uint64 // every message up to this gseq is on disk (or gone)
	onAppend atomic.Pointer[func(entity.ID)]
}

// syncJob is a committed batch whose fsync is still under way, and the appends to answer once it is done.
type syncJob struct {
	gseq uint64        // the last one of the batch
	b    *pebble.Batch // nil: the batch had nothing to sync, but its answers wait for the ones before it
	out  []pending
}

// maxSyncs is how many batches may wait for their fsync behind the one being waited for. A bound
// makes the committer wait on a slow disk, and so gather larger batches.
const maxSyncs = 1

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
		syncs:   make(chan syncJob, maxSyncs),
		dests:   map[entity.ID]*destQueue{},
		pairSeq: map[string]uint64{},
		seed:    maphash.MakeSeed(),
		idx:     map[uint64]idxEntry{},
		more:    map[uint64][]uint64{},
	}
	s.bs = batchState{added: map[msgKey]uint64{}, deleted: map[uint64]bool{}, pair: map[string]uint64{}, delta: map[entity.ID]destCount{}}
	s.minFree.Store(opts.MinFreeDisk)
	t0 := time.Now()
	if err := s.replay(); err != nil {
		db.Close()
		return nil, err
	}
	s.replayD = time.Since(t0)
	s.synced = s.gseq
	s.syncCond = sync.NewCond(&s.syncMu)
	go s.commitLoop()
	go s.syncLoop()
	return s, nil
}

// OnAppend sets what is told the destination of every message that became pending (nil: nobody). It
// runs on the committer, before the message is on disk and so before Append returns, and must not block.
func (s *Spool) OnAppend(f func(dest entity.ID)) {
	if f == nil {
		s.onAppend.Store(nil)
		return
	}
	s.onAppend.Store(&f)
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
	var dc *destQueue
	for ok := it.First(); ok; ok = it.Next() {
		k := it.Key()
		if len(k) < 11 {
			it.Close()
			return fmt.Errorf("spool: corrupt key %q", k)
		}
		d := k[1 : len(k)-9]
		if dc == nil || string(d) != string(last) {
			last = entity.ID(d)
			dc = s.dests[last]
			if dc == nil {
				dc = &destQueue{short: true}
				s.dests[last] = dc
			}
		}
		g := binary.BigEndian.Uint64(k[len(k)-8:])
		if id, ok := recordMsgID(it.Value()); ok {
			s.keyBuf = appendIKey(s.keyBuf[:0], last, id)
			s.idxAdd(s.hash(s.keyBuf), g)
		}
		dc.n++
		dc.bytes += int64(len(it.Value()))
		s.replayed++
		if g > s.gseq {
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
	if err := it.Close(); err != nil {
		return err
	}
	return s.dropIRecords()
}

// dropIRecords removes the index records of builds up to 2.14. Nothing reads them: the index is
// rebuilt from the messages. Losing the delete in a power cut only means it is done again.
func (s *Spool) dropIRecords() error {
	it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: []byte{pI}, UpperBound: []byte{pI + 1}})
	if err != nil {
		return err
	}
	found := it.First()
	if err := it.Close(); err != nil || !found {
		return err
	}
	return s.db.DeleteRange([]byte{pI}, []byte{pI + 1}, pebble.NoSync)
}

var opPool = sync.Pool{New: func() any { return &op{res: make(chan result, 1)} }}

func (s *Spool) submit(req op) result {
	o := opPool.Get().(*op)
	req.res = o.res
	*o = req
	s.closeMu.RLock()
	if s.closed {
		s.closeMu.RUnlock()
		return result{err: ErrClosed}
	}
	s.ops <- o
	s.closeMu.RUnlock()
	r := <-o.res // exactly one answer per op, so its channel is empty again
	*o = op{res: o.res}
	opPool.Put(o)
	return r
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

// msgKey names a message within a batch without building a key.
type msgKey struct {
	dest entity.ID
	id   string
}

// batchState is the batch the committer is building. One is reused for all.
type batchState struct {
	b       *pebble.Batch
	changes []change
	added   map[msgKey]uint64 // appended in this batch -> seq
	deleted map[uint64]bool   // gseq of the committed messages deleted in this batch
	pair    map[string]uint64 // pair -> latest seq in this batch
	delta   map[entity.ID]destCount
	nApp    uint64
	nAck    uint64
	nExp    uint64
	nRej    uint64
	gseq    uint64
	// The disk check (a statfs syscall) is made once per batch, not once per append: it is the
	// same answer for every message in a batch that commits within milliseconds.
	diskChecked bool
	diskErr     error
}

func (s *Spool) newBatch() *batchState {
	bs := &s.bs
	clear(bs.changes) // drop the references to the messages
	clear(bs.added)
	clear(bs.deleted)
	clear(bs.pair)
	clear(bs.delta)
	*bs = batchState{b: s.db.NewBatch(), changes: bs.changes[:0], added: bs.added, deleted: bs.deleted,
		pair: bs.pair, delta: bs.delta, gseq: s.gseq}
	return bs
}

// effective is what is pending for d counting the batch being built. Only the committer writes
// s.dests, so it reads it without the lock.
func (s *Spool) effective(bs *batchState, d entity.ID) destCount {
	var c destCount
	if dc := s.dests[d]; dc != nil {
		c = dc.destCount
	}
	x := bs.delta[d]
	return destCount{c.n + x.n, c.bytes + x.bytes}
}

func (s *Spool) commitLoop() {
	defer close(s.syncs)
	var group []*op
	for first := range s.ops {
		group = append(group[:0], first)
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
		clear(group)
	}
}

// syncLoop answers appends once their batch is on disk, in commit order.
func (s *Spool) syncLoop() {
	defer close(s.done)
	for j := range s.syncs {
		if j.b != nil {
			if err := j.b.SyncWait(); err != nil {
				// What pebble does when a commit fails. The messages are already visible, perhaps even
				// delivered, and nothing after them can be made durable.
				fatalf("pebble: fatal commit error: %v", err)
			}
			j.b.Close()
		}
		s.syncMu.Lock()
		s.synced = j.gseq
		s.syncMu.Unlock()
		s.syncCond.Broadcast()
		for _, p := range j.out {
			p.o.res <- p.r
		}
	}
}

type pending struct {
	o *op
	r result
}

func (s *Spool) process(group []*op) {
	bs := s.newBatch()
	var out []pending
	// Persist before ack: Append returns only when its batch is on disk. The batch is in the
	// memtable, and the messages are visible to Pending, before that: delivery does not wait for
	// the fsync, only the answer to the sender does. A power cut in between forgets a message that
	// nobody was told about, delivered or not.
	//
	// A batch of deletes only (Ack, Expire) is not synced: losing it in a power cut brings the
	// message back, the sender delivers it again and the receiver's durable dedup record answers
	// "delivered" without a second delivery. The next synced batch (WAL order) makes the deletes
	// durable too. So a delete is answered as soon as it is applied.
	flush := func() {
		var err error
		b := bs.b
		synced := bs.nApp > 0
		if synced {
			for pk, q := range bs.pair {
				op := b.SetDeferred(1+len(pk), 8)
				op.Key[0] = pQ
				copy(op.Key[1:], pk)
				binary.BigEndian.PutUint64(op.Value, q)
				_ = op.Finish()
			}
			err = s.db.ApplyNoSyncWait(b, pebble.Sync)
		} else if len(bs.changes) > 0 {
			err = b.Commit(pebble.NoSync)
		}
		if err == nil {
			s.publish(bs)
		}
		wait := make([]pending, 0, len(out))
		for _, p := range out {
			if err != nil {
				p.r = result{err: err}
			}
			if p.o.kind == opAppend && p.r.err == nil {
				// Also a repeated MsgID: the batch that holds the original may still be syncing.
				wait = append(wait, p)
				continue
			}
			p.o.res <- p.r
		}
		if !synced || err != nil {
			b.Close()
			b = nil
		}
		if b != nil || len(wait) > 0 {
			s.syncs <- syncJob{s.gseq, b, wait}
		}
		out = out[:0]
		bs = s.newBatch()
	}
	for _, o := range group {
		switch o.kind {
		case opAppend:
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
	bs.b.Close()
}

// publish makes a committed batch the state everyone reads, then tells OnAppend.
func (s *Spool) publish(bs *batchState) {
	s.mu.Lock()
	for i := range bs.changes {
		c := &bs.changes[i]
		if c.del {
			s.remove(c.m.Dest, c.m.gseq, c.m.size)
		} else {
			s.add(c.m)
		}
	}
	s.appends += bs.nApp
	s.acks += bs.nAck
	s.expired += bs.nExp
	s.rejected += bs.nRej
	s.mu.Unlock()
	for i := range bs.changes {
		if c := &bs.changes[i]; c.del {
			s.idxDel(c.h, c.m.gseq)
		} else {
			s.idxAdd(c.h, c.m.gseq)
		}
	}
	for p, q := range bs.pair {
		s.pairSeq[p] = q
	}
	s.gseq = bs.gseq
	if f := s.onAppend.Load(); f != nil {
		for i := range bs.changes {
			if c := &bs.changes[i]; !c.del {
				(*f)(c.m.Dest)
			}
		}
	}
}

// add and remove keep the per-destination state; the caller holds mu.
func (s *Spool) add(m Message) {
	dq := s.dests[m.Dest]
	if dq == nil {
		dq = &destQueue{}
		s.dests[m.Dest] = dq
	}
	dq.n++
	dq.bytes += m.size
	if dq.short || s.cached+m.size > cacheMax {
		dq.short = true
		return
	}
	s.cached += m.size
	dq.q = append(dq.q, m)
}

func (s *Spool) remove(dest entity.ID, g uint64, size int64) {
	dq := s.dests[dest]
	if dq == nil {
		return
	}
	dq.n--
	dq.bytes -= size
	if i := sort.Search(len(dq.q), func(i int) bool { return dq.q[i].gseq >= g }); i < len(dq.q) && dq.q[i].gseq == g {
		if i == 0 {
			dq.q[0] = Message{}
			dq.q = dq.q[1:]
		} else {
			dq.q = slices.Delete(dq.q, i, i+1)
		}
		s.cached -= size
	}
	if dq.n <= 0 {
		delete(s.dests, dest)
	}
}

// hashFor, when set (tests only), replaces the index hash so collisions can be forced.
var hashFor func(ik []byte) uint64

func (s *Spool) hash(ik []byte) uint64 {
	if hashFor != nil {
		return hashFor(ik)
	}
	return maphash.Bytes(s.seed, ik)
}

// idxAdd and idxDel record one committed append or delete in the index.
func (s *Spool) idxAdd(h, g uint64) {
	e, ok := s.idx[h]
	switch {
	case !ok:
		s.idx[h] = idxEntry{g: g, n: 1}
		return
	case e.n == 1:
		s.more[h] = []uint64{e.g, g}
	default:
		s.more[h] = append(s.more[h], g)
	}
	s.idx[h] = idxEntry{n: e.n + 1}
}

func (s *Spool) idxDel(h, g uint64) {
	e, ok := s.idx[h]
	switch {
	case !ok:
	case e.n <= 1:
		delete(s.idx, h)
	default:
		l := slices.DeleteFunc(s.more[h], func(x uint64) bool { return x == g })
		if len(l) == 1 {
			s.idx[h] = idxEntry{g: l[0], n: 1}
			delete(s.more, h)
			return
		}
		s.more[h] = l
		s.idx[h] = idxEntry{n: uint32(len(l))}
	}
}

// holds reports whether the committed pending message at g has hash h.
func (s *Spool) holds(h, g uint64) bool {
	e := s.idx[h]
	return e.n == 1 && e.g == g || e.n > 1 && slices.Contains(s.more[h], g)
}

// positions are the gseqs of the committed pending messages with hash h.
func (s *Spool) positions(h uint64) []uint64 {
	e, ok := s.idx[h]
	switch {
	case !ok:
		return nil
	case e.n == 1:
		return []uint64{e.g}
	}
	return s.more[h]
}

// lookup finds the pending message id for dest, whose key hashes to h, in the committed state
// less what the batch deletes: its gseq and stored record (valid until closer.Close; closer is nil
// when not found).
func (s *Spool) lookup(bs *batchState, dest entity.ID, id string, h uint64) (g uint64, v []byte, closer interface{ Close() error }, err error) {
	for _, g := range s.positions(h) {
		if bs.deleted[g] {
			continue
		}
		v, c, err := s.db.Get(mKey(dest, g))
		if errors.Is(err, pebble.ErrNotFound) {
			continue // another destination's message with the same hash
		}
		if err != nil {
			return 0, nil, nil, err
		}
		if mid, ok := recordMsgID(v); ok && string(mid) == id {
			return g, v, c, nil
		}
		c.Close()
	}
	return 0, nil, nil, nil
}

// hashOf is the index hash of a message. The committer owns the buffer.
func (s *Spool) hashOf(dest entity.ID, id string) uint64 {
	s.keyBuf = appendIKey(s.keyBuf[:0], dest, id)
	return s.hash(s.keyBuf)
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
	// Duplicate MsgID (sender retry): idempotent, return the sequence already assigned.
	k := msgKey{m.Dest, m.MsgID}
	if q, ok := bs.added[k]; ok {
		return result{seq: q}
	}
	h := s.hashOf(m.Dest, m.MsgID)
	_, v, closer, err := s.lookup(bs, m.Dest, m.MsgID, h)
	if err != nil {
		return result{err: err}
	}
	if closer != nil {
		seq := binary.BigEndian.Uint64(v[1:])
		closer.Close()
		return result{seq: seq}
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
	m.Enqueued = time.Unix(0, m.Enqueued.UnixNano()) // what a reader of the record gets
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
	m.gseq, m.size = bs.gseq, size
	m.Line = bytes.Clone(m.Line) // the caller may reuse its buffer
	rec := bs.b.SetDeferred(len(m.Dest)+10, int(size))
	appendMKey(rec.Key[:0], m.Dest, m.gseq)
	appendRecord(rec.Value[:0], &m)
	_ = rec.Finish()
	bs.added[k] = m.Seq
	bs.changes = append(bs.changes, change{h: h, m: m})
	x := bs.delta[m.Dest]
	bs.delta[m.Dest] = destCount{x.n + 1, x.bytes + size}
	bs.nApp++
	return result{seq: m.Seq}
}

func (s *Spool) doDelete(bs *batchState, o *op) result {
	var r result
	for _, d := range o.dels {
		if _, ok := bs.added[msgKey{d.dest, d.id}]; ok {
			continue // appended in this very batch; cannot be acked before Append returned
		}
		h := s.hashOf(d.dest, d.id)
		if !o.wantMsgs && d.gseq != 0 && s.holds(h, d.gseq) {
			// The position the caller read this id from is still pending, and a position is never
			// used twice: it is the message, no need to read it back (S6).
			if !bs.deleted[d.gseq] {
				s.deleteAt(bs, d.dest, h, d.gseq, d.size)
				r.n++
			}
			continue
		}
		g, v, closer, err := s.lookup(bs, d.dest, d.id, h)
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
		s.deleteAt(bs, d.dest, h, g, size)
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

// deleteAt removes the message stored at g, whose index hash is h and size size, in bs.
func (s *Spool) deleteAt(bs *batchState, dest entity.ID, h, g uint64, size int64) {
	rec := bs.b.DeleteDeferred(len(dest) + 10)
	appendMKey(rec.Key[:0], dest, g)
	_ = rec.Finish()
	bs.changes = append(bs.changes, change{h: h, del: true, m: Message{Dest: dest, gseq: g, size: size}})
	bs.deleted[g] = true
	x := bs.delta[dest]
	bs.delta[dest] = destCount{x.n - 1, x.bytes - size}
}

func (s *Spool) doPurge(dest entity.ID) (int, error) {
	n := 0
	if dc := s.dests[dest]; dc != nil {
		n = dc.n
	}
	mp := mPrefix(dest)
	// Collect the index hashes of the destination's messages (purge is rare; this reads them once).
	type entry struct{ h, g uint64 }
	var es []entry
	it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: mp, UpperBound: prefixEnd(mp)})
	if err != nil {
		return 0, err
	}
	for ok := it.First(); ok; ok = it.Next() {
		if id, ok := recordMsgID(it.Value()); ok {
			k := it.Key()
			es = append(es, entry{s.hashOf(dest, string(id)), binary.BigEndian.Uint64(k[len(k)-8:])})
		}
	}
	if err := it.Close(); err != nil {
		return 0, err
	}
	b := s.db.NewBatch()
	defer b.Close()
	b.DeleteRange(mp, prefixEnd(mp), nil)
	if err := b.Commit(pebble.Sync); err != nil {
		return 0, err
	}
	s.mu.Lock()
	if dq := s.dests[dest]; dq != nil {
		for i := range dq.q {
			s.cached -= dq.q[i].size
		}
	}
	delete(s.dests, dest)
	s.acks += uint64(n)
	s.mu.Unlock()
	for _, e := range es {
		s.idxDel(e.h, e.g)
	}
	return n, nil
}

// Append persists m (fsync, shared with concurrent callers) and returns its per-(From,Dest) Seq.
// A repeated MsgID for the same destination is not queued twice: the original Seq is returned.
func (s *Spool) Append(m Message) (uint64, error) {
	r := s.submit(op{kind: opAppend, msg: m})
	return r.seq, r.err
}

// Ack deletes the message durably. Unknown ids are not an error.
func (s *Spool) Ack(dest entity.ID, msgID string) error {
	return s.submit(op{kind: opDelete, dels: []delKey{{dest: dest, id: msgID}}}).err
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
	return s.submit(op{kind: opDelete, dels: dels}).err
}

// Purge drops everything queued for dest and returns how many messages it had.
func (s *Spool) Purge(dest entity.ID) (int, error) {
	r := s.submit(op{kind: opPurge, dest: dest})
	return r.n, r.err
}

// Next returns the oldest un-acked message for dest without removing it.
func (s *Spool) Next(dest entity.ID) (Message, bool) {
	ms := s.Pending(dest, 1)
	if len(ms) == 0 {
		return Message{}, false
	}
	return ms[0], true
}

// Pending returns up to limit messages for dest, oldest first. limit <= 0 means all. The lines are
// shared with the spool: the caller must not change them.
func (s *Spool) Pending(dest entity.ID, limit int) []Message {
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return nil
	}
	s.mu.RLock()
	dq := s.dests[dest]
	if dq == nil {
		s.mu.RUnlock()
		return nil
	}
	have := len(dq.q)
	if limit > 0 {
		have = min(have, limit)
	}
	out := slices.Clone(dq.q[:have])
	inDB := dq.short && (limit <= 0 || have < limit)
	s.mu.RUnlock()
	if !inDB {
		return out
	}
	// The rest is only in the DB, after the last one held in memory.
	from := mPrefix(dest)
	if have > 0 {
		from = mKey(dest, out[have-1].gseq+1)
	}
	it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: from, UpperBound: prefixEnd(mPrefix(dest))})
	if err != nil {
		return out
	}
	defer it.Close()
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

// WaitDurable returns once every one of ms, which Pending returned, is on disk.
func (s *Spool) WaitDurable(ms []Message) {
	var last uint64
	for i := range ms {
		last = max(last, ms[i].gseq)
	}
	s.syncMu.Lock()
	for s.synced < last { // syncLoop gets to every committed batch, also when the spool is closing
		s.syncCond.Wait()
	}
	s.syncMu.Unlock()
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

// DepthWhere counts the pending messages of the destinations that keep accepts.
func (s *Spool) DepthWhere(keep func(entity.ID) bool) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for d, c := range s.dests {
		if keep(d) {
			n += c.n
		}
	}
	return n
}

func (s *Spool) Stats() Stats {
	s.mu.RLock()
	st := Stats{
		Dests: map[entity.ID]DestStats{}, Appends: s.appends, Acks: s.acks, Expired: s.expired,
		Rejected: s.rejected, Replayed: s.replayed, ReplayDuration: s.replayD,
	}
	now := s.opts.Now()
	var unread []entity.ID // whose oldest message is not in memory
	for d, c := range s.dests {
		if c.n > 0 {
			ds := DestStats{Depth: c.n, Bytes: c.bytes}
			if len(c.q) > 0 {
				ds.OldestAge = now.Sub(c.q[0].Enqueued)
			} else {
				unread = append(unread, d)
			}
			st.Dests[d] = ds
			st.TotalDepth += c.n
			st.TotalBytes += c.bytes
		}
	}
	s.mu.RUnlock()
	for _, d := range unread {
		if m, ok := s.Next(d); ok {
			ds := st.Dests[d]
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
		r := s.submit(op{kind: opDelete, msg: Message{MsgID: "expire"}, dels: dels[i:j], wantMsgs: true})
		all = append(all, r.msgs...)
	}
	return all
}
