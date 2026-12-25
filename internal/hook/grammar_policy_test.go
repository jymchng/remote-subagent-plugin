package hook

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func TestPolicyFlags(t *testing.T) {
	var got SpawnRequest
	h := &Handler{Machine: "alpha", RemoteEnabled: true, Spawner: SpawnerFunc(func(_ context.Context, r SpawnRequest) (SpawnResult, error) {
		got = r
		return SpawnResult{Alias: "w"}, nil
	})}
	h.PreToolUse(context.Background(), ctlPayload("--timeout 1d --idle-stop 0 --max-turns 3\ngo"))
	if got.Policy != (entity.Policy{Timeout: 24 * time.Hour, IdleStop: entity.None, MaxTurns: 3}) {
		t.Fatalf("%+v", got)
	}
	h.PreToolUse(context.Background(), ctlPayload("go"))
	if got.Policy != (entity.Policy{}) {
		t.Fatalf("%+v", got)
	}
	for _, p := range []string{"--timeout soon\ngo", "--idle-stop 30\ngo", "--max-turns many\ngo"} {
		got = SpawnRequest{}
		if out := h.PreToolUse(context.Background(), ctlPayload(p)); !strings.Contains(out, CodeBadValue) || got.Task != "" {
			t.Errorf("%q: %s", p, out)
		}
	}
}
