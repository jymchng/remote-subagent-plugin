package obs

import (
	"strings"
	"time"
)

// Process-wide families shared by more than one package (P18-R3). Label values are bounded:
// label is local|remote, result is "ok" or a stable error code, event and decision are fixed
// words.
var (
	SpawnTotal = Default.NewCounterVec("rsap_spawn_total",
		"Sessions this machine started (or failed to start), by label and result (ok or an error code).", "label", "result")
	SpawnSeconds = Default.NewHistogram("rsap_spawn_seconds",
		"Time to start a session on this machine, from request to the session being registered (and its first reply when waited for).")
	SpawnInflight = Default.NewGauge("rsap_spawn_inflight", "Spawns on this machine in progress.")

	HookRequests = Default.NewCounterVec("rsap_hook_requests_total",
		"Hook calls by event (pretooluse, sessionstart) and decision (passthrough, deny, error, context).", "event", "decision")
	HookSeconds = Default.NewHistogram("rsap_hook_seconds", "Time to answer a hook call.")
)

// SpawnStarted marks a spawn in progress; call the returned func with its result ("ok" or an
// error code) when it ends.
func SpawnStarted(label string) func(result string) {
	t0 := time.Now()
	SpawnInflight.Add(1)
	return func(result string) {
		SpawnInflight.Add(-1)
		SpawnSeconds.Since(t0)
		if result == "" {
			result = "ok"
		}
		SpawnTotal.With(strings.ToLower(label), result).Inc()
	}
}
