package daemon

import (
	"context"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
)

func remoteSpawn(d *Daemon, machine, name string) string {
	return d.Hook.PreToolUse(context.Background(), hook.Payload{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "s", Cwd: "/tmp",
		ToolInput: hook.ToolInput{SubagentType: "RemoteClaudeSession", Description: "d", Prompt: "--machine " + machine + " --name " + name + "\nwait"}})
}

func localSpawn(d *Daemon, name string) string {
	return d.Hook.PreToolUse(context.Background(), hook.Payload{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "s", Cwd: "/tmp",
		ToolInput: hook.ToolInput{SubagentType: "LocalClaudeSession", Description: "d", Prompt: "--name " + name + "\nwait"}})
}

// P07-R4, D18: a duplicate alias is refused with alias_taken by the reservation round alone. alpha's
// own registry is made blind to the session beta started (so neither its early check nor its local
// reservation can refuse), and the round must be refused by the members that do hold the alias.
func TestAliasQuorumRefusesADuplicateAcrossMachines(t *testing.T) {
	a, b, g := threeDaemons(t)
	if out := remoteSpawn(g, "beta", "dup"); !strings.Contains(out, "Started [REMOTE] dup on machine beta") {
		t.Fatalf("first spawn: %s", out)
	}
	waitFor(t, 10*time.Second, "alpha and gamma learned dup", func() bool {
		_, ok1 := a.Registry.ByAlias("dup")
		_, ok2 := g.Registry.ByAlias("dup")
		return ok1 && ok2
	})
	a.Mesh.DropRegistryFramesForTest(true)
	defer a.Mesh.DropRegistryFramesForTest(false)
	if e, ok := a.Registry.ByAlias("dup"); ok {
		_ = a.Registry.Remove(e.ID)
	}
	if _, ok := a.Registry.ByAlias("dup"); ok {
		t.Fatal("test setup: alpha must not know the alias")
	}
	out := localSpawn(a, "dup")
	if strings.Contains(out, "Started") || !strings.Contains(out, "alias_taken") {
		t.Fatalf("a duplicate alias must be refused by the round: %s", out)
	}
	if !strings.Contains(out, "other machine") {
		t.Fatalf("the refusal must come from the reservation round, not a local check: %s", out)
	}
	if n := countAlias(a, b, g, "dup"); n != 1 {
		t.Fatalf("exactly one session holds dup, found %d", n)
	}
}

func countAlias(a, b, g *Daemon, alias string) int {
	n := 0
	for _, d := range []*Daemon{a, b, g} {
		for _, e := range d.Registry.Snapshot().All() {
			if e.Machine == d.cfg.Machine && e.Alias == alias {
				n++
			}
		}
	}
	return n
}

// Partition fallback: when the other members cannot be reached, the spawn still proceeds on the local
// reservation (P07-R4) instead of failing.
func TestAliasQuorumFallsBackWhenMembersAreAway(t *testing.T) {
	a, b, g := threeDaemons(t)
	b.Close()
	g.Close()
	waitFor(t, 15*time.Second, "alpha sees no live peers", func() bool { return len(a.Mesh.Peers()) == 0 })
	if err := a.aliasQuorum(context.Background(), "lonely", "alpha/00000001"); err != nil {
		t.Fatalf("with no member reachable the round must fall back, got %v", err)
	}
}

// A refusal by a majority is alias_taken; a single refusal out of three is not enough on its own to
// refuse when the claimant and the other member grant.
func TestAliasQuorumMajority(t *testing.T) {
	a, b, g := threeDaemons(t)
	// Only beta may know about "taken" at first. Without this, beta's frame could reach gamma before alpha asks, and gamma
	// rightly refused too (release v2.8.0, run 51061441921).
	for _, d := range []*Daemon{a, g} {
		d.Mesh.DropRegistryFramesForTest(true)
	}
	// beta already holds "taken" for a live entity: its refusal is one of two members asked
	held := entity.Entity{ID: "beta/00000009", Machine: "beta", Alias: "taken", Role: entity.RoleBG, Status: entity.StatusIdle}
	if err := b.Registry.Put(held); err != nil {
		t.Fatal(err)
	}
	// alpha asks: gamma grants, beta refuses -> alpha + gamma = 2 of 3, a majority, so it proceeds
	if err := a.aliasQuorum(context.Background(), "taken", "alpha/00000002"); err != nil {
		t.Fatalf("2 of 3 granted, expected success: %v", err)
	}
	for _, d := range []*Daemon{a, g} {
		d.Mesh.DropRegistryFramesForTest(false)
	}
	// now gamma also refuses (it holds the alias too): 2 refusals of 2 asked -> alpha alone is not a majority
	heldG := entity.Entity{ID: "gamma/00000009", Machine: "gamma", Alias: "taken", Role: entity.RoleBG, Status: entity.StatusIdle}
	if e, ok := g.Registry.ByAlias("taken"); ok && e.ID != heldG.ID {
		_ = g.Registry.Remove(e.ID)
	}
	if err := g.Registry.Put(heldG); err != nil {
		t.Fatal(err)
	}
	// Two holders of one alias is a conflict the mesh settles by itself: the registries sync and the
	// loser is renamed (P07-R4). Until both members have learned the winner, the loser's machine can
	// hold no "taken" at all and grant. Asking in that window made this test flaky (release v2.3.0,
	// run 50368416318); ask once beta and gamma agree on the holder, when both must refuse.
	waitFor(t, 15*time.Second, "beta and gamma agree on the holder of taken", func() bool {
		hb, okb := b.Registry.AliasHeld("taken")
		hg, okg := g.Registry.AliasHeld("taken")
		return okb && okg && hb == hg
	})
	err := a.aliasQuorum(context.Background(), "taken", "alpha/00000003")
	if err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("a majority refused, expected alias_taken, got %v", err)
	}
}

func waitFor(t *testing.T, d time.Duration, what string, f func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if f() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// P07-R4: the session that loses an alias race after a partition is renamed <alias>-<4hex> and is
// told so by a cross-session message through the router.
func TestRenamedLoserIsToldByMessage(t *testing.T) {
	a, _, _ := threeDaemons(t)
	mine := entity.Entity{ID: "alpha/abcd1234", Machine: "alpha", Alias: "racer", Role: entity.RoleBG, Label: entity.LabelLocal,
		Status: entity.StatusIdle, Socket: a.cfg.Home + "/racer.sock"}
	if err := a.Registry.Put(mine); err != nil {
		t.Fatal(err)
	}
	sess := listenSession(t, mine)
	// beta announces an earlier claim on the same alias (as it would after a partition heals)
	theirs := entity.Entity{ID: "beta/11112222", Machine: "beta", Alias: "racer", Role: entity.RoleBG, Status: entity.StatusIdle, AliasAt: 1}
	a.Registry.ReplaceMachine("beta", []entity.Entity{theirs})
	got, _ := a.Registry.Get(mine.ID)
	if got.Alias != "racer-abcd" {
		t.Fatalf("loser alias %q, want racer-abcd", got.Alias)
	}
	line := sess.next(t)
	if !strings.Contains(line, "racer-abcd") || !strings.Contains(line, "racer") {
		t.Fatalf("the session was not told its new name: %s", line)
	}
	// a real cross-session message, not escaped text (threat review S-14), from @rsap
	m, err := wire.Parse([]byte(line))
	if err != nil {
		t.Fatalf("not a cross-session line: %v: %s", err, line)
	}
	if !m.Tagged || !strings.Contains(m.Body, "racer-abcd") || strings.Contains(m.Body, "&lt;") {
		t.Fatalf("the notice is not a cross-session message: %+v", m)
	}
}
