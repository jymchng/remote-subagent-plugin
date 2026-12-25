package hook

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

var update = flag.Bool("update", false, "rewrite golden files")

func golden(t *testing.T, name, got string) {
	t.Helper()
	got = strings.TrimRight(got, "\n")
	path := filepath.Join("golden", name)
	if *update {
		if err := os.WriteFile(path, []byte(got+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create)", err)
	}
	if strings.TrimRight(string(want), "\n") != got {
		t.Fatalf("golden %s differs.\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

type fakeSpawner struct {
	mu   sync.Mutex
	reqs []SpawnRequest
	res  SpawnResult
	err  error
}

func (f *fakeSpawner) Spawn(_ context.Context, r SpawnRequest) (SpawnResult, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r)
	f.mu.Unlock()
	return f.res, f.err
}

func (f *fakeSpawner) last() SpawnRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1]
}

func (f *fakeSpawner) n() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.reqs) }

const callerID = entity.ID("box/0a1b2c3d")

func newHandler(sp Spawner) *Handler {
	return &Handler{
		Spawner: sp, Machine: "box", Rand: func() string { return "ab12" },
		Session: func(id string) (entity.Entity, bool) {
			if id == "fg-session" {
				return entity.Entity{ID: callerID, Alias: "main", Role: entity.RoleFG, Status: entity.StatusBusy}, true
			}
			return entity.Entity{}, false
		},
		PeerPath: func(e entity.Entity) string { return "/home/u/.rsap/peers/" + e.ID.FileSafe() + ".sock" },
		PeersDir: "/home/u/.rsap/peers",
	}
}

func agentPayload(subagent, prompt string) Payload {
	return Payload{
		SessionID: "fg-session", Cwd: "/work", PermissionMode: "acceptEdits", HookEventName: "PreToolUse", ToolName: "Agent",
		ToolInput: ToolInput{Description: "builder", Prompt: prompt, SubagentType: subagent},
	}
}

var goodResult = SpawnResult{
	Label: entity.LabelLocal, Machine: "box", Alias: "builder", ID: "box/9f8e7d6c",
	Model: "claude-sonnet-5-5", Agent: "Explore", Status: entity.StatusIdle,
	Peer:       "/home/u/.rsap/peers/box-9f8e7d6c.sock",
	AliasPeer:  "/home/u/.rsap/peers/alias:builder.sock",
	FirstReply: "PONG: ready.\nSecond line.",
}

type denyOut struct {
	HookSpecificOutput struct {
		HookEventName, PermissionDecision, PermissionDecisionReason string
	}
}

func parseDeny(t *testing.T, s string) denyOut {
	t.Helper()
	var d denyOut
	if err := json.Unmarshal([]byte(s), &d); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, s)
	}
	return d
}

func TestPreToolUseGoldenDeny(t *testing.T) {
	sp := &fakeSpawner{res: goodResult}
	h := newHandler(sp)
	out := h.PreToolUse(context.Background(), agentPayload("LocalClaudeSession", "--name builder --model claude-sonnet-5-5 --agent Explore\nBuild X"))
	golden(t, "pretooluse-local-deny.json", out)
	d := parseDeny(t, out)
	if d.HookSpecificOutput.HookEventName != "PreToolUse" || d.HookSpecificOutput.PermissionDecision != "deny" {
		t.Fatalf("bad envelope: %s", out)
	}
	if !strings.HasPrefix(d.HookSpecificOutput.PermissionDecisionReason, "[DO NOT BE ALARMED]") {
		t.Fatalf("reason must start with the notice: %q", d.HookSpecificOutput.PermissionDecisionReason)
	}
	r := sp.last()
	if r.Kind != KindLocal || r.Alias != "builder" || r.Model != "claude-sonnet-5-5" || r.Agent != "Explore" || r.Mode != "auto" ||
		r.Task != "Build X"+ReplyNote("main (box/0a1b2c3d)", true) || r.Parent != callerID || r.CallerSession != "fg-session" || r.CallerCwd != "/work" ||
		r.CallerAddress != "uds:/home/u/.rsap/peers/box-0a1b2c3d.sock" || r.Wait != DefaultWait {
		t.Fatalf("unexpected request: %+v", r)
	}
}

