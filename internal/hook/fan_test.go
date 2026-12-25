package hook

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func parsePrompt(kind Kind, prompt string) (Call, error) {
	return ParseCall(kind, ToolInput{SubagentType: "x", Prompt: prompt}, fixedOpts())
}

func TestFanFlags(t *testing.T) {
	for _, c := range []struct {
		kind   Kind
		prompt string
		want   Fan
	}{
		{KindRemote, "--count 4 --spread machine --group Review\nx", Fan{Count: 4, Spread: "machine", Group: "review"}},
		{KindRemote, "--machine auto --count 1 --spread machine\nx", Fan{Count: 1, Spread: "machine"}},
		{KindLocal, "--each \"linux | darwin|{index}\"\nport to {item}", Fan{Each: []string{"linux", "darwin", "{index}"}}},
		{KindLocal, "--each-file items.txt\nnumber {index}", Fan{EachFile: "items.txt"}},
		{KindLocal, "--group g\nx", Fan{Group: "g"}},
		{KindLocal, "x --count 3", Fan{}},
	} {
		got, err := parsePrompt(c.kind, c.prompt)
		if err != nil || !reflect.DeepEqual(got.Fan, c.want) {
			t.Errorf("%q: %+v %v", c.prompt, got.Fan, err)
		}
	}
	for prompt, why := range map[string]string{
		"--count 0\nx":                               "1 or more",
		"--count -3\nx":                              "1 or more",
		"--count many\nx":                            "not a number",
		"--count 2 --each \"a|b\"\n{item}":           "exclude each other",
		"--each a --each-file f\n{item}":             "exclude each other",
		"--each \"a||b\"\n{item}":                    "item 2 is empty",
		"--each \"a|b\"\nno place for it":            "neither {item} nor {index}",
		"--count 2 --group \"no name\"/\nx":          "name of a group",
		"--group all\nx":                             "name of a group",
		"--count 2 --spread evenly\nx":               "only value is machine",
		"--spread machine\nx":                        "needs --count",
		"--machine m1 --count 2 --spread machine\nx": "--machine auto",
	} {
		_, err := parsePrompt(KindRemote, prompt)
		var e *Error
		if !errors.As(err, &e) || e.Code != CodeBadValue || !strings.Contains(e.Msg, why) {
			t.Errorf("%q: %v", prompt, err)
		}
	}
	if _, err := parsePrompt(KindLocal, "--count 2 --spread machine\nx"); err == nil {
		t.Error("--spread on a local call")
	}
	if err := (Fan{Count: -1}).Check(KindLocal, "", "x"); err == nil {
		t.Error("a negative count")
	}
}

func TestFillPutsAnItemInOnceAndAsText(t *testing.T) {
	for _, c := range []struct{ task, item, want string }{
		{"{index}: {item}, {item}", "a", "2: a, a"},
		{"look at {item}", "{index} {item} $(id) `id`", "look at {index} {item} $(id) `id`"},
		{"{ item } {Item} {item", "a", "{ item } {Item} {item"},
	} {
		if got := Fill(c.task, c.item, 2); got != c.want {
			t.Errorf("%q with %q: %q", c.task, c.item, got)
		}
	}
}

