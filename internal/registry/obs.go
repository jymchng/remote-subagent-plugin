package registry

import (
	"sync/atomic"

	"github.com/jymchng/remote-subagent-plugin/internal/obs"
)

// lookupSeconds is rsap_registry_lookup_seconds (PRD-18 P18-R3). A lookup is a lock-free map read
// of a few tens of nanoseconds, so timing every one would cost more than the lookup itself: one in
// lookupSampleEvery is timed.
var lookupSeconds = obs.Default.NewHistogram("rsap_registry_lookup_seconds",
	"Time of a registry lookup by ID or alias (one in 64 lookups is timed).")

const lookupSampleEvery = 64

var lookupTick atomic.Uint64

func sampleLookup() bool {
	return obs.Enabled() && lookupTick.Add(1)%lookupSampleEvery == 0
}
