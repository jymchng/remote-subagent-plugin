package router

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// Paced delivery (PRD-23). Claude Code drops cross-session messages that reach a session faster than about one
// a second. With pacing on, every local destination has an inbox: a message to a session that has had nothing
// for Interval is written at once; later ones wait for the next slot and are written together as one line, in
// the order they arrived. The caller is answered when its message has been written, so the mesh acknowledges
// (and the origin's spool forgets) a message only then.
//
// An inbox exists only while it is in use: it has a timer and no goroutine, and is deleted when a whole
// interval passes with nothing to write.

// Pacing configures the inboxes. Interval 0 turns pacing off.
type Pacing struct {
	Interval time.Duration // least time between two writes to one session
	MaxBatch int           // bytes of lines merged into one, default 64 KiB; a single longer line goes alone
	MaxQueue int           // messages waiting per session before new ones are refused as busy, default 1000
}

const (
	defaultMaxBatch = 64 << 10
	defaultMaxQueue = 1000
	maxInboxBytes   = 8 << 20
	inboxShards     = 64
)

var (
	inboxDepth     = obs.Default.NewGauge("rsap_inbox_depth", "Messages waiting for their session's next delivery slot.")
	inboxCoalesced = obs.Default.NewCounter("rsap_inbox_coalesced_total", "Messages delivered merged into another message's line.")
)

// Group ties messages that must not overtake each other: once one of them ends in a way that its sender will
// retry, the later ones are refused instead of being written ahead of the retry (P09-R2).
type Group struct{ broken atomic.Bool }

func (g *Group) isBroken() bool { return g != nil && g.broken.Load() }

// SetPacing changes the pacing at run time. Messages already waiting keep their slot.
func (r *Router) SetPacing(p Pacing) {
	if p.MaxBatch <= 0 {
		p.MaxBatch = defaultMaxBatch
	}
	if p.MaxQueue <= 0 {
		p.MaxQueue = defaultMaxQueue
	}
	r.pace.Store(&p)
}

// Paced reports whether pacing is on.
func (r *Router) Paced() bool { return r.pace.Load().Interval > 0 }

type inboxes struct {
	r      *Router
	active atomic.Int64 // inboxes in use: while 0 and pacing is off, dispatch does not look here
	shards [inboxShards]inboxShard
}

type inboxShard struct {
	mu sync.Mutex
	m  map[entity.ID]*inbox
}

// inbox is guarded by its shard's mu. Either busy is true (a write is in progress) or timer is armed.
type inbox struct {
	to    entity.Entity
	queue []*letter
	bytes int
	out   []*letter // being written
	busy  bool
	next  time.Time // no write before this
	timer *time.Timer
}

// letter is one waiting message.
type letter struct {
	key  string // sender and msg_id of a message from another machine, "" for a local one
	line []byte // rewritten, with the newline
	base Result
	who  []recipientOf // who to answer: more than one when the origin sent it again while it waited
}

type recipientOf struct {
	group *Group
	done  func(Result)
}

func (l *letter) broken() bool {
	for _, w := range l.who {
		if !w.group.isBroken() {
			return false
		}
	}
	return true
}

func (l *letter) answer(r *Router, res Result) {
	for _, w := range l.who {
		w.done(res)
	}
}

func (in *inboxes) shard(id entity.ID) *inboxShard { return &in.shards[shardIndex(id, inboxShards)] }

// offer writes the message now or queues it. key identifies a message that may be offered again while
// it waits.
func (in *inboxes) offer(ctx context.Context, to entity.Entity, line []byte, base Result, inline bool, key string, g *Group, queued func(), done func(Result)) {
	r, p := in.r, in.r.pace.Load()
	base = withTo(base, to.ID)
	who := recipientOf{g, done}
	s := in.shard(to.ID)
	s.mu.Lock()
	if g.isBroken() {
		s.mu.Unlock()
		r.reject(done, base, Unreachable, "an earlier message of the batch was not delivered")
		return
	}
	if r.closed.Load() {
		s.mu.Unlock()
		r.reject(done, base, Unreachable, "router closed")
		return
	}
	ib := s.m[to.ID]
	if ib == nil {
		if s.m == nil {
			s.m = map[entity.ID]*inbox{}
		}
		ib = &inbox{}
		s.m[to.ID] = ib
		in.active.Add(1)
	}
	ib.to = to
	if key != "" {
		for _, q := range [][]*letter{ib.out, ib.queue} {
			for _, l := range q {
				if l.key == key {
					l.who = append(l.who, who)
					s.mu.Unlock()
					return
				}
			}
		}
	}
	l := &letter{key: key, line: line, base: base, who: []recipientOf{who}}
	if !ib.busy && len(ib.queue) == 0 && !time.Now().Before(ib.next) {
		ib.busy, ib.out = true, []*letter{l}
		s.mu.Unlock()
		in.write(ctx, ib.to, s, ib, inline)
		return
	}
	if len(ib.queue) >= p.MaxQueue || ib.bytes+len(line) > maxInboxBytes {
		s.mu.Unlock()
		r.reject(done, base, Busy, "too many messages are waiting for this session")
		return
	}
	ib.queue = append(ib.queue, l)
	ib.bytes += len(line)
	inboxDepth.Add(1)
	if queued != nil {
		queued() // under the lock, so it is reported before the write is
	}
	s.mu.Unlock()
}

