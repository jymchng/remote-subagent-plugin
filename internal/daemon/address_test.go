package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
)

var printedAddress = regexp.MustCompile("uds:[^\\s\"'`,;)\\\\]+")

// sendable fails when a text has an address that SendMessage of Claude Code 2.1.358 refuses: it takes no "@", no "~", and
// no file that is a symlink or that is not there. It returns the file names that the addresses end in.
func sendable(t *testing.T, what, text string) (names []string) {
	t.Helper()
	for _, a := range printedAddress.FindAllString(text, -1) {
		p := strings.TrimPrefix(a, "uds:")
		if strings.HasPrefix(p, "<") || strings.HasPrefix(p, "...") {
			continue // a placeholder
		}
		if strings.Contains(p, "@") || !filepath.IsAbs(p) {
			t.Errorf("%s: SendMessage refuses %s", what, a)
			continue
		}
		names = append(names, filepath.Base(p))
		if strings.Contains(p, "<") {
			continue
		}
		if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeSocket == 0 {
			t.Errorf("%s: SendMessage refuses %s: %v %v", what, a, fi, err)
		}
	}
	return names
}

func TestEveryAddressIsOneThatSendMessageTakes(t *testing.T) {
	a, _ := twoDaemons(t)
	until(t, long, "alpha knows beta", func() bool { _, ok := a.invFor("beta"); return ok })
	ctx := context.Background()
	boss, inbox := liveBG(t, a, "bbbbbbbb", "boss")
	_ = a.Registry.Update(boss.ID, func(e *entity.Entity) { e.Role, e.Label, e.Cwd = entity.RoleFG, "", t.TempDir() })
	want := func(what, text string, names ...string) {
		t.Helper()
		got := strings.Join(sendable(t, what, text), " ")
		for _, n := range names {
			if !strings.Contains(got, n) {
				t.Errorf("%s names no %s: %s", what, n, text)
			}
		}
	}
	agent := func(kind, prompt string) string {
		return parseReason(t, a.Hook.PreToolUse(ctx, hook.Payload{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: boss.SessionID, Cwd: t.TempDir(),
			ToolInput: hook.ToolInput{SubagentType: kind, Description: "d", Prompt: prompt}}))
	}
	js := func(v any) string { b, _ := json.Marshal(v); return string(b) }

	want("a spawn here", agent("LocalClaudeSession", "--name one --group g\nx"), "alias:one.sock", "group:g.sock", "alpha-")
	want("a spawn there", agent("RemoteClaudeSession", "--machine beta --name two\nx"), "alias:two.sock", "beta-")
	want("a fan-out", agent("RemoteClaudeSession", "--count 2 --machine auto --name w\nx"), "group:w.sock")
	want("/list", agent("LocalClaudeSession", "/list"), "beta-")
	want("the reply to a spawn from a shell", js(a.spawnLocal(ctx, adminRequest{Prompt: "x", Alias: "sh", Fan: hook.Fan{Count: 2}})), "group:sh.sock", "alpha-")
	want("group ls", js(a.groupOp("ls", "", nil)), "group:g.sock", "group:w.sock")
	want("group add", js(a.groupOp("add", "new", []string{"one"})), "group:new.sock")
	want("resolve", js(a.resolveOp("@group:g"))+js(a.resolveOp("one")), "group:g.sock", "alpha-")
	want("ls", js(a.list()), "beta-")
	want("the start of a session", a.Hook.SessionStartContext(hook.Payload{SessionID: boss.SessionID}), "alias:<alias>.sock", "group:<name>.sock")
	a.tellSession(boss.ID, "a notice", nil)
	for {
		if l := inbox.next(t); strings.Contains(l, "a notice") {
			want("a notice", l, "rsap.sock")
			break
		}
	}
}

// Both names of a socket are understood wherever RSAP takes an address.
func TestBothNamesOfASocketAreUnderstood(t *testing.T) {
	r := policyRig(t)
	e := r.mustSpawn(hook.SpawnRequest{Alias: "one", Wait: long})
	if err := r.d.Registry.GroupAdd("g", string(e.ID)); err != nil {
		t.Fatal(err)
	}
	dir := r.d.cfg.PeersDir()
	for addr, want := range map[string]string{"@one.sock": string(e.ID), "alias:one.sock": string(e.ID), e.ID.FileSafe() + ".sock": string(e.ID),
		"@group:g.sock": "@group:g", "group:g.sock": "@group:g", "@all.sock": "@all", "all.sock": "@all", "@machine:mach1.sock": "@machine:mach1", "machine:mach1.sock": "@machine:mach1"} {
		for _, p := range []string{filepath.Join(dir, addr), "uds:" + filepath.Join(dir, addr), "uds:~/.rsap/peers/" + addr} {
			if got, ok := r.d.resolve(p); !ok || got != want {
				t.Errorf("%s leads to %q, want %s", p, got, want)
			}
			if IsGroup(p) != (want == "@group:g") {
				t.Errorf("IsGroup(%s) is wrong", p)
			}
		}
	}
	for _, p := range []string{"/wait 20 uds:" + dir + "/group:g.sock", "uds:" + dir + "/group:g.sock /result", "@" + dir + "/alias:one.sock /result"} {
		out := parseReason(t, r.d.Hook.PreToolUse(context.Background(), hook.Payload{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "s", ToolInput: hook.ToolInput{SubagentType: "LocalClaudeSession", Description: "d", Prompt: p}}))
		if !strings.Contains(out, "reply to:") || strings.Contains(out, "Started") {
			t.Errorf("%s: %s", p, out)
		}
	}
}