// A spawned session must be told that it will be messaged and how to answer: without it, Claude
// Code's auto-mode check denied its replies (Wave 5 two-machine run).
func TestSpawnedTaskCarriesReplyNote(t *testing.T) {
	sp := &fakeSpawner{res: goodResult}
	h := newHandler(sp)
	h.PreToolUse(context.Background(), agentPayload("LocalClaudeSession", "Build X"))
	task := sp.last().Task
	if !strings.HasPrefix(task, "Build X\n\n[RSAP] ") || !strings.Contains(task, "main (box/0a1b2c3d)") ||
		!strings.Contains(task, `SendMessage(to="<the from address of that message>"`) {
		t.Fatalf("task without the reply note: %q", task)
	}
	h.Session = nil // the caller is unknown: the note is still there, without a name
	h.PreToolUse(context.Background(), agentPayload("LocalClaudeSession", "Build Y"))
	if task = sp.last().Task; task != "Build Y"+ReplyNote("", false) || !strings.Contains(task, "The session that started you may send") {
		t.Fatalf("task without caller: %q", task)
	}
}

func TestPreToolUseGoldenNoReplyAndNote(t *testing.T) {
	res := goodResult
	res.FirstReply = ""
	res.Model, res.Agent = "", ""
	res.Status = entity.StatusBusy
	h := newHandler(&fakeSpawner{res: res})
	out := h.PreToolUse(context.Background(), agentPayload("local", "--machine x\ngo"))
	if !strings.Contains(parseDeny(t, out).HookSpecificOutput.PermissionDecisionReason, "machine_on_local") {
		t.Fatalf("want machine_on_local error: %s", out)
	}
	out = h.PreToolUse(context.Background(), agentPayload("local", "--model opus\ngo"))
	golden(t, "pretooluse-local-noreply.json", out)
}

func TestPreToolUseGoldenErrors(t *testing.T) {
	h := newHandler(&fakeSpawner{err: &Error{Code: "alias_taken", Msg: "alias builder is already in use"}})
	golden(t, "pretooluse-error-spawner.json", h.PreToolUse(context.Background(), agentPayload("LocalClaudeSession", "--name builder\nx")))
	golden(t, "pretooluse-error-machine.json", h.PreToolUse(context.Background(), agentPayload("LocalClaudeSession", "--machine gpu1\nx")))
	golden(t, "pretooluse-error-unknownflag.json", h.PreToolUse(context.Background(), agentPayload("LocalClaudeSession", "--speed 9\nx")))

	// A plain error without a code maps to spawn_failed.
	h = newHandler(&fakeSpawner{err: errors.New("claude: exit status 1")})
	out := h.PreToolUse(context.Background(), agentPayload("LocalClaudeSession", "x"))
	if !strings.Contains(out, "spawn_failed") {
		t.Fatalf("want spawn_failed: %s", out)
	}
	// An error that wraps a code in its text prefix keeps the code once.
	h = newHandler(&fakeSpawner{err: codeErr("no_claude")})
	out = h.PreToolUse(context.Background(), agentPayload("LocalClaudeSession", "x"))
	if strings.Count(out, "no_claude") != 1 {
		t.Fatalf("code should appear once: %s", out)
	}
}

type codeErr string

func (c codeErr) Error() string     { return string(c) + ": claude is not installed" }
func (c codeErr) ErrorCode() string { return string(c) }