// fire runs when an inbox's timer does: write what waits, or drop the unused inbox.
func (in *inboxes) fire(s *inboxShard, ib *inbox) {
	s.mu.Lock()
	if ib.busy || s.m[ib.to.ID] != ib || time.Now().Before(ib.next) {
		s.mu.Unlock() // a late firing of a timer that has been replaced
		return
	}
	if len(ib.queue) == 0 {
		delete(s.m, ib.to.ID)
		in.active.Add(-1)
		s.mu.Unlock()
		return
	}
	ib.busy, ib.out = true, ib.take(in.r.pace.Load().MaxBatch)
	to := ib.to
	s.mu.Unlock()
	in.write(in.r.ctx, to, s, ib, true)
}

// take removes the messages of the next write: as many as merge into maxBatch bytes, at least one.
func (ib *inbox) take(maxBatch int) []*letter {
	n, size := 1, len(ib.queue[0].line)
	if len(ib.queue) > 1 && wire.Mergeable(trimNL(ib.queue[0].line)) {
		for n < len(ib.queue) && size+len(ib.queue[n].line) <= maxBatch && wire.Mergeable(trimNL(ib.queue[n].line)) {
			size += len(ib.queue[n].line)
			n++
		}
	} else {
		size = len(ib.queue[0].line)
	}
	out := ib.queue[:n:n]
	ib.queue = ib.queue[n:]
	ib.bytes -= size
	inboxDepth.Add(-int64(n))
	return out
}

func trimNL(b []byte) []byte { return b[:len(b)-1] }

// write sends ib.out through the shard, which also wakes a stopped session, and then opens the next slot.
func (in *inboxes) write(ctx context.Context, to entity.Entity, s *inboxShard, ib *inbox, inline bool) {
	out := ib.out // written by this call only until release
	line := wire.Mark(trimNL(out[0].line), out[0].base.MsgID)
	if len(out) > 1 {
		parts := make([]wire.Part, len(out))
		for i, l := range out {
			parts[i] = wire.Part{MsgID: l.base.MsgID, Line: trimNL(l.line)}
		}
		if merged, err := wire.Merge(parts, separator()); err == nil {
			line = merged
			inboxCoalesced.Add(uint64(len(out) - 1))
		} else { // cannot happen: take chose mergeable lines. Never lose the rest.
			in.finish(s, ib, out, Unreachable, "merge: "+err.Error())
			return
		}
	}
	line = append(line[:len(line):len(line)], '\n')
	in.r.dispatchNow(ctx, to, line, out[0].base, inline, func(res Result) { in.finish(s, ib, out, res.Result, res.Detail) })
}

func separator() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// finish answers the written messages, refuses the waiting ones that may not overtake a failed one, and arms
// the timer for the next slot.
func (in *inboxes) finish(s *inboxShard, ib *inbox, out []*letter, c Code, detail string) {
	r := in.r
	var refused []*letter
	s.mu.Lock()
	who := make([]*letter, len(out))
	for i, l := range out { // a repeat may still join l.who until the lock is released
		cp := *l
		who[i] = &cp
	}
	if c != Delivered && c != UnknownDestination && c != Moved {
		for _, l := range out {
			for _, w := range l.who {
				if w.group != nil {
					w.group.broken.Store(true)
				}
			}
		}
		keep := ib.queue[:0:0]
		for _, l := range ib.queue {
			if l.broken() {
				refused = append(refused, l)
				ib.bytes -= len(l.line)
			} else {
				keep = append(keep, l)
			}
		}
		ib.queue = keep
		inboxDepth.Add(-int64(len(refused)))
	}
	ib.busy, ib.out = false, nil
	wait := r.pace.Load().Interval
	ib.next = time.Now().Add(wait)
	if !r.closed.Load() {
		ib.timer = time.AfterFunc(wait, func() { in.fire(s, ib) })
	}
	s.mu.Unlock()
	for i, l := range who {
		if i > 0 {
			r.count(c) // the shard counted the line once
		}
		res := l.base
		res.Result, res.Detail = c, detail
		l.answer(r, res)
	}
	for _, l := range refused {
		r.count(Unreachable)
		res := l.base
		res.Result, res.Detail = Unreachable, "an earlier message of the batch was not delivered"
		l.answer(r, res)
	}
	if r.closed.Load() {
		in.close()
	}
}

// close answers every waiting message. The router is marked closed first, so nothing is queued after it.
func (in *inboxes) close() {
	for i := range in.shards {
		s := &in.shards[i]
		s.mu.Lock()
		var left []*letter
		for id, ib := range s.m {
			if ib.timer != nil {
				ib.timer.Stop()
			}
			left = append(left, ib.queue...)
			inboxDepth.Add(-int64(len(ib.queue)))
			ib.queue, ib.bytes = nil, 0
			delete(s.m, id)
			in.active.Add(-1)
		}
		s.mu.Unlock()
		for _, l := range left {
			in.r.count(Unreachable)
			res := l.base
			res.Result, res.Detail = Unreachable, "router closed"
			l.answer(in.r, res)
		}
	}
}
