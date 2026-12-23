package hook

import (
	"context"
	"strings"
	"testing"
)

func TestTypesOfOtherAgents(t *testing.T) {
	for in, want := range map[string]struct {
		kind Kind
		with string
	}{
		"LocalCodexSession": {KindLocal, "codex"}, "RemoteFdxSession": {KindRemote, "fdx"}, "rsap:RemoteOpenCodeSession": {KindRemote, "opencode"},
		" localonlybashsession ": {KindLocal, "onlybash"}, "LocalClaudeSession": {KindLocal, ""}, "RemoteClaudeSession": {KindRemote, ""},
		"CodexSession": {}, "LocalCodex": {}, "LocalAiderSession": {}, "LocalSession": {}, "Explore": {}, "": {},
	} {
		if k, w := MatchType(in), AgentOf(in); k != want.kind || w != want.with {
			t.Errorf("%q: %v %q", in, k, w)
		}
	}
	if n := TypeName(KindRemote, "opencode"); n != "RemoteOpenCodeSession" {
		t.Error(n)
	}
}

func TestSpawnOfAnotherAgent(t *testing.T) {
	res := goodResult
	res.With, res.Model, res.Agent = "codex", "", ""
	sp := &fakeSpawner{res: res}
	h := newHandler(sp)
	reason := parseDeny(t, h.PreToolUse(context.Background(), agentPayload("LocalCodexSession", "--name builder\nBuild X"))).HookSpecificOutput.PermissionDecisionReason
	r := sp.last()
	if r.With != "codex" || r.Kind != KindLocal || r.Mode != "" {
		t.Errorf("%+v", r)
	}
	if !strings.HasPrefix(r.Task, "Build X\n\n[RSAP] ") || strings.Contains(r.Task, "SendMessage") {
		t.Errorf("the task tells it to use a tool of Claude Code: %q", r.Task)
	}
	if !strings.HasPrefix(reason, Notice) || !strings.Contains(reason, "a LocalCodexSession is") || strings.Contains(reason, "pending") {
		t.Error(reason)
	}
	// Plan mode of the caller is passed on, as for Claude Code: a session that only plans must not get others to act.
	p := agentPayload("LocalCodexSession", "x")
	p.PermissionMode = "plan"
	h.PreToolUse(context.Background(), p)
	if m := sp.last().Mode; m != "plan" {
		t.Errorf("mode %q", m)
	}
	reason = parseDeny(t, h.PreToolUse(context.Background(), agentPayload("RemoteFdxSession", "x"))).HookSpecificOutput.PermissionDecisionReason
	if !strings.Contains(reason, "remote_unavailable") || !strings.Contains(reason, "LocalFdxSession") {
		t.Error(reason)
	}
}

func TestSessionStartNamesOtherAgents(t *testing.T) {
	h := sessionHandler(true, 0)
	h.Agents = func() []string { return []string{"codex"} }
	h.Machines = func() []MachineInfo {
		return []MachineInfo{{Name: "box", Agents: []string{"codex"}}, {Name: "far", Agents: []string{"fdx"}}}
	}
	got := h.SessionStartContext(Payload{SessionID: "fg-session"})
	if !strings.Contains(got, "- LocalCodexSession, RemoteFdxSession: ") || strings.Contains(got, "RemoteCodexSession") || strings.Contains(got, "OpenCode") {
		t.Error(got)
	}
	h.Agents, h.Machines = nil, nil
	if got := h.SessionStartContext(Payload{SessionID: "fg-session"}); strings.Contains(got, "Codex") {
		t.Error("types of agents that are not installed are offered")
	}
}