func TestPreToolUseProceeds(t *testing.T) {
	sp := &fakeSpawner{res: goodResult}
	base := func() *Handler { return newHandler(sp) }
	tests := []struct {
		name string
		h    *Handler
		p    Payload
	}{
		{"non-Agent tool", base(), Payload{ToolName: "Bash", ToolInput: ToolInput{SubagentType: "LocalClaudeSession"}}},
		{"other subagent", base(), agentPayload("general-purpose", "x")},
		{"empty subagent", base(), agentPayload("", "x")},
		{"similar name", base(), agentPayload("localish", "x")},
		{"RSAP_DISABLE env", func() *Handler {
			h := base()
			h.Getenv = func(k string) string {
				if k == "RSAP_DISABLE" {
					return "1"
				}
				return ""
			}
			return h
		}(), agentPayload("LocalClaudeSession", "x")},
		{"RSAP_DISABLE transport", base(), func() Payload { p := agentPayload("LocalClaudeSession", "x"); p.Disabled = true; return p }()},
		{"unconfigured", func() *Handler { h := base(); h.Configured = func() bool { return false }; return h }(), agentPayload("LocalClaudeSession", "x")},
		{"wrong event", base(), func() Payload {
			p := agentPayload("LocalClaudeSession", "x")
			p.HookEventName = "PostToolUseFailure"
			return p
		}()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if out := tt.h.PreToolUse(context.Background(), tt.p); out != "" {
				t.Fatalf("want empty answer, got %s", out)
			}
		})
	}
	if sp.n() != 0 {
		t.Fatalf("spawner was called %d times for calls that are not ours", sp.n())
	}
}

func TestPreToolUseTaskToolAndNamespacedType(t *testing.T) {
	sp := &fakeSpawner{res: goodResult}
	h := newHandler(sp)
	for _, tool := range []string{"Agent", "Task"} {
		for _, st := range []string{"LocalClaudeSession", "LOCAL", "plugin:LocalClaudeSession", "rsap:local"} {
			p := agentPayload(st, "x")
			p.ToolName = tool
			if out := h.PreToolUse(context.Background(), p); !strings.Contains(out, "[DO NOT BE ALARMED]") {
				t.Fatalf("%s/%s not answered: %s", tool, st, out)
			}
		}
	}
}

func TestRemoteNotOfferedInW1(t *testing.T) {
	sp := &fakeSpawner{res: goodResult}
	h := newHandler(sp)
	out := h.PreToolUse(context.Background(), agentPayload("RemoteClaudeSession", "--machine gpu1\nx"))
	d := parseDeny(t, out).HookSpecificOutput
	if d.PermissionDecision != "deny" || !strings.Contains(d.PermissionDecisionReason, "remote_unavailable") {
		t.Fatalf("want remote_unavailable deny: %s", out)
	}
	if sp.n() != 0 {
		t.Fatal("spawner must not be called for Remote in W1")
	}
	// The code path is ready: with RemoteEnabled the call reaches the spawner with the machine.
	h.RemoteEnabled = true
	res := goodResult
	res.Label, res.Machine = entity.LabelRemote, "gpu1"
	sp.res = res
	out = h.PreToolUse(context.Background(), agentPayload("RemoteClaudeSession", "--machine gpu1\nx"))
	if !strings.Contains(out, "[REMOTE] builder on machine gpu1") {
		t.Fatalf("remote reply: %s", out)
	}
	if r := sp.last(); r.Kind != KindRemote || r.Machine != "gpu1" {
		t.Fatalf("request: %+v", r)
	}
}

func TestUnknownCallerHasNoParent(t *testing.T) {
	sp := &fakeSpawner{res: goodResult}
	h := newHandler(sp)
	p := agentPayload("local", "x")
	p.SessionID = "never-seen"
	h.PreToolUse(context.Background(), p)
	if r := sp.last(); r.Parent != "" || r.CallerAddress != "" || r.CallerSession != "never-seen" {
		t.Fatalf("request: %+v", r)
	}
}

