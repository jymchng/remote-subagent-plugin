package router

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func TestGroupMessageReachesEachMemberOnceAndNotTheSender(t *testing.T) {
	e := newEnv(t, nil)
	var socks []*fakeSession
	var ids []string
	for i := range 4 {
		s := e.add(t, fmt.Sprintf("0000000%d", i), nil)
		socks, ids = append(socks, listen(t, s.Socket)), append(ids, string(s.ID))
	}
	stopped := e.add(t, "000000f0", func(x *entity.Entity) { x.Status = entity.StatusStopped })
	if err := e.reg.GroupAdd("review", append(ids[:3:3], string(stopped.ID))...); err != nil { // 3 is not in it
		t.Fatal(err)
	}
	from := "uds:" + e.reg.Snapshot().All()[0].Socket // session 0 sends
	for i := range 20 {
		if r := e.send(t, "@group:review", line(from, "x", fmt.Sprintf("m%02d", i))); r.Result != Delivered || r.Recipients != 2 {
			t.Fatalf("result %+v", r)
		}
	}
	for _, s := range socks[1:3] {
		for i := range 20 {
			if got := s.next(t); !bytes.Contains(got, []byte(fmt.Sprintf(">m%02d<", i))) {
				t.Fatalf("message %d is %s", i, got)
			}
		}
	}
	for _, i := range []int{0, 1, 2, 3} {
		if n := len(socks[i].lines); n != 0 {
			t.Errorf("session %d got %d more", i, n)
		}
	}
	for dest, why := range map[string]string{"@group:none": "no group none", "@group:": "no group", "@group:empty": "no live members"} {
		_ = e.reg.GroupAdd("empty", string(stopped.ID))
		if r := e.send(t, dest, line(from, "x", "y")); r.Result != UnknownDestination || !strings.Contains(r.Detail, why) {
			t.Errorf("%s: %+v", dest, r)
		}
	}
	for _, x := range e.reg.Snapshot().All() { // the record of the group is no destination
		if _, ok := x.GroupBody(); ok {
			if r := e.send(t, string(x.ID), line(from, "x", "y")); r.Result != UnknownDestination {
				t.Errorf("a group record took a message: %+v", r)
			}
		}
	}
}

func TestGroupMessageFollowsAMemberThatMoved(t *testing.T) {
	var mu sync.Mutex
	sent := map[entity.ID]int{}
	e := newEnv(t, func(c *Config) {
		c.Waker = &fakeWaker{}
		c.Remote = func(to, _ entity.Entity, _ []byte, _ int, _ string) (Code, string) {
			mu.Lock()
			defer mu.Unlock()
			sent[to.ID]++
			if to.ID == "m3/00000001" {
				return Busy, "spool full"
			}
			return Queued, ""
		}
	})
	sender := e.add(t, "000000aa", nil)
	// one is in the group by its old and its new address, one has moved to where this registry knows nothing of yet, and
	// the machine of the third is not reachable
	a := e.add(t, "00000001", func(x *entity.Entity) { *x = x.Moved("m2/00000001") })
	b := e.add(t, "00000002", func(x *entity.Entity) { *x = x.Moved("m2/00000002") })
	for id, st := range map[entity.ID]entity.Status{"m2/00000001": entity.StatusIdle, "m2/00000003": entity.StatusUnreachable} {
		if err := e.reg.Put(entity.Entity{ID: id, Machine: "m2", Role: entity.RoleBG, Status: st}); err != nil {
			t.Fatal(err)
		}
	}
	_ = e.reg.GroupAdd("x", string(a.ID), string(b.ID), "m2/00000003")
	_ = e.reg.GroupAdd("x", "m2/00000001")
	r := decode(t, e.r.Handle(context.Background(), "@group:x", line("uds:"+sender.Socket, "x", "hi")))
	if r.Result != Queued || r.Recipients != 3 || len(r.Failed) != 0 {
		t.Errorf("result %+v", r)
	}
	if len(sent) != 3 || sent["m2/00000001"] != 1 || sent["m2/00000002"] != 1 || sent["m2/00000003"] != 1 {
		t.Errorf("sent %v", sent)
	}
	// what is not accepted is named
	if err := e.reg.Put(entity.Entity{ID: "m3/00000001", Machine: "m3", Role: entity.RoleBG, Status: entity.StatusIdle}); err != nil {
		t.Fatal(err)
	}
	_ = e.reg.GroupAdd("x", "m3/00000001")
	if r = e.send(t, "@group:x", line("uds:"+sender.Socket, "x", "hi")); r.Result != Partial || r.Detail != "not sent to 1 of 4: m3/00000001 (busy)" {
		t.Errorf("result %+v", r)
	}
}
