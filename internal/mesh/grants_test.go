package mesh

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// A member grants an alias, restarts, and must still refuse a later claim by somebody else, accept
// the same claimant again, and forget the grant once it has expired or been cancelled.
func TestAliasGrantsSurviveARestart(t *testing.T) {
	w := newWorld(t, "alpha")
	file := filepath.Join(t.TempDir(), "grants.json")
	now := time.Now()
	w.cfgHook = func(n *node, cfg *Config) {
		cfg.GrantsFile = file
		cfg.Now = func() time.Time { return now }
	}
	n := w.start("alpha", nil, false, nil)
	restart := func() { n.stop(); n = w.start("alpha", nil, false, n) }
	defer func() { n.stop() }()
	first := meshproto.AliasReserve{Alias: "build", ID: "beta/11111111", Stamp: 10}
	second := meshproto.AliasReserve{Alias: "build", ID: "gamma/22222222", Stamp: 20}
	if !n.m.grantAlias("beta", first).Granted {
		t.Fatal("first claim refused")
	}
	restart()
	if r := n.m.grantAlias("gamma", second); r.Granted || r.Holder != first.ID {
		t.Fatalf("after a restart the alias was handed to a second claimant: %+v", r)
	}
	if !n.m.grantAlias("beta", first).Granted {
		t.Fatal("the holder was refused its own alias")
	}
	n.m.cancelAlias(first)
	restart()
	if !n.m.grantAlias("gamma", second).Granted {
		t.Fatal("a cancelled grant came back")
	}
	now = now.Add(GrantTTL + time.Second)
	restart()
	if len(n.m.alias.grants) != 0 {
		t.Fatal("an expired grant was restored")
	}
	if err := os.WriteFile(file, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	restart() // a damaged file must not stop the daemon
	if !n.m.grantAlias("beta", first).Granted {
		t.Fatal("claim refused after a damaged file")
	}
}
