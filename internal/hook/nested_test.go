package hook

import (
	"context"
	"strings"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

type countSpawner struct {
	n    int
	last SpawnRequest
}

func (c *countSpawner) Spawn(_ context.Context, r SpawnRequest) (SpawnResult, error) {
	c.n++
	c.last = r
	return SpawnResult{Alias: r.Alias, ID: "alpha/0000beef", Machine: "alpha", Label: entity.LabelLocal}, nil
}

func TestOnlySessionsWithTheRightStartOthers(t *testing.T) {
	sessions := map[string]entity.Entity{
		"fg":    {ID: "alpha/00000001", Role: entity.RoleFG},
		"plain": {ID: "alpha/00000002", Role: entity.RoleBG, Label: entity.LabelLocal},
		"coord": {ID: "alpha/00000003", Role: entity.RoleBG, Label: entity.LabelRemote, Grant: 1, Depth: 1},
	}
	sp := &countSpawner{}
	h := &Handler{Spawner: sp, Machine: "alpha", RemoteEnabled: true,
		Session: func(id string) (entity.Entity, bool) { e, ok := sessions[id]; return e, ok }}
	call := func(session, prompt string) string {
		return h.PreToolUse(context.Background(), Payload{SessionID: session, HookEventName: "PreToolUse", ToolName: "Agent",
			ToolInput: ToolInput{SubagentType: "LocalClaudeSession", Description: "d", Prompt: prompt}})
	}
	if out := call("plain", "do it"); !strings.Contains(out, "depth_exceeded") || sp.n != 0 {
		t.Fatalf("a session without the right: %d spawns, %s", sp.n, out)
	}
	if out := call("plain", "@alpha/00000003 /kill"); !strings.Contains(out, "depth_exceeded") {
		t.Fatalf("control commands need the right as well: %s", out)
	}
	for _, s := range []string{"fg", "coord", "unknown"} {
		before := sp.n
		if out := call(s, "--allow-spawn 2\ndo it"); strings.Contains(out, "RSAP ERROR") || sp.n != before+1 {
			t.Errorf("%s: %s", s, out)
		}
		if sp.last.AllowSpawn != 2 {
			t.Errorf("%s: --allow-spawn did not arrive: %+v", s, sp.last)
		}
	}
	// other subagent types are none of our business, whoever calls
	if out := h.PreToolUse(context.Background(), Payload{SessionID: "plain", ToolName: "Agent", ToolInput: ToolInput{SubagentType: "Explore", Prompt: "x"}}); out != "" {
		t.Errorf("Explore: %s", out)
	}
	if out := call("fg", "--allow-spawn many\ndo it"); !strings.Contains(out, "bad_flag_value") {
		t.Errorf("a bad value: %s", out)
	}

	// SessionStart: the full text, the short one, nothing
	ctxOf := func(session, env string) string { return h.SessionStart(Payload{SessionID: session, SpawnDepth: env}) }
	if s := ctxOf("fg", ""); !strings.Contains(s, "--allow-spawn") || !strings.Contains(s, "Sessions you can message now") {
		t.Error("the foreground context lacks --allow-spawn")
	}
	for name, s := range map[string]string{"registered": ctxOf("coord", "1"), "not registered yet": ctxOf("new", "1"), "two levels": ctxOf("new", "2")} {
		if !strings.Contains(s, "you may start") || EstimateTokens(s) > 300 {
			t.Errorf("%s: %d tokens: %s", name, EstimateTokens(s), s)
		}
	}
	if s := ctxOf("plain", "0") + ctxOf("new", "0"); s != "" {
		t.Errorf("a session without the right is told about spawning: %s", s)
	}
}
