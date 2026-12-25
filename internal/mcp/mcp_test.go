package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
)

var update = flag.Bool("update", false, "rewrite the golden files")

type client struct {
	t   *testing.T
	in  io.WriteCloser
	out *bufio.Scanner
}

func start(t *testing.T, ask Daemon, caller string) *client {
	ir, iw := io.Pipe()
	or, ow := io.Pipe()
	s := &Server{Version: "1", Tools: Tools(Env{Ask: ask, Caller: func() string { return caller }, Cwd: "/here"})}
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), ir, ow); ow.Close() }()
	t.Cleanup(func() {
		iw.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	sc := bufio.NewScanner(or)
	sc.Buffer(nil, 1<<20)
	return &client{t, iw, sc}
}

func (c *client) say(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, line+"\n"); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) next() string {
	c.t.Helper()
	if !c.out.Scan() {
		c.t.Fatal("no answer")
	}
	return c.out.Text()
}

func (c *client) call(tool, args string) string {
	c.say(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`)
	return c.next()
}

func fill(out, v any) error {
	b, _ := json.Marshal(v)
	return json.Unmarshal(b, out)
}

// fake is a daemon with the session "a/11111111" (me), its child, and somebody else's session.
func fake(asked *[]map[string]any) Daemon {
	return func(ctx context.Context, req map[string]any, out any, _ time.Duration) error {
		*asked = append(*asked, req)
		switch req["op"] {
		case "whoami":
			return fill(out, daemon.ResolveReply{ID: "a/11111111"})
		case "ls":
			return fill(out, daemon.ListReply{Entities: []daemon.Listed{
				{ID: "a/11111111", Role: "fg", Status: "busy", Address: "uds:/p/1"},
				{ID: "b/22222222", Alias: "kid", Role: "bg", Status: "idle", Parent: "a/11111111", Address: "uds:/p/2"},
				{ID: "b/33333333", Alias: "other", Role: "bg", Status: "busy", Address: "uds:/p/3"}}})
		case "stop":
			id := map[any]string{"kid": "b/22222222", "other": "b/33333333"}[req["to"]]
			return fill(out, daemon.StopReply{ID: id, Result: "stopped"})
		case "wait":
			return fill(out, map[string]any{"results": []map[string]any{{"id": "x", "alias": "kid", "state": "done", "text": "42", "turn": 1, "turns": 1}, {"id": "y", "alias": "other", "state": "working"}}})
		case "result":
			<-ctx.Done() // until the call is cancelled
			return ctx.Err()
		}
		return ErrDown
	}
}

func TestProtocol(t *testing.T) {
	var asked []map[string]any
	c := start(t, fake(&asked), "me")
	c.say(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if got := c.next(); !strings.Contains(got, `"protocolVersion":"2025-03-26"`) || !strings.Contains(got, `"tools":{}`) {
		t.Fatal(got)
	}
	c.say(`{"jsonrpc":"2.0","id":"x","method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	if got := c.next(); !strings.Contains(got, versions[0]) || !strings.Contains(got, `"id":"x"`) {
		t.Fatal(got)
	}
	c.say(`{"jsonrpc":"2.0","method":"notifications/initialized"}`) // not answered
	for line, want := range map[string]string{
		`nonsense`: "-32700", `[1]`: "-32600",
		`{"jsonrpc":"2.0","id":2,"method":"resources/list"}`:                       "-32601",
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"spawn"}}`: "-32602",
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`:                                 `"result":{}`,
	} {
		c.say(line)
		if got := c.next(); !strings.Contains(got, want) {
			t.Errorf("%s: %s", line, got)
		}
	}
	// A call that is cancelled is not answered, and does not hold up others.
	c.say(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"session_result","arguments":{"session":"kid"}}}`)
	c.say(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":3}}`)
	c.say(`{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	if got := c.next(); !strings.Contains(got, `"id":4`) {
		t.Fatal(got)
	}
}

func TestToolCalls(t *testing.T) {
	var asked []map[string]any
	c := start(t, fake(&asked), "me")
	for _, x := range []struct{ tool, args, want, not string }{
		{"mesh_sessions", `{"parent":"me"}`, "b/22222222 kid (background) idle uds:/p/2", "other"},
		{"mesh_sessions", `{"machine":"b","status":"busy"}`, "other", "kid"},
		{"mesh_sessions", `{"machin":"b"}`, `"isError":true`, "kid"},
		{"session_stop", `{"session":"other"}`, "not_yours", "stopped"},
		{"session_stop", `{"session":"other","force":true}`, "b/33333333: stopped", "isError"},
		{"session_stop", `{"session":"kid"}`, "b/22222222: stopped", "isError"},
		{"session_wait", `{"sessions":["kid","other"],"seconds":9999}`, `"timed_out":true`, "isError"},
		{"session_wait", `{"sessions":["kid","other"],"any":true}`, `"timed_out":false`, "isError"},
		{"mesh_machines", `{}`, "rsap up", "x"},
		{"workspace_fetch", `{"session":"kid"}`, `"isError":true`, "x"},
	} {
		if got := c.call(x.tool, x.args); !strings.Contains(got, x.want) || strings.Contains(strings.SplitN(got, "structuredContent", 2)[0], x.not) && x.not != "x" {
			t.Errorf("%s %s: %s", x.tool, x.args, got)
		}
	}
	for _, q := range asked {
		if q["op"] == "wait" && q["wait"].(float64) > maxWait {
			t.Errorf("waits %v s", q["wait"])
		}
		if q["op"] == "fetch" && q["repo"] != "/here" {
			t.Errorf("fetches into %v", q["repo"])
		}
	}
}

func TestStopNeedsACaller(t *testing.T) {
	var asked []map[string]any
	c := start(t, fake(&asked), "")
	if got := c.call("session_stop", `{"session":"kid","force":true}`); !strings.Contains(got, "caller_unknown") || len(asked) != 0 {
		t.Fatalf("%s %v", got, asked)
	}
}

// A client that uses an ID again as soon as it has the answer must get the next answer too.
func TestReusedID(t *testing.T) {
	var asked []map[string]any
	c := start(t, fake(&asked), "me")
	for range 2000 {
		if got := c.call("mesh_sessions", `{}`); !strings.Contains(got, `"id":7`) {
			t.Fatal(got)
		}
	}
}

// What another coding agent gets: Claude Code's tools and two more.
func TestToolsForOthers(t *testing.T) {
	var asked []map[string]any
	ask := func(ctx context.Context, req map[string]any, out any, d time.Duration) error {
		switch req["op"] {
		case "send":
			asked = append(asked, req)
			return fill(out, daemon.SendReply{Result: "delivered", MsgID: "m1"})
		case "spawn":
			asked = append(asked, req)
			return fill(out, daemon.SpawnReply{})
		}
		var no []map[string]any
		return fake(&no)(ctx, req, out, d)
	}
	for _, caller := range []string{"key:k", ""} {
		asked = nil
		tools := Tools(Env{Ask: ask, Caller: func() string { return caller }, Cwd: "/here", All: true})
		names := map[string]Tool{}
		for _, x := range tools {
			names[x.Name] = x
		}
		if len(tools) != len(Tools(Env{}))+2 {
			t.Fatalf("%d tools", len(tools))
		}
		text, _, err := names["session_send"].Run(context.Background(), json.RawMessage(`{"to":"kid","message":"hi"}`))
		if err != nil || len(asked) != 1 || asked[0]["text"] != "hi" {
			t.Fatalf("%v %v", err, asked)
		}
		if from := asked[0]["caller_id"]; caller != "" && from != "a/11111111" || caller == "" && from != nil {
			t.Errorf("caller %q: sent as %v", caller, from)
		}
		if strings.Contains(text, "cannot reach you") != (caller == "") {
			t.Errorf("caller %q: %s", caller, text)
		}
		asked = nil
		_, _, _ = names["session_spawn"].Run(context.Background(), json.RawMessage(`{"prompt":"p","timeout":"2h","idle_stop":"0","max_turns":3}`))
		if len(asked) != 1 || asked[0]["timeout"] != "2h" || asked[0]["idle_stop"] != "0" || asked[0]["max_turns"] != "3" {
			t.Errorf("the policy: %v", asked)
		}
		if _, _, err := names["session_send"].Run(context.Background(), json.RawMessage(`{"to":"kid","message":" "}`)); err == nil {
			t.Error("an empty message is sent")
		}
	}
}

func TestToolsGolden(t *testing.T) {
	tools := Tools(Env{})
	b, err := json.MarshalIndent(tools, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	const file = "testdata/tools.json"
	if *update {
		_ = os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile(file, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want, _ := os.ReadFile(file); string(want) != string(b)+"\n" {
		t.Errorf("tools/list has changed (run with -update if intended):\n%s", b)
	}
	words := ""
	for _, x := range tools {
		words += x.Description
		var s struct {
			Properties map[string]struct{ Description string }
		}
		if err := json.Unmarshal(x.Schema, &s); err != nil {
			t.Fatalf("%s: %v", x.Name, err)
		}
		for _, p := range s.Properties {
			words += p.Description
		}
	}
	if n := hook.EstimateTokens(words); n > 600 {
		t.Errorf("the descriptions take %d tokens, more than 600", n)
	}
}
