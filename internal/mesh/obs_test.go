package mesh

import (
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// The link totals behind rsap_link_frames_total never go backwards when a link drops, the probe
// RTT and member counts are measured, and the listener check sees a stopped listener.
func TestLinkTrafficRTTAndListener(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a := w.start("alpha", nil, true, nil)
	b := w.start("beta", []Peer{{Machine: "alpha", Addr: a.listenOn}}, false, nil)
	defer a.stop()
	eventually(t, 10*time.Second, "link up", func() bool { return len(a.m.Peers()) == 1 && len(b.m.Peers()) == 1 })
	eventually(t, 10*time.Second, "an RTT to beta", func() bool { return a.m.RTT("beta") > 0 })
	if mc := a.m.MemberCounts(); mc[meshproto.MemberAlive] != 2 {
		t.Fatalf("member counts %v", mc)
	}
	var before uint64
	eventually(t, 5*time.Second, "frames counted", func() bool {
		fi, fo, _, _, _ := a.m.LinkTraffic()
		before = fi + fo
		return fi > 0 && fo > 0
	})
	b.stop()
	eventually(t, 10*time.Second, "link down", func() bool { return len(a.m.Peers()) == 0 })
	fi, fo, _, _, _ := a.m.LinkTraffic()
	if fi+fo < before {
		t.Fatalf("link totals went backwards after the link dropped: %d < %d", fi+fo, before)
	}
	if !a.m.ListenerUp() {
		t.Fatal("listener reported down while it listens")
	}
	a.m.StopListening()
	if a.m.ListenerUp() {
		t.Fatal("listener reported up after StopListening")
	}
}