func TestFanOutCall(t *testing.T) {
	h := newHandler(&fakeSpawner{})
	var got SpawnRequest
	var res FanResult
	var fail error
	h.FanOut = func(_ context.Context, r SpawnRequest) (FanResult, error) { got = r; return res, fail }
	call := func(prompt string) string {
		return parseDeny(t, h.PreToolUse(context.Background(), agentPayload("LocalClaudeSession", prompt))).HookSpecificOutput.PermissionDecisionReason
	}
	ok := SpawnResult{Machine: "box", Alias: "r-1", ID: "box/00000001", Peer: "/p/1.sock", Model: "m", FirstReply: strings.Repeat("a", maxFanReply+1), Note: "careful"}
	busy := SpawnResult{Machine: "box", Alias: "r-2", ID: "box/00000002", Peer: "/p/2.sock", WillTell: true, Branch: "rsap/r-2", Cwd: "/w/2"}
	res = FanResult{Group: "r", Peer: "/p/group:r.sock", Items: []FanItem{{Alias: "r-1", Item: strings.Repeat("long ", 20), Res: ok}, {Alias: "r-2", Res: busy},
		{Alias: "r-3", Machine: "far", Err: codeErr("claude_missing")}}}
	text := call("--name r --timeout 1h --each-file items\ndo {item}")
	if got.Fan.EachFile != "/work/items" || got.Alias != "r" || got.Policy.Timeout == 0 || got.Parent != callerID {
		t.Errorf("request %+v", got)
	}
	for _, want := range []string{Notice, "Started 2 of 3 sessions, in the group r; the others failed", "uds:/p/group:r.sock", "/wait @group:r",
		"1. r-1 {long long", "...} on machine box: id box/00000001, address uds:/p/1.sock, model m", "note: careful", "[cut: the prompt `@r-1 /result`",
		"2. r-2 on machine box", "branch rsap/r-2, in its own worktree /w/2", "3. r-3 on far: NOT STARTED [claude_missing] claude is not installed", "(1 still working. The answer of each"} {
		if !strings.Contains(text, want) {
			t.Errorf("the reply lacks %q:\n%s", want, text)
		}
	}
	busy.Copy, busy.WillTell = true, false
	res.Items = []FanItem{{Alias: "r-1", Res: busy}}
	if text = call("--count 1\nx"); !strings.Contains(text, "in its own copy of your repository") || !strings.Contains(text, "(1 still working.)") || strings.Contains(text, "others failed") {
		t.Errorf("reply:\n%s", text)
	}
	res.Items = []FanItem{{Alias: "r-1", Err: errors.New("boom.")}, {Alias: "r-2", Err: &Error{Code: "x", Msg: "y"}}}
	if text = call("--count 2\nx"); !strings.HasPrefix(text, "[RSAP ERROR none_started] None of the 2 sessions") || !strings.Contains(text, "[spawn_failed] boom\n") || !strings.Contains(text, "[x] y") {
		t.Errorf("reply:\n%s", text)
	}
	fail = &Error{Code: CodeFanLimit, Msg: "too many"}
	if text = call("--count 1000\nx"); text != "[RSAP ERROR fan_out_limit] too many. No session was started." {
		t.Errorf("reply:\n%s", text)
	}
	// one session with a group is a plain spawn
	sp := &fakeSpawner{res: SpawnResult{Alias: "w", Group: "g", GroupPeer: "/p/group:g.sock"}}
	h.Spawner = sp
	if text = call("--group g\nx"); sp.last().Fan.Group != "g" || !strings.Contains(text, "in the group g: a message to uds:/p/group:g.sock") {
		t.Errorf("reply:\n%s", text)
	}
}

func TestControlTakesGroups(t *testing.T) {
	c := &fakeControl{}
	h := newHandler(&fakeSpawner{})
	h.Control = c
	for prompt, want := range map[string]string{
		"@group:review /result":   "result of group:review",
		"@group:review /kill":     "group:review",
		"/wait 5 @group:review b": "@group:review b",
	} {
		out, ok := h.controlReply(context.Background(), KindLocal, prompt, "/", "")
		if !ok || !strings.Contains(out, want) {
			t.Errorf("%q: %v %s", prompt, ok, out)
		}
	}
	h.Session = func(id string) (entity.Entity, bool) {
		return entity.Entity{ID: "alpha/00000001", Role: entity.RoleFG}, id == "s"
	}
	p := ctlPayload("@group:review /kill")
	p.ToolInput.SubagentType = "LocalClaudeSession"
	h.PreToolUse(context.Background(), p)
	if c.caller != "alpha/00000001" {
		t.Errorf("the daemon is told that %q asks", c.caller)
	}
	if _, ok := h.controlReply(context.Background(), KindLocal, "/wait for this: x", "/", ""); ok {
		t.Error("a task was taken for a command")
	}
}

// Whatever the hooks say about SendMessage names an address that it takes: no "@", no "~" (Claude Code 2.1.358).
func TestHookTextsNameNoAddressThatSendMessageRefuses(t *testing.T) {
	bad := regexp.MustCompile(`uds:~|uds:[^\s"]*@`)
	h := sessionHandler(true, 20)
	h.Machines = func() (m []MachineInfo) {
		for i := range 12 {
			m = append(m, MachineInfo{Name: fmt.Sprintf("m%d", i)})
		}
		return m
	}
	noAddress := goodResult
	noAddress.Peer, noAddress.AliasPeer = "", ""
	for what, text := range map[string]string{
		"session start": h.SessionStartContext(Payload{SessionID: "fg-session"}),
		"nested":        h.nestedContext(2),
		"spawn":         resultText(KindLocal, goodResult), "spawn without an address": resultText(KindLocal, noAddress),
		"note": Note("main", true, ""),
	} {
		if m := bad.FindString(text); m != "" {
			t.Errorf("%s: %q in\n%s", what, m, text)
		}
	}
}
