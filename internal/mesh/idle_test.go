package mesh

import (
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/spool"
)

// A message whose wake-up is lost still leaves: the look at the spool once a second finds it (PRD-40).
func TestMessageWithoutAWakeUpLeaves(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a := w.start("alpha", nil, true, nil)
	defer a.stop()
	b := w.start("beta", []Peer{{Addr: a.listenOn}}, true, nil)
	defer b.stop()
	eventually(t, 10*time.Second, "link", func() bool { return len(a.m.Peers()) == 1 && len(b.m.Peers()) == 1 })
	e := ent("beta", "bbbbbbbb", "")
	b.reg.Put(e)
	eventually(t, 10*time.Second, "beta's session on alpha", func() bool { _, ok := a.reg.Snapshot().Get(e.ID); return ok })
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	if _, err := a.sp.Append(spool.Message{MsgID: "quiet", Dest: e.ID, From: from, Line: line("quiet", "hello")}); err != nil {
		t.Fatal(err) // straight into the spool: nothing calls wake
	}
	eventually(t, 10*time.Second, "delivery without a wake-up", func() bool { return len(b.lines()) == 1 })
}
