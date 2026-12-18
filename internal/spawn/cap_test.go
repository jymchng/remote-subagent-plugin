package spawn

import (
	"fmt"
	"sync"
	"testing"
)

// P07-R10: at the cap a spawn is refused before claude is started, spawns racing for the last places
// cannot overshoot it, and a failed or stopped session gives its place back.
func TestMaxEntitiesRefusesBeforeStartingClaude(t *testing.T) {
	const limit, n = 3, 8
	w := newWorld(t, map[string]string{"FAKE_SPAWN_DELAY_MS": "80"}, func(c *Config) { c.MaxEntities = limit })
	errs, res := make([]error, n), make([]Result, n)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res[i], errs[i] = w.sp.Spawn(tctx(t), Request{Alias: fmt.Sprintf("m%d", i), Prompt: "x"})
		}()
	}
	wg.Wait()
	ok, first := 0, Result{}
	for i, err := range errs {
		switch {
		case err == nil:
			ok, first = ok+1, res[i]
		case CodeOf(err) != CodeRegistryFull:
			t.Fatalf("spawn %d: %v", i, err)
		}
	}
	if ok != limit {
		t.Fatalf("%d sessions started, the limit is %d", ok, limit)
	}
	if got := len(w.db()); got != limit {
		t.Fatalf("claude was started %d times", got)
	}
	if err := w.reg.Remove(first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.sp.Spawn(tctx(t), Request{Alias: "again", Prompt: "x"}); err != nil {
		t.Fatalf("a place was free: %v", err)
	}
	if w.sp.starting != 0 {
		t.Fatalf("%d spawns still counted as starting", w.sp.starting)
	}
}