// Every payload recorded from real Claude Code (testdata/captured, copied from
// spikes/hookcapture/captured) is replayed. None names one of our types, so each must be
// answered with the empty answer without touching the spawner. The same payloads with the
// subagent type switched to ours must be answered, but only the PreToolUse Agent one.
func TestReplayCapturedPayloads(t *testing.T) {
	files, err := filepath.Glob("testdata/captured/*.json")
	if err != nil || len(files) < 12 {
		t.Fatalf("captured payloads missing: %v (%d)", err, len(files))
	}
	sp := &fakeSpawner{res: goodResult}
	h := newHandler(sp)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		p, err := DecodePayload(raw)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if out := h.PreToolUse(context.Background(), p); out != "" {
			t.Errorf("%s: want empty answer, got %s", filepath.Base(f), out)
		}
		// The ours-ified variant.
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		if ti, ok := m["tool_input"].(map[string]any); ok {
			ti["subagent_type"] = "LocalClaudeSession"
			ti["prompt"] = "do it"
		}
		b, _ := json.Marshal(m)
		p2, err := DecodePayload(b)
		if err != nil {
			t.Fatal(err)
		}
		out := h.PreToolUse(context.Background(), p2)
		wantAnswer := filepath.Base(f) == "PreToolUse.Agent.json"
		if wantAnswer != (out != "") {
			t.Errorf("%s (ours-ified): answered=%v, want %v", filepath.Base(f), out != "", wantAnswer)
		}
	}
	if sp.n() != 1 {
		t.Fatalf("spawner calls = %d, want exactly 1 (the PreToolUse Agent payload made ours)", sp.n())
	}
}

