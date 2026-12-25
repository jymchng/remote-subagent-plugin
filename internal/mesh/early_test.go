package mesh

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// A power cut on the origin forgets a message that was delivered before it was on disk. Nobody was
// told that it was accepted, so its sender may send it again: under the same ID the session does not get it
// twice, under a new one it does, as any message sent twice. What follows comes in order.
func TestOriginForgetsADeliveredMessage(t *testing.T) {
	w, b, a := pair(t) // a, the origin, is the side that dials: it finds b again after its restart
	b.reg.Put(ent("alpha", "bbbbbbbb", "tester"))
	to, _ := entity.MakeID("alpha", "bbbbbbbb")
	from, _ := entity.MakeID("beta", "aaaaaaaa")
	eventually(t, 5*time.Second, "the origin knows tester", func() bool { _, ok := a.reg.Get(to); return ok })
	send := func(n *node, id, body string) {
		t.Helper()
		if res, d := n.m.Send(to, from, line(id, body), 0); res != ResultQueued {
			t.Fatal(res, d)
		}
	}
	send(a, "m1", "body-1")
	send(a, "m2", "body-2")
	eventually(t, 5*time.Second, "both delivered", func() bool { return len(b.lines()) == 2 && a.sp.Stats().TotalDepth == 0 })
	// The spool after the cut has no trace of m2 (spool.TestPowerCutBeforeTheFsyncForgetsOnlyTheUnanswered),
	// not even its sequence number: the same as an empty one.
	a.stop()
	if err := os.RemoveAll(a.dir + "/spool"); err != nil {
		t.Fatal(err)
	}
	a = w.start("beta", []Peer{{Machine: "alpha", Addr: b.listenOn}}, false, a)
	eventually(t, 5*time.Second, "linked again", func() bool { _, ok := a.reg.Get(to); return ok && len(a.m.Peers()) == 1 })
	send(a, "m2", "body-2") // the same ID
	send(a, "m2-again", "body-2")
	send(a, "m3", "body-3")
	send(a, "m4", "body-4")
	eventually(t, 5*time.Second, "all of them left the spool", func() bool { return a.sp.Stats().TotalDepth == 0 })
	var got []string
	for _, l := range b.lines() {
		i := strings.Index(l, "body-")
		got = append(got, l[i:i+6])
	}
	if s := strings.Join(got, " "); s != "body-1 body-2 body-2 body-3 body-4" {
		t.Fatalf("the session got %q", s)
	}
}

// The owner writes nothing about a message before the session has it: what a crash at that moment leaves in
// the filter lets the message through again. A delivery that fails leaves nothing either.
func TestNothingIsRecordedBeforeTheDelivery(t *testing.T) {
	for _, batch := range []bool{true, false} { // deliver_bin, and one message at a time
		t.Run(fmt.Sprint("batch=", batch), func(t *testing.T) {
			offerBatch = batch
			t.Cleanup(func() { offerBatch = true })
			a, b, to, from := knownPair(t)
			d := &deliverFrame{}
			d.To, d.MsgID = to, "m1"
			var tries atomic.Int32
			b.mu.Lock()
			b.deliver = func(entity.ID, []byte) (string, string) {
				for _, id := range []string{dedupID(d), "m1"} {
					if was, err := b.dd.Delivered("alpha", []string{id}); err != nil || was[0] {
						t.Errorf("recorded as delivered before the session had it: %v %v", was, err)
					}
				}
				if tries.Add(1) < 3 {
					return ResultUnreachable, "the session did not take it"
				}
				return ResultDelivered, ""
			}
			b.mu.Unlock()
			if res, _ := a.m.Send(to, from, line("m1", "x"), 0); res != ResultQueued {
				t.Fatal(res)
			}
			eventually(t, 5*time.Second, "delivered at the third attempt", func() bool { return a.sp.Stats().TotalDepth == 0 })
			if n := tries.Load(); n != 3 {
				t.Fatalf("%d attempts", n)
			}
			if was, _ := b.dd.Delivered("alpha", []string{dedupID(d)}); !was[0] {
				t.Fatal("the delivery was not recorded before the origin forgot the message")
			}
		})
	}
}

