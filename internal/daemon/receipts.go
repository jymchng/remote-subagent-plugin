package daemon

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/mesh"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/router"
	"github.com/jymchng/remote-subagent-plugin/internal/spool"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// Receipts (PRD-23 P23-R5 to R7): what became of each message that a session or `rsap send` on this machine
// sent, for `rsap msg`, and a notice from @rsap to the sending session when one was dropped.
//
// The owner of a session on another machine acknowledges a message only when it has been written to the session,
// so the origin learns "written" from the acknowledgement. "Seen" is looked up when somebody asks.

// The states of a message.
const (
	MsgAccepted = "accepted" // waiting for the session's next delivery slot
	MsgQueued   = "queued"   // in the spool, for another machine
	MsgWritten  = "written"  // on the session's messaging socket, or in its resume prompt
	MsgSeen     = "seen"     // in the session's transcript
	MsgDropped  = "dropped"  // see Reason
)

var msgDropped = obs.Default.NewCounterVec("rsap_msg_dropped_total", "Messages sent from this machine that were not delivered and will not be, by reason.", "reason")

// Receipt is the state of one message to one recipient.
type Receipt struct {
	MsgID    string    `json:"msg_id"`
	From     entity.ID `json:"from"`
	To       string    `json:"to"`
	ToAlias  string    `json:"to_alias,omitempty"`
	State    string    `json:"state"`
	Reason   string    `json:"reason,omitempty"`
	Accepted time.Time `json:"accepted_at"`
	Updated  time.Time `json:"updated_at"`
}

const maxReceipts = 20000

type receipts struct {
	mu    sync.Mutex
	ttl   time.Duration
	byID  map[string][]*Receipt // one per recipient
	order []*Receipt            // oldest first
	told  map[entity.ID]*notices
	now   func() time.Time
}

// notices bounds what one session is told: a sender in a loop must not be buried in its own failures.
type notices struct {
	since time.Time
	n     int
}

const (
	noticesPer    = time.Minute
	noticesPerMax = 20
)

func newReceipts() *receipts {
	return &receipts{ttl: 24 * time.Hour, byID: map[string][]*Receipt{}, told: map[entity.ID]*notices{}, now: time.Now}
}

func (s *receipts) setTTL(d time.Duration) { s.mu.Lock(); s.ttl = d; s.prune(); s.mu.Unlock() }

func final(state string) bool { return state == MsgWritten || state == MsgSeen || state == MsgDropped }

// set records a state. A final state is not replaced by an earlier one: the acknowledgement of a message can
// overtake the report that it was queued.
func (s *receipts) set(msgID string, from entity.ID, to, state, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, r := range s.byID[msgID] {
		if r.To == to {
			if !final(r.State) || state == MsgSeen {
				r.State, r.Reason, r.Updated = state, reason, now
			}
			return
		}
	}
	r := &Receipt{MsgID: msgID, From: from, To: to, State: state, Reason: reason, Accepted: now, Updated: now}
	s.byID[msgID] = append(s.byID[msgID], r)
	s.order = append(s.order, r)
	s.prune()
}

func (s *receipts) prune() {
	cut := s.now().Add(-s.ttl)
	n := 0
	for n < len(s.order) && (len(s.order)-n > maxReceipts || s.order[n].Accepted.Before(cut)) {
		old := s.order[n]
		s.order[n] = nil
		n++
		l := s.byID[old.MsgID]
		for i, r := range l {
			if r == old {
				l = append(l[:i:i], l[i+1:]...)
				break
			}
		}
		if len(l) == 0 {
			delete(s.byID, old.MsgID)
		} else {
			s.byID[old.MsgID] = l
		}
	}
	s.order = s.order[n:]
	for id, t := range s.told {
		if s.now().Sub(t.since) > noticesPer {
			delete(s.told, id)
		}
	}
}

// drop marks what is queued for a destination as dropped (`rsap spool purge`).
func (s *receipts) drop(to entity.ID, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.order {
		if r.To == string(to) && r.State == MsgQueued {
			r.State, r.Reason, r.Updated = MsgDropped, reason, s.now()
		}
	}
}

// moved: the message now goes to the ID that its session has on another machine.
func (s *receipts) moved(msgID, old, to string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.byID[msgID] {
		if r.To == old {
			r.To, r.State, r.Updated = to, MsgQueued, s.now()
		}
	}
}

func (s *receipts) find(msgID string) []Receipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Receipt
	for _, r := range s.byID[msgID] {
		out = append(out, *r)
	}
	return out
}

// recent is the last n receipts of a sender, newest first.
func (s *receipts) recent(from entity.ID, n int) []Receipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Receipt
	for i := len(s.order) - 1; i >= 0 && len(out) < n; i-- {
		if s.order[i].From == from {
			out = append(out, *s.order[i])
		}
	}
	return out
}

// mayTell counts a notice to a session and reports whether it is within the limit.
func (s *receipts) mayTell(id entity.ID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.told[id]
	if t == nil || s.now().Sub(t.since) > noticesPer {
		t = &notices{since: s.now()}
		s.told[id] = t
	}
	t.n++
	return t.n <= noticesPerMax
}

// observeOutcome is the router's Observe: a message sent on this machine. @rsap's own notices are not
// observed, so a dropped notice causes no further one (P23-R7).
func (d *Daemon) observeOutcome(sender entity.Entity, line []byte, r router.Result) {
	switch r.Result {
	case router.Waiting:
		d.receipts.set(r.MsgID, sender.ID, r.To, MsgAccepted, "")
	case router.Moved:
		d.receipts.moved(r.MsgID, r.To, r.Detail)
	case router.Queued:
		d.receipts.set(r.MsgID, sender.ID, r.To, MsgQueued, "")
	case router.Delivered:
		d.receipts.set(r.MsgID, sender.ID, r.To, MsgWritten, "")
	default:
		reason, detail := string(r.Result), r.Detail
		if code, why, yes := d.refused(r.To, reason); yes {
			reason, detail = code, why
		}
		d.dropped(r.MsgID, sender.ID, r.To, reason, detail, line)
	}
}

