package hook

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

type fakeControl struct{ stopped []string }

func (f *fakeControl) Machines(context.Context) string { return "Machines:\n  alpha ram 1G/2G" }
func (f *fakeControl) List(context.Context) string {
	return "Machines:\n  alpha\nSessions:\n  @alpha/aaaaaaaa x"
}
func (f *fakeControl) Stop(_ context.Context, a string) string {
	f.stopped = append(f.stopped, a)
	return "Remote session " + a + ": stopped."
}

func (f *fakeControl) Result(_ context.Context, a string) string { return "result of " + a }
func (f *fakeControl) Peek(_ context.Context, a string) string   { return "peek at " + a }
func (f *fakeControl) Fetch(_ context.Context, a, cwd string) string {
	return "fetch " + a + " into " + cwd
}
func (f *fakeControl) Move(_ context.Context, a, m string) string { return "move " + a + " to " + m }
func (f *fakeControl) Wait(_ context.Context, a []string, anyOne bool, d time.Duration) string {
	return fmt.Sprintf("wait %v any=%v %s", a, anyOne, d)
}

func ctlPayload(prompt string) Payload {
	return Payload{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "s",
		ToolInput: ToolInput{SubagentType: "RemoteClaudeSession", Description: "d", Prompt: prompt}}
}

func TestControlCommands(t *testing.T) {
	spawned := 0
	fc := &fakeControl{}
	h := &Handler{Machine: "alpha", RemoteEnabled: true, Control: fc,
		Spawner: SpawnerFunc(func(context.Context, SpawnRequest) (SpawnResult, error) { spawned++; return SpawnResult{}, nil })}
	for _, tc := range []struct{ prompt, want string }{
		{"/machines", "Machines:"},
		{"@builder /result", "result of builder"},
		{"/wait a b", "wait [a b] any=false 10m0s"},
		{"/wait any 90 a b", "wait [a b] any=true 1m30s"},
		{"/wait any", "wait [any] any=false 10m0s"},
		{"  /list  ", "Sessions:"},
		{"@[REMOTE]beta/ab12cd34 /kill", "Remote session [REMOTE]beta/ab12cd34: stopped."},
		{"@builder /kill", "Remote session builder: stopped."},
		{"@beta/ab12cd34 /kill", "beta/ab12cd34"},
	} {
		out := h.PreToolUse(context.Background(), ctlPayload(tc.prompt))
		if !strings.Contains(out, `"permissionDecision":"deny"`) || !strings.Contains(out, Notice) || !strings.Contains(out, tc.want) {
			t.Fatalf("%q -> %s", tc.prompt, out)
		}
	}
	if spawned != 0 {
		t.Fatalf("a control command must never start a session (%d spawns)", spawned)
	}
	if len(fc.stopped) != 3 || fc.stopped[0] != "[REMOTE]beta/ab12cd34" {
		t.Fatalf("stop targets %v", fc.stopped)
	}
}

// A task that merely starts like a command, or mentions one, is still a task.
func TestControlLookalikesAreTasks(t *testing.T) {
	spawned := 0
	h := &Handler{Machine: "alpha", RemoteEnabled: true, Control: &fakeControl{},
		Spawner: SpawnerFunc(func(context.Context, SpawnRequest) (SpawnResult, error) {
			spawned++
			return SpawnResult{Alias: "x", ID: "alpha/aaaaaaaa"}, nil
		})}
	for _, prompt := range []string{"/machines please summarise", "run /list in the repo", "@builder /kill it with fire", "/kill", "do the /machines thing"} {
		h.PreToolUse(context.Background(), ctlPayload("--machine auto\n"+prompt))
		h.PreToolUse(context.Background(), ctlPayload(prompt))
	}
	if spawned != 10 {
		t.Fatalf("lookalikes should all be tasks: %d spawns of 10", spawned)
	}
}

func TestNoControlMeansTaskText(t *testing.T) {
	spawned := 0
	h := &Handler{Machine: "alpha", RemoteEnabled: true,
		Spawner: SpawnerFunc(func(context.Context, SpawnRequest) (SpawnResult, error) {
			spawned++
			return SpawnResult{Alias: "x", ID: "alpha/aaaaaaaa"}, nil
		})}
	h.PreToolUse(context.Background(), ctlPayload("/machines"))
	if spawned != 1 {
		t.Fatalf("without a Control, /machines is task text: %d", spawned)
	}
}
