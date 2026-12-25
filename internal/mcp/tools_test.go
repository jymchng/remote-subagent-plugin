package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// canned is a daemon that answers each operation with fixed JSON, and with an error when the JSON is "down". An
// operation without an answer fails the test.
func canned(t *testing.T, asked *[]map[string]any, answers map[string]string) Daemon {
	return func(_ context.Context, req map[string]any, out any, _ time.Duration) error {
		*asked = append(*asked, req)
		op := req["op"].(string)
		if op == "stop" && req["dry_run"] == true {
			op = "stop?"
		}
		a, ok := answers[op]
		if !ok {
			t.Errorf("unexpected question to the daemon: %v", req)
			return ErrDown
		}
		if a == "down" {
			return ErrDown
		}
		return json.Unmarshal([]byte(a), out)
	}
}

func TestToolAnswers(t *testing.T) {
	const me = `{"id":"a/11111111","cwd":"/work/of/me"}`
	long := strings.Repeat("a", maxText-1) + "é" // the cut falls inside the last letter
	for _, x := range []struct {
		name, tool, args string
		answers          map[string]string
		want             []string // in the text
		fail             string   // or in the error
		asks             string   // the last question to the daemon
	}{
		{name: "machines", tool: "mesh_machines", args: `{}`, answers: map[string]string{"machines": `{"machines":[
			{"name":"a","self":true,"known":true,"ram_free_bytes":1073741824,"ram_total_bytes":2147483648,"disk_free_bytes":0,"disk_total_bytes":0,"load1":1.25,"tags":["gpu","x"],"agents":[{"name":"codex","version":"1.2"}],"sessions":{"busy":2,"idle":3}},
			{"name":"b"},{"name":"c","ssh":"cold"}]}`},
			want: []string{"a (this machine): RAM 1.0G of 2.0G free", "load 1.2, 2 busy and 3 idle sessions, tags gpu,x, codex 1.2\n", "b: no figures received yet\n", "c: over SSH, nothing runs there yet\n"}},
		{name: "children of another session", tool: "mesh_sessions", args: `{"parent":"boss"}`, answers: map[string]string{
			"ls":      `{"entities":[{"id":"b/2","role":"bg","with":"codex","parent":"b/1"},{"id":"b/3","parent":"b/9"}]}`,
			"resolve": `{"id":"b/1"}`}, want: []string{"b/2 (background codex)"}},
		{name: "children of nobody", tool: "mesh_sessions", args: `{"parent":"boss"}`, answers: map[string]string{
			"ls": `{"entities":[]}`, "resolve": `{"code":"unknown_address","error":"no boss"}`}, fail: "[unknown_address] no boss"},
		{name: "parent, daemon gone", tool: "mesh_sessions", args: `{"parent":"boss"}`, answers: map[string]string{"ls": `{}`, "resolve": "down"}, fail: "rsap up"},
		{name: "own children, unknown", tool: "mesh_sessions", args: `{"parent":"me"}`, answers: map[string]string{"ls": `{}`, "whoami": `{"code":"caller_unknown","error":"who?"}`}, fail: "caller_unknown"},
		{name: "no sessions", tool: "mesh_sessions", args: `{}`, answers: map[string]string{"ls": `{}`}, want: []string{"no such sessions"}},
		{name: "sessions, daemon gone", tool: "mesh_sessions", args: `{}`, answers: map[string]string{"ls": "down"}, fail: "rsap up"},

		{name: "result", tool: "session_result", args: `{"session":"kid","turn":2}`, answers: map[string]string{"result": `{"id":"b/2","state":"needs_input","turn":2,"turns":3,"dialog":"permission prompt","text":"may I?"}`},
			want: []string{"b/2: needs_input, turn 2 of 3, waits at a permission prompt\nmay I?\n"}, asks: `{"n":2,"op":"result","to":"kid"}`},
		{name: "long result", tool: "session_result", args: `{"session":"kid"}`, answers: map[string]string{"result": `{"alias":"kid","state":"done","text":"` + long + `"}`},
			want: []string{"kid: done", "aaa\n[cut: `rsap result` in a shell prints all of it]"}},
		{name: "no text yet", tool: "session_result", args: `{"session":"kid"}`, answers: map[string]string{"result": `{"alias":"kid","state":"working"}`}, want: []string{"kid: working, turn 0 of 0\n"}},
		{name: "result of nobody", tool: "session_result", args: `{"session":"x"}`, answers: map[string]string{"result": `{"code":"unknown_address","error":"no x"}`}, fail: "[unknown_address] no x"},

		{name: "wait", tool: "session_wait", args: `{"sessions":["kid","gone"]}`, answers: map[string]string{"wait": `{"results":[{"alias":"kid","state":"done","turns":1},{"code":"unknown_address","error":"no gone"}]}`},
			want: []string{"kid: done", "gone: [unknown_address] no gone\n"}, asks: `{"addrs":["kid","gone"],"any":false,"op":"wait","wait":60}`},
		{name: "wait for nobody", tool: "session_wait", args: `{"sessions":[]}`, fail: "sessions is empty"},
		{name: "wait, daemon gone", tool: "session_wait", args: `{"sessions":["kid"],"seconds":-3}`, answers: map[string]string{"wait": "down"}, fail: "rsap up", asks: `{"addrs":["kid"],"any":false,"op":"wait","wait":0}`},

		{name: "peek", tool: "session_peek", args: `{"session":"kid"}`, answers: map[string]string{"peek": `{"alias":"kid","machine":"b","state":"working","turns":4,"text":"compiling"}`}, want: []string{"kid on b: working, 4 turn(s) finished", "Last words: compiling"}},
		{name: "peek at nobody", tool: "session_peek", args: `{"session":"x"}`, answers: map[string]string{"peek": `{"code":"unknown_address","error":"no x"}`}, fail: "[unknown_address] no x"},
		{name: "peek, daemon gone", tool: "session_peek", args: `{"session":"x"}`, answers: map[string]string{"peek": "down"}, fail: "rsap up"},

		{name: "stop oneself", tool: "session_stop", args: `{"session":"me","force":true}`, answers: map[string]string{"whoami": me, "stop?": `{"id":"a/11111111"}`}, fail: "that is this session"},
		{name: "stop nobody", tool: "session_stop", args: `{"session":"x"}`, answers: map[string]string{"whoami": me, "stop?": `{"code":"unknown_address","error":"no x"}`}, fail: "[unknown_address] no x"},
		{name: "stop fails", tool: "session_stop", args: `{"session":"kid","force":true}`, answers: map[string]string{"whoami": me, "stop?": `{"id":"b/2"}`, "stop": `{"code":"unreachable","error":"b is away"}`}, fail: "[unreachable] b is away"},
		{name: "stop, then the daemon goes", tool: "session_stop", args: `{"session":"kid","force":true}`, answers: map[string]string{"whoami": me, "stop?": `{"id":"b/2"}`, "stop": "down"}, fail: "rsap up"},
		{name: "stop, owner unknown", tool: "session_stop", args: `{"session":"kid"}`, answers: map[string]string{"whoami": me, "stop?": `{"id":"b/2"}`, "ls": "down"}, fail: "rsap up"},
		{name: "stop, daemon gone", tool: "session_stop", args: `{"session":"kid"}`, answers: map[string]string{"whoami": me, "stop?": "down"}, fail: "rsap up"},

		{name: "result of a group", tool: "session_result", args: `{"session":"@group:g"}`, answers: map[string]string{"wait": `{"results":[{"alias":"g-1","state":"done","text":"one"},{"alias":"g-2","state":"working","text":"two"},{"addr":"b/3","code":"unreachable","error":"away"}]}`},
			want: []string{"g-1: done", "one\n", "g-2: working", "b/3: [unreachable] away"}, asks: `{"addrs":["@group:g"],"any":false,"op":"wait","wait":0}`},
		{name: "a turn of a group", tool: "session_result", args: `{"session":"group:g","turn":2}`, fail: "for one session"},
		{name: "stop a group", tool: "session_stop", args: `{"session":"@group:g"}`, answers: map[string]string{"whoami": me, "stop?": `{"group":"g","tree":[{"id":"b/2"},{"id":"b/3"}]}`,
			"stop": `{"group":"g","result":"stopped","tree":[{"id":"b/2","alias":"g-1"},{"id":"b/3"}]}`}, want: []string{"group g: 2 session(s) stopped\nb/2 g-1\n"},
			asks: `{"caller_id":"a/11111111","force":false,"op":"stop","to":"@group:g"}`},
		{name: "stop a group with a stranger", tool: "session_stop", args: `{"session":"@group:g"}`, answers: map[string]string{"whoami": me, "stop?": `{"group":"g","code":"not_yours","error":"this session did not start b/3"}`}, fail: "[not_yours] this session did not start b/3, or use force",
			asks: `{"caller_id":"a/11111111","dry_run":true,"force":false,"op":"stop","to":"@group:g"}`},
		{name: "stop one's own group", tool: "session_stop", args: `{"session":"@group:g","force":true}`, answers: map[string]string{"whoami": me, "stop?": `{"group":"g","code":"bad_request","error":"this session is in the group g itself"}`}, fail: "this session is in the group g",
			asks: `{"caller_id":"a/11111111","dry_run":true,"force":true,"op":"stop","to":"@group:g"}`},
		{name: "stop part of a group", tool: "session_stop", args: `{"session":"@group:g","force":true}`, answers: map[string]string{"whoami": me, "stop?": `{"group":"g","tree":[{"id":"b/2"}]}`, "stop": `{"group":"g","code":"group_partly_stopped","error":"1 session(s) could not be stopped","tree":[{"id":"b/2","code":"unreachable","error":"away"}]}`},
			fail: "could not be stopped; b/2: [unreachable] away"},

		{name: "own messages", tool: "message_status", args: `{}`, answers: map[string]string{"whoami": me, "msg": `{"messages":[{"msg_id":"m1","to":"b/2","state":"failed","reason":"gone"},{"msg_id":"m2","to":"b/3","state":"delivered"}]}`},
			want: []string{"m1 to b/2: failed (gone)\nm2 to b/3: delivered\n"}, asks: `{"id":"","op":"msg","to":"a/11111111"}`},
		{name: "one message", tool: "message_status", args: `{"msg_id":"m1"}`, answers: map[string]string{"msg": `{}`}, want: []string{"no messages"}, asks: `{"id":"m1","op":"msg"}`},
		{name: "own messages, unknown", tool: "message_status", args: `{}`, answers: map[string]string{"whoami": "down"}, fail: "rsap up"},
		{name: "message, daemon gone", tool: "message_status", args: `{"msg_id":"m1"}`, answers: map[string]string{"msg": "down"}, fail: "rsap up"},

		// the server may run elsewhere: a relative directory is the session's own
		{name: "fetch", tool: "workspace_fetch", args: `{"session":"kid","into":"sub","branch":"b1"}`, answers: map[string]string{"whoami": me, "fetch": `{"alias":"kid","repo":"/work/of/me/sub","branch":"b1","commits":2,"changed":true}`},
			want: []string{"The work of kid is on branch b1 of /work/of/me/sub: 2 commit(s)"}, asks: `{"branch":"b1","op":"fetch","repo":"/work/of/me/sub","to":"kid"}`},
		{name: "fetch, caller unknown", tool: "workspace_fetch", args: `{"session":"kid"}`, answers: map[string]string{"whoami": "down"}, fail: "rsap up"},
		{name: "fetch refused", tool: "workspace_fetch", args: `{"session":"kid","into":"/abs"}`, answers: map[string]string{"fetch": `{"code":"no_repo","error":"none"}`}, fail: "[no_repo] none", asks: `{"branch":"","op":"fetch","repo":"/abs","to":"kid"}`},

		{name: "send", tool: "session_send", args: `{"to":"kid","message":"hi"}`, answers: map[string]string{"whoami": me, "send": `{"result":"unknown_address","error":"no kid","detail":"near: kit"}`}, fail: "[unknown_address] not sent: no kid near: kit"},
		{name: "send, daemon gone", tool: "session_send", args: `{"to":"kid","message":"hi"}`, answers: map[string]string{"whoami": me, "send": "down"}, fail: "rsap up"},
		{name: "send, caller unknown", tool: "session_send", args: `{"to":"kid","message":"hi"}`, answers: map[string]string{"whoami": "down"}, fail: "rsap up"},

		{name: "spawn", tool: "session_spawn", args: `{"prompt":"build it","machine":"b","with":"codex","name":"kid","seconds":5,"worktree":"new"}`,
			answers: map[string]string{"whoami": me, "spawn": `{"ok":true,"label":"REMOTE","alias":"kid","machine":"b","id":"b/2","address":"uds:/p/2","branch":"w1","cwd":"/w","note":"a note"}`},
			want:    []string{"Started [REMOTE] kid on b, id b/2, address uds:/p/2.\n", "on the branch w1 in /w.", "a note\n", `session_wait with sessions ["kid"]`},
			asks:    `{"alias":"kid","allow_spawn":0,"caller_id":"a/11111111","cwd":"","machine":"b","mode":"","model":"","op":"spawn","prompt":"build it","remote":true,"repo":"","wait":5,"with":"codex","worktree":"new"}`},
		{name: "spawn here", tool: "session_spawn", args: `{"prompt":"x"}`, answers: map[string]string{"whoami": me, "spawn": `{"ok":true,"alias":"kid","first_reply":"done already"}`},
			want: []string{"Its first answer:\ndone already"},
			asks: `{"alias":"","allow_spawn":0,"caller_id":"a/11111111","cwd":"","mode":"","model":"","op":"spawn","prompt":"x","repo":"","wait":20,"with":"","worktree":""}`},
		{name: "spawn several", tool: "session_spawn", args: `{"prompt":"port to {item}","each":["linux","mac"],"group":"g","seconds":0}`, answers: map[string]string{"whoami": me, "spawn": `{"code":"partly_started","error":"1 of 2","group":"g","group_address":"uds:/p/@group:g.sock","sessions":[
			{"ok":true,"alias":"g-1","machine":"b","id":"b/2","address":"uds:/p/b-2.sock","branch":"rsap/g-1","cwd":"/w/1","note":"mind this","first_reply":"on it"},{"alias":"g-2","code":"claude_missing","error":"no claude"}]}`},
			want: []string{"Started 1 of 2 sessions, in the group g: uds:/p/@group:g.sock", `["@group:g"]`, "g-1 on b, id b/2, address uds:/p/b-2.sock", "branch rsap/g-1 in /w/1", "mind this", "on it", "g-2: not started: [claude_missing] no claude"},
			asks: `{"alias":"","allow_spawn":0,"caller_id":"a/11111111","cwd":"","fan":{"each":["linux","mac"],"group":"g"},"mode":"","model":"","op":"spawn","prompt":"port to {item}","repo":"","wait":0,"with":"","worktree":""}`},
		{name: "spawn several, none starts", tool: "session_spawn", args: `{"prompt":"x","count":2}`, answers: map[string]string{"whoami": me, "spawn": `{"code":"none_started","group":"g","sessions":[{"alias":"g-1","code":"claude_missing","error":"no claude"}]}`},
			fail: "[none_started] no session was started:\ng-1: not started: [claude_missing]"},
		{name: "spawn one into a group", tool: "session_spawn", args: `{"prompt":"x","group":"g"}`, answers: map[string]string{"whoami": me, "spawn": `{"ok":true,"alias":"kid","group":"g","group_address":"uds:/p/@group:g.sock"}`}, want: []string{"in the group g: uds:/p/@group:g.sock"}},
		{name: "spawn refused", tool: "session_spawn", args: `{"prompt":"x"}`, answers: map[string]string{"whoami": me, "spawn": `{"code":"resource_exhausted","error":"no RAM"}`}, fail: "[resource_exhausted] no RAM. No session was started"},
		{name: "spawn, daemon gone", tool: "session_spawn", args: `{"prompt":"x"}`, answers: map[string]string{"whoami": me, "spawn": "down"}, fail: "rsap up"},
		{name: "spawn, caller unknown", tool: "session_spawn", args: `{"prompt":"x"}`, answers: map[string]string{"whoami": "down"}, fail: "rsap up"},
	} {
		t.Run(x.name, func(t *testing.T) {
			var asked []map[string]any
			var tool *Tool
			for _, c := range Tools(Env{Ask: canned(t, &asked, x.answers), Caller: func() string { return "key:k" }, Cwd: "/here", All: true}) {
				if c.Name == x.tool {
					tool = &c
				}
			}
			if tool == nil {
				t.Fatalf("no tool %s", x.tool)
			}
			text, _, err := tool.Run(context.Background(), json.RawMessage(x.args))
			if x.fail != "" {
				if err == nil || !strings.Contains(err.Error(), x.fail) {
					t.Errorf("error %v, want %q (text %q)", err, x.fail, text)
				}
			} else if err != nil {
				t.Errorf("error %v", err)
			}
			for _, w := range x.want {
				if !strings.Contains(text, w) {
					t.Errorf("%q is not in:\n%s", w, text)
				}
			}
			if !json.Valid([]byte(x.args)) || strings.ToValidUTF8(text, "") != text {
				t.Error("the text is not valid UTF-8")
			}
			if x.asks != "" && len(asked) > 0 {
				if b, _ := json.Marshal(asked[len(asked)-1]); string(b) != x.asks {
					t.Errorf("the daemon was asked\n%s, want\n%s", b, x.asks)
				}
			}
		})
	}
}

func TestErrDownSaysWhatToDo(t *testing.T) {
	var asked []map[string]any
	c := start(t, canned(t, &asked, map[string]string{"machines": "down"}), "me")
	if got := c.call("mesh_machines", `{}`); !strings.Contains(got, `"isError":true`) || !strings.Contains(got, "rsap up") {
		t.Error(got)
	}
	if !errors.Is(ErrDown, ErrDown) || len(asked) != 1 {
		t.Errorf("asked %v", asked)
	}
}
