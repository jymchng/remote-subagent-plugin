package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/hook"
)

// A session of this machine that is given no directory, from a shell or by --machine auto, gets one of its own that Claude
// Code trusts. Real Claude Code refuses to start in one that is not.
func TestALocalSessionWithoutADirectoryGetsATrustedOne(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	r := newRig(t, nil)
	gone := filepath.Join(home, "gone")
	for alias, caller := range map[string]string{"shell": "", "lost": gone} {
		res, err := spawnerAdapter{r.d}.Spawn(context.Background(), hook.SpawnRequest{Kind: hook.KindLocal, Alias: alias, Task: "x", CallerCwd: caller, Wait: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(r.d.cfg.WorkDir, alias)
		if e, _ := r.d.Registry.Get(res.ID); e == nil || e.Cwd != dir {
			t.Errorf("%s: works in %+v, want %s", alias, e, dir)
		}
		b, err := os.ReadFile(filepath.Join(home, ".claude.json"))
		if err != nil {
			t.Fatal(err)
		}
		var c struct {
			Projects map[string]struct{ HasTrustDialogAccepted bool }
		}
		if json.Unmarshal(b, &c) != nil || !c.Projects[dir].HasTrustDialogAccepted {
			t.Errorf("%s: %s is not trusted: %s", alias, dir, b)
		}
		if len(c.Projects) > 2 || c.Projects[gone].HasTrustDialogAccepted {
			t.Errorf("something else is trusted: %s", b)
		}
	}
	// One that has a directory keeps it, and nothing is trusted for it.
	own := t.TempDir()
	res, err := spawnerAdapter{r.d}.Spawn(context.Background(), hook.SpawnRequest{Kind: hook.KindLocal, Alias: "at", Task: "x", CallerCwd: own, Wait: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := r.d.Registry.Get(res.ID); e == nil || e.Cwd != own {
		t.Errorf("works in %+v, want %s", e, own)
	}
	if _, err := os.Stat(filepath.Join(r.d.cfg.WorkDir, "at")); err == nil {
		t.Error("made a directory that nobody needs")
	}
}
