package registry

import (
	"math/rand/v2"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
)

// lookupSeconds is rsap_registry_lookup_seconds (PRD-18 P18-R3). A lookup is a lock-free map read
// of a few tens of nanoseconds on the path of every message, so it is not timed there: any
// per-lookup bookkeeping (even one atomic counter to pick one lookup in 64) made Registry.Get
// 24% slower. SampleLookups times real lookups of the live snapshot instead, off that path.
var lookupSeconds = obs.Default.NewHistogram("rsap_registry_lookup_seconds",
	"Time of a registry lookup by ID or alias (sampled off the message path: SampleLookupsEvery, SampleLookupsN by ID and by alias).")

// What the daemon's sampler does: every SampleLookupsEvery it calls SampleLookups(SampleLookupsN).
const (
	SampleLookupsEvery = 10 * time.Second
	SampleLookupsN     = 32
)

// SampleLookups looks up n entities of the current snapshot chosen at random, by ID and, when
// they have one, by alias, and records how long each lookup took. It does nothing while metrics
// are off or the registry is empty.
func (r *Registry) SampleLookups(n int) {
	if !obs.Enabled() {
		return
	}
	snap := r.snap.Load()
	if snap.n == 0 {
		return
	}
	for i := 0; i < n; i++ {
		var id entity.ID
		var alias string
		for tries := 0; tries < nShards && id == ""; tries++ {
			sh := snap.ids[rand.IntN(nShards)]
			if sh == nil {
				continue
			}
			for k, e := range sh.m { // map order is random: the first is a random entity
				id, alias = k, e.Alias
				break
			}
		}
		if id == "" {
			return
		}
		t0 := time.Now()
		snap.Get(id)
		lookupSeconds.Since(t0)
		if alias != "" {
			t0 = time.Now()
			snap.ByAlias(alias)
			lookupSeconds.Since(t0)
		}
	}
}
