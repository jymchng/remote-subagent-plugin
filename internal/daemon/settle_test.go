package daemon

import (
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// A slow `claude agents` (seconds on a busy machine) must not hold back ready: reconcile runs
// beside the start, and Start waits for it at most initialSettle (S11).
func TestStartDoesNotWaitForSlowReconcile(t *testing.T) {
	const delay = 3 * time.Second
	t0 := time.Now()
	newRig(t, func(c *Config) {
		prev := c.SpawnerConfig
		c.SpawnerConfig = func(sc *spawn.Config) {
			prev(sc)
			sc.Env = append(sc.Env, "FAKE_AGENTS_DELAY_MS=3000")
		}
	})
	if took := time.Since(t0); took > delay-time.Second {
		t.Fatalf("Start took %s with `claude agents` taking %s: ready waited for reconcile", took, delay)
	}
}