// meshOutcome is the mesh's OnOutcome: a message that was in the spool.
func (d *Daemon) meshOutcome(m spool.Message, result string) {
	if strings.HasPrefix(m.MsgID, noticePrefix) {
		if result != mesh.ResultDelivered {
			d.log.Warn("a session was not told that its work is done", "from", m.From, "to", m.Dest, "result", result)
		}
		return
	}
	if result == mesh.ResultDelivered {
		d.receipts.set(m.MsgID, m.From, string(m.Dest), MsgWritten, "")
		return
	}
	if e, ok := d.Registry.Get(m.Dest); ok && result == mesh.ResultUnknownDestination && e.MovedTo() == "" && d.ctx != nil {
		// Its machine answers the same for a session that is gone and for one that takes no more messages.
		d.goRun(func() {
			reason, detail := d.refusedThere(d.ctx, *e)
			if reason == "" {
				reason, detail = result, "the session no longer exists"
			}
			d.dropped(m.MsgID, m.From, string(m.Dest), reason, detail, m.Line)
		})
		return
	}
	detail := "the session no longer exists"
	if result == mesh.ResultExpired {
		detail = "it waited too long for its machine"
	}
	d.dropped(m.MsgID, m.From, string(m.Dest), result, detail, m.Line)
}

func (d *Daemon) dropped(msgID string, from entity.ID, to, reason, detail string, line []byte) {
	d.receipts.set(msgID, from, to, MsgDropped, reason)
	msgDropped.With(reason).Inc()
	e, ok := d.Registry.Get(from)
	if !ok || e.Role == entity.RoleExt || e.Machine != d.cfg.Machine {
		return
	}
	switch e.Status { // a stopped session is not woken to hear this
	case entity.StatusIdle, entity.StatusBusy, entity.StatusStarting:
	default:
		return
	}
	if !d.receipts.mayTell(from) {
		return
	}
	body := ""
	if m, err := wire.Parse(line); err == nil {
		body = m.Body
	}
	if rs := []rune(body); len(rs) > 200 {
		body = string(rs[:200]) + "..."
	}
	why := reason
	if detail != "" {
		why += ": " + detail
	}
	d.tellSession(from, fmt.Sprintf("Your message to %s was not delivered (%s). msg_id %s. Send it again only if it still matters. It began:\n%s",
		d.nameOf(to), why, msgID, body), nil)
}

func (d *Daemon) nameOf(to string) string {
	if e, ok := d.Registry.Get(entity.ID(to)); ok && e.Alias != "" {
		return e.Alias + " (" + to + ")"
	}
	return to
}

// seenHere reports whether a message shows in the transcript of a session of this machine.
func (d *Daemon) seenHere(to entity.ID, msgID string) bool {
	e, ok := d.Registry.Get(to)
	return ok && d.Spawner.InTranscript(e.SessionID, wire.Marker(msgID)+" ")
}

// MsgReply answers "msg" (`rsap msg`).
type MsgReply struct {
	OpError
	Messages []Receipt `json:"messages"`
}

func (d *Daemon) msgOp(ctx context.Context, id, from string, n int) MsgReply {
	r := MsgReply{Messages: []Receipt{}}
	if id != "" {
		r.Messages = append(r.Messages, d.receipts.find(id)...)
		if len(r.Messages) == 0 { // sent before the daemon restarted, and still in the spool
			r.Messages = append(r.Messages, d.spooled(id)...)
		}
		if len(r.Messages) == 0 {
			r.OpError = opErr("not_found", "no message %q: receipts are kept on the sending machine for delivery.receipt_ttl and not across a restart of its daemon", id)
			return r
		}
	} else {
		dest, ok := d.resolve(from)
		if !ok || strings.HasPrefix(dest, "@") {
			r.OpError = opErr("not_found", "no session matches %q (see `rsap ls`)", from)
			return r
		}
		if n <= 0 {
			n = 20
		}
		r.Messages = append(r.Messages, d.receipts.recent(entity.ID(dest), n)...)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for i := range r.Messages {
		m := &r.Messages[i]
		if e, ok := d.Registry.Get(entity.ID(m.To)); ok {
			m.ToAlias = e.Alias
		}
		if m.State != MsgWritten {
			continue
		}
		seen := false
		if to := entity.ID(m.To); strings.HasPrefix(m.To, d.cfg.Machine+"/") {
			seen = d.seenHere(to, m.MsgID)
		} else if d.Mesh != nil {
			seen, _ = d.Mesh.AskSeen(ctx, to, m.MsgID)
		}
		if seen {
			m.State, m.Updated = MsgSeen, time.Now()
			d.receipts.set(m.MsgID, m.From, m.To, MsgSeen, "")
		}
	}
	sort.SliceStable(r.Messages, func(i, j int) bool { return r.Messages[i].Accepted.After(r.Messages[j].Accepted) })
	return r
}

func (d *Daemon) spooled(id string) (out []Receipt) {
	if d.Spool == nil {
		return nil
	}
	for _, dest := range d.Spool.Dests() {
		for _, m := range d.Spool.Pending(dest, 0) {
			if m.MsgID == id {
				out = append(out, Receipt{MsgID: id, From: m.From, To: string(dest), State: MsgQueued, Accepted: m.Enqueued, Updated: m.Enqueued})
			}
		}
	}
	return out
}
