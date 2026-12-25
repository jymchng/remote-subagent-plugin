package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// `rsap status --json` says how often the daemon wakes (PRD-40), once there is a second to measure.
func TestStatusHasWakeups(t *testing.T) {
	r := newRig(t, nil)
	until(t, long, "wakeups_per_second", func() bool { return r.d.status().WakeupsPerSecond != nil })
	st := r.d.status()
	if *st.WakeupsPerSecond <= 0 {
		t.Fatalf("%v wake-ups per second in a daemon that has just started", *st.WakeupsPerSecond)
	}
	b, _ := json.Marshal(st)
	if !strings.Contains(string(b), `"wakeups_per_second":`) {
		t.Fatalf("%s", b)
	}
	if time.Since(r.d.started) < time.Second {
		t.Fatal("a rate over less than a second")
	}
}