// A broadcast sends one message ID to several sessions of a machine: each gets it, whichever of them is
// first, and a repetition is dropped for each.
func TestOneMessageIDForTwoSessions(t *testing.T) {
	_, a, b := pair(t)
	s1, s2 := twoLanes(t)
	b.reg.Put(ent("beta", s1, "one"))
	b.reg.Put(ent("beta", s2, "two"))
	eventually(t, 5*time.Second, "alpha knows both", func() bool {
		_, x := a.reg.ByAlias("one")
		_, y := a.reg.ByAlias("two")
		return x && y
	})
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	for round := 0; round < 2; round++ {
		for _, s := range []string{s1, s2} {
			to, _ := entity.MakeID("beta", s)
			if res, _ := a.m.Send(to, from, line("all-1", "to everyone"), 0); res != ResultQueued {
				t.Fatal(res)
			}
			eventually(t, 5*time.Second, "answered", func() bool { return a.sp.Stats().TotalDepth == 0 })
		}
		if n := len(b.lines()); n != 2 {
			t.Fatalf("round %d: %d deliveries, want one for each session", round, n)
		}
	}
}

// A record of a build up to 2.14, which has the message ID alone, still stops a repetition.
func TestDedupRecordOfAnOlderBuild(t *testing.T) {
	a, b, to, from := knownPair(t)
	if err := b.dd.Done("alpha", "old-1"); err != nil {
		t.Fatal(err)
	}
	a.m.Send(to, from, line("old-1", "x"), 0)
	eventually(t, 5*time.Second, "answered", func() bool { return a.sp.Stats().TotalDepth == 0 })
	if n := len(b.lines()); n != 0 || a.m.Stats().Duplicates.Load() != 1 {
		t.Fatalf("%d deliveries, %d duplicates", n, a.m.Stats().Duplicates.Load())
	}
}

// The binary batch goes only to a peer whose hello announced it, in either direction: a build without it
// gets, and sends, deliver_batch.
func TestBinaryBatchOnlyToAPeerThatKnowsIt(t *testing.T) {
	for _, c := range []struct{ old, sender, owner string }{
		{"", "alpha", "beta"}, {"alpha", "alpha", "beta"}, {"alpha", "beta", "alpha"},
	} {
		t.Run(fmt.Sprintf("old=%s/%s-to-%s", c.old, c.sender, c.owner), func(t *testing.T) {
			w := newWorld(t, "alpha", "beta")
			w.cfgHook = func(n *node, cfg *Config) { cfg.noDeliverBin = n.name == c.old }
			a := w.start("alpha", nil, true, nil)
			defer a.stop()
			b := w.start("beta", []Peer{{Machine: "alpha", Addr: a.listenOn}}, false, nil)
			defer b.stop()
			nodes := map[string]*node{"alpha": a, "beta": b}
			s, o := nodes[c.sender], nodes[c.owner]
			o.reg.Put(ent(c.owner, "bbbbbbbb", "tester"))
			to, _ := entity.MakeID(c.owner, "bbbbbbbb")
			from, _ := entity.MakeID(c.sender, "aaaaaaaa")
			eventually(t, 5*time.Second, "the session is known", func() bool { _, ok := s.reg.Get(to); return ok })
			const n = 40
			sendN(t, s, to, from, "x", n)
			inOrderOnce(t, o, n)
			st := o.m.Stats()
			all, bin := st.BatchesIn.Load(), st.BinBatchesIn.Load()
			if all == 0 || (c.old == "" && bin != all) || (c.old != "" && bin != 0) {
				t.Fatalf("%d batches, %d of them binary", all, bin)
			}
		})
	}
}

// A binary batch is checked like a JSON one: a peer speaks only for its own sessions, to ours.
func TestBinaryBatchIsChecked(t *testing.T) {
	_, b, to, from := knownPair(t)
	h := b.m.handleDeliverBin("alpha")
	call := func(from, to entity.ID) error {
		d := deliverFrame{}
		d.MsgID, d.From, d.To, d.Line = "m", from, to, line("m", "x")
		_, err := h(context.Background(), binBatch(d))
		return err
	}
	if err := call("gamma/aaaaaaaa", to); err == nil {
		t.Error("a message from another machine's session was taken")
	}
	if err := call(from, "gamma/bbbbbbbb"); err == nil {
		t.Error("a message for another machine was taken")
	}
	if _, err := h(context.Background(), []byte("nonsense")); err == nil {
		t.Error("nonsense was taken")
	}
	if _, err := h(context.Background(), binBatch()); err != nil {
		t.Error("an empty batch:", err)
	}
	if n := len(b.lines()); n != 0 {
		t.Fatalf("%d deliveries", n)
	}
	if err := call(from, to); err != nil {
		t.Fatal(err)
	}
}

func binBatch(ds ...deliverFrame) []byte {
	b := meshproto.AppendDeliverBinHeader(nil, len(ds))
	for i := range ds {
		b = meshproto.AppendDeliverBin(b, &ds[i].Deliver, ds[i].Trace)
	}
	return b
}
