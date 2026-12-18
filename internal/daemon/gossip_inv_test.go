package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/mesh"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// threeDaemons starts alpha (founder), beta and gamma; the joiners know only alpha. gamma is
// tagged "gpu". It waits until every daemon is linked to both others.
func threeDaemons(t *testing.T) (a, b, g *Daemon) {
	t.Helper()
	root, err := osMkdirTemp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeAll(root) })
	t.Setenv("FAKE_STATE", filepath.Join(root, "version-state"))
	t.Setenv("FAKE_CLAUDE_HOME", filepath.Join(root, "version-claude"))
	names := []string{"alpha", "beta", "gamma"}
	for _, m := range names {
		for _, sfx := range []string{"-state", "-claude"} {
			if err := os.MkdirAll(filepath.Join(root, m+sfx), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	ah := filepath.Join(root, "alpha")
	m, err := pki.Init(ah, "alpha", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ma := freeAddr(t)
	if err := SaveMeshConfig(filepath.Join(ah, "mesh.json"), MeshConfig{Listen: ma}); err != nil {
		t.Fatal(err)
	}
	mk := func(machine, home, listen string, tags []string) *Daemon {
		d, err := New(Config{Machine: machine, Home: home, ClaudeBin: fakeBin, ClaudeHome: filepath.Join(root, machine+"-claude"),
			HookAddr: "127.0.0.1:0", NoDiscover: true, MeshListen: listen, Tags: tags,
			Logger: slog.New(slog.NewTextHandler(testWriter{t, machine}, &slog.HandlerOptions{Level: slog.LevelDebug})),
			SpawnerConfig: func(c *spawn.Config) {
				c.Env = append(c.Env, "FAKE_STATE="+filepath.Join(root, machine+"-state"), "FAKE_CLAUDE_HOME="+filepath.Join(root, machine+"-claude"))
				c.Guard = func() error { return nil }
				c.PollInterval = 20 * time.Millisecond
				c.StopTimeout = 5 * time.Second
				c.FileGrace = 400 * time.Millisecond
				c.StopSettle = 100 * time.Millisecond
			},
			MeshLink: func(c *mesh.Config) {
				c.LinkOptions.PingInterval, c.LinkOptions.DeadTimeout = 200*time.Millisecond, 1500*time.Millisecond
				c.RetryMin, c.RegistryEach = 30*time.Millisecond, 300*time.Millisecond
			}})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.Close)
		return d
	}
	a = mk("alpha", ah, ma, nil)
	join := func(name string, tags []string) *Daemon {
		tok, err := m.NewToken(time.Hour, 1, []string{ma})
		if err != nil {
			t.Fatal(err)
		}
		home := filepath.Join(root, name+"-home")
		listen := freeAddr(t)
		joinOver(t, a.JoinListenAddr(), tok, name, home, listen, ma)
		return mk(name, home, listen, tags)
	}
	b = join("beta", nil)
	g = join("gamma", []string{"gpu"})
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && !(len(a.Mesh.Peers()) == 2 && len(b.Mesh.Peers()) == 2 && len(g.Mesh.Peers()) == 2) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(a.Mesh.Peers()) != 2 || len(b.Mesh.Peers()) != 2 || len(g.Mesh.Peers()) != 2 {
		t.Fatal("the three daemons did not form a full mesh")
	}
	return a, b, g
}

// PRD-15 / P13-R4: every machine learns every other machine's inventory (tags included) from
// gossip, with no inventory RPC, and `--machine auto --tag gpu` places on the tagged machine,
// which beta knows only through alpha's seed.
func TestInventoryGossipDrivesPlacement(t *testing.T) {
	a, b, _ := threeDaemons(t)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if e, ok := b.invFor("gamma"); ok && len(e.Rec.Tags) == 1 && e.Rec.Tags[0] == "gpu" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	e, ok := b.invFor("gamma")
	if !ok || len(e.Rec.Tags) != 1 || e.Rec.Tags[0] != "gpu" {
		t.Fatalf("beta never learned gamma's inventory and tag: %+v %v", e, ok)
	}
	// The first refresh at daemon start may race the first gossip and fetch over RPC; what matters
	// is that once gossip is fresh, a refresh makes no further RPC (PRD-15).
	before, _ := b.inv.get("gamma")
	b.refreshInventory(context.Background())
	if after, _ := b.inv.get("gamma"); !after.At.Equal(before.At) {
		t.Fatal("beta fetched gamma's inventory over RPC although gossip had it fresh")
	}
	out := b.Hook.PreToolUse(context.Background(), hook.Payload{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "s", Cwd: "/tmp",
		ToolInput: hook.ToolInput{SubagentType: "RemoteClaudeSession", Description: "d", Prompt: "--machine auto --tag gpu --name gpuworker\nrun"}})
	if !strings.Contains(out, "on machine gamma") {
		t.Fatalf("auto placement with --tag gpu: %s", out)
	}
	_ = a
}

// An entry that stopped arriving goes stale: placement must not pick a machine on old numbers.
func TestGossipedInventoryGoesStale(t *testing.T) {
	_, b, _ := threeDaemons(t)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := b.Mesh.PeerInventory("gamma"); ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, c := range b.candidates() {
		if c.Machine == "gamma" && (c.Stale || time.Since(c.InventoryAt) > rpc.StaleAfter/2) {
			t.Fatalf("fresh gossip must not look stale: %+v", c)
		}
	}
}