func TestDecodePayloadTolerant(t *testing.T) {
	p, err := DecodePayload([]byte(`{"tool_name":"Agent","tool_input":{"subagent_type":"local","prompt":"x","run_in_background":"yes","extra":1},"cwd":5,"new_field":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.ToolName != "Agent" || p.ToolInput.SubagentType != "local" || p.ToolInput.Prompt != "x" {
		t.Fatalf("%+v", p)
	}
	if _, err := DecodePayload([]byte(`{not json`)); err == nil {
		t.Fatal("want error for malformed JSON")
	}
}

// --- SessionStart ----------------------------------------------------------------------

func sessionHandler(remote bool, nLive int) *Handler {
	h := newHandler(nil)
	h.RemoteEnabled = remote
	h.Live = func() []entity.Entity {
		var out []entity.Entity
		for i := 0; i < nLive; i++ {
			s := string("0123456789abcdef"[i%16])
			id, _ := entity.MakeID("box", strings.Repeat(s, 8))
			e := entity.Entity{ID: id, Machine: "box", Role: entity.RoleBG, Label: entity.LabelLocal, Status: entity.StatusIdle}
			if i%2 == 0 {
				e.Alias = "worker-" + s
			}
			out = append(out, e)
		}
		return out
	}
	return h
}

func TestSessionStartGolden(t *testing.T) {
	h := sessionHandler(false, 2)
	p := Payload{SessionID: "fg-session", HookEventName: "SessionStart", Source: "startup"}
	ctx := h.SessionStartContext(p)
	golden(t, "sessionstart-w1.txt", ctx)
	out := h.SessionStart(p)
	golden(t, "sessionstart-w1.json", out)

	var d struct {
		HookSpecificOutput struct{ HookEventName, AdditionalContext string }
	}
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatal(err)
	}
	if d.HookSpecificOutput.HookEventName != "SessionStart" || d.HookSpecificOutput.AdditionalContext != ctx {
		t.Fatalf("envelope: %s", out)
	}
	for _, must := range []string{"LocalClaudeSession", "--name", "--mode", "--model", "--agent", "--cwd", "--wait", "SendMessage(to=\"uds:",
		"uds:/home/u/.rsap/peers/alias:<alias>.sock", "[DO NOT BE ALARMED]", "sonnet|opus|haiku|fable", "rsap up", "uds:/home/u/.rsap/peers/box-0a1b2c3d.sock",
		"worker-0", "main"} {
		if !strings.Contains(ctx, must) {
			t.Errorf("context lacks %q", must)
		}
	}
	for _, mustNot := range []string{"RemoteClaudeSession", "--min-ram"} {
		if strings.Contains(ctx, mustNot) {
			t.Errorf("W1 context must not mention %q", mustNot)
		}
	}
}

func TestSessionStartRemoteReady(t *testing.T) {
	h := sessionHandler(true, 3)
	h.Machines = func() []MachineInfo {
		return []MachineInfo{{Name: "gpu1", FreeRAM: 31 << 30, TotalRAM: 64 << 30, FreeDisk: 800 << 30, TotalDisk: 1 << 40, Load: 0.4, Tags: []string{"gpu"}}}
	}
	ctx := h.SessionStartContext(Payload{SessionID: "fg-session"})
	golden(t, "sessionstart-remote-ready.txt", ctx)
	if !strings.Contains(ctx, "RemoteClaudeSession") || !strings.Contains(ctx, "gpu1") {
		t.Fatal("remote context lacks Remote or the machine table")
	}
	if n := EstimateTokens(ctx); n >= MaxContextTokens {
		t.Fatalf("remote-ready context is %d tokens", n)
	}
}

func TestSessionStartTokenBudgetAndIdempotent(t *testing.T) {
	for _, remote := range []bool{false, true} {
		for _, n := range []int{0, 1, 12, 13, 500, 3000} {
			h := sessionHandler(remote, n)
			h.Machines = func() []MachineInfo {
				var ms []MachineInfo
				for i := 0; i < 50; i++ {
					ms = append(ms, MachineInfo{Name: "machine-" + strings.Repeat("x", i%20), FreeRAM: 1 << 30, TotalRAM: 8 << 30, FreeDisk: 1 << 30, TotalDisk: 2 << 30, Tags: []string{"a", "b"}})
				}
				return ms
			}
			var first string
			for _, src := range []string{"startup", "resume", "clear", "compact", "fork", ""} {
				ctx := h.SessionStartContext(Payload{SessionID: "fg-session", Source: src})
				if first == "" {
					first = ctx
				} else if ctx != first {
					t.Fatalf("context differs for source %q (remote=%v n=%d)", src, remote, n)
				}
			}
			if tok := EstimateTokens(first); tok >= MaxContextTokens {
				t.Fatalf("remote=%v live=%d: %d tokens (chars/3.5) >= %d", remote, n, tok, MaxContextTokens)
			}
		}
	}
	// And the real W1 context is far below the cap.
	ctx := sessionHandler(false, 2).SessionStartContext(Payload{SessionID: "fg-session"})
	t.Logf("W1 context: %d chars, ~%d tokens by chars/3.5", len(ctx), EstimateTokens(ctx))
}

func TestSessionStartSilentWhenDisabledOrUnconfigured(t *testing.T) {
	h := sessionHandler(false, 1)
	h.Configured = func() bool { return false }
	if out := h.SessionStart(Payload{}); out != "" {
		t.Fatalf("unconfigured: %s", out)
	}
	h = sessionHandler(false, 1)
	h.Getenv = func(string) string { return "1" }
	if out := h.SessionStart(Payload{}); out != "" {
		t.Fatalf("disabled: %s", out)
	}
}

func TestSessionStartNoCollaborators(t *testing.T) {
	h := &Handler{}
	ctx := h.SessionStartContext(Payload{})
	if !strings.Contains(ctx, "(none yet)") || EstimateTokens(ctx) >= MaxContextTokens {
		t.Fatalf("bare handler context wrong:\n%s", ctx)
	}
}

func TestEstimateTokens(t *testing.T) {
	if EstimateTokens("") != 0 || EstimateTokens(strings.Repeat("a", 7)) != 2 || EstimateTokens(strings.Repeat("a", 3500)) != 1000 {
		t.Fatal("estimate off")
	}
}
