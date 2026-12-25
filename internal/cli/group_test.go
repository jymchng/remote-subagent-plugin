package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
)

func TestFanOutAndGroupCommands(t *testing.T) {
	e := newEnv(t)
	for _, args := range [][]string{{"group"}, {"group", "frob"}, {"group", "add", "g"}, {"group", "ls", "g", "x"}, {"stop", "@group:g", "--tree"}, {"stop", "@group:g", "--keep-workdir"},
		{"wait", "@group:g", "--all", "--any"}, {"result", "@group:g", "--turn", "2"}, {"spawn", "local", "--count", "0", "x"}, {"spawn", "local", "--each", "a||b", "{item}"}, {"spawn", "remote", "--count", "x", "x"}} {
		if so, se, code := e.run(nil, args...); code != ExitUsage {
			t.Errorf("%v exits %d: %s%s", args, code, so, se)
		}
	}
	for _, args := range [][]string{{"group", "ls"}, {"wait", "@group:g"}, {"stop", "@group:g"}} {
		if _, _, code := e.run(nil, args...); code != ExitNotRunning {
			t.Errorf("%v without a daemon exits %d", args, code)
		}
	}
	e.up()
	want := func(code int, parts []string, args ...string) string {
		t.Helper()
		so, se, got := e.run(nil, args...)
		if got != code {
			t.Errorf("%v exits %d, want %d: %s%s", args, got, code, so, se)
		}
		for _, p := range parts {
			if !strings.Contains(so+se, p) {
				t.Errorf("%v does not say %q: %s%s", args, p, so, se)
			}
		}
		return so
	}
	want(0, []string{"no groups"}, "group", "ls")
	items := filepath.Join(t.TempDir(), "items")
	if err := os.WriteFile(items, []byte("one\ntwo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want(0, []string{"g-1 {one} on", "reply to: say two", "group g: 2 session(s)", "rsap wait @group:g"}, "spawn", "local", "--name", "g", "--wait", "20", "--each-file", items, "say {item}")
	want(0, []string{"group:   uds:", "@group:g.sock"}, "spawn", "local", "--name", "solo", "--wait", "20", "--group", "g", "x")
	want(ExitGeneric, []string{"not started: g-1: [alias_taken]", "g-3 on", "[partly_started] 1 of 3"}, "spawn", "local", "--name", "g", "--wait", "20", "--count", "3", "x")
	want(ExitAuth, []string{"fan_out_limit"}, "spawn", "local", "--name", "many", "--count", "1000", "x")
	want(ExitGeneric, []string{"none_started"}, "spawn", "local", "--name", "g", "--count", "2", "x")
	var r daemon.SpawnReply
	if so := want(ExitGeneric, nil, "spawn", "local", "--name", "g", "--count", "2", "--json", "x"); json.Unmarshal([]byte(so), &r) != nil || len(r.Sessions) != 2 || r.Sessions[1].Code != "alias_taken" {
		t.Errorf("--json: %s", so)
	}

	want(0, []string{"g (4)", "solo"}, "group", "ls", "g")
	want(0, []string{"other (1)"}, "group", "add", "other", "solo")
	want(0, []string{"other (0)"}, "group", "rm", "other", "solo")
	want(ExitNotFound, []string{"nothing was changed"}, "group", "add", "g", "nobody")
	var g daemon.GroupReply
	if so := want(0, nil, "group", "ls", "g", "--json"); json.Unmarshal([]byte(so), &g) != nil || len(g.Groups) != 1 || len(g.Groups[0].Members) != 4 {
		t.Errorf("--json: %s", so)
	}
	if so := want(0, nil, "wait", "@group:g", "--all", "--timeout", "20s"); strings.Count(so, "== ") != 4 {
		t.Errorf("wait: %s", so)
	}
	want(0, []string{"== g-2: done", "reply to: say two"}, "result", "@group:g")
	want(ExitNotFound, []string{"@group:none: [not_found]"}, "wait", "@group:none")
	want(ExitAuth, []string{"needs confirmation", "stopping 4 session(s)"}, "stop", "@group:g")
	want(0, []string{"(g-1)", "(solo)"}, "stop", "@group:g", "--yes")
	want(0, []string{"nothing runs in the group g"}, "stop", "@group:g", "--yes")
}

// What a remote spawn of several prints, and the answer of a daemon from before groups to a wait.
func TestFanOutRepliesOfTheDaemon(t *testing.T) {
	fakeAdmin(t, func(op string) any {
		if op == "wait" {
			return map[string]any{"results": []map[string]any{{"code": "not_found", "error": "nobody"}}}
		}
		return daemon.SpawnReply{Code: "partly_started", Error: "1 of 2 sessions started", Group: "g", GroupAddress: "uds:/p/@group:g.sock", Sessions: []daemon.SpawnReply{
			{OK: true, Alias: "g-1", Label: "REMOTE", Machine: "b", ID: "b/00000001", Placement: "most free", Branch: "rsap/g-1", Cwd: "/w", Note: "mind"},
			{Alias: "g-2", Code: "machine_full", Error: "full"}}}
	})
	var so, se strings.Builder
	if code := Run([]string{"spawn", "remote", "--count", "2", "--name", "g", "x"}, strings.NewReader(""), &so, &se); code != ExitGeneric {
		t.Errorf("exits %d", code)
	}
	for _, w := range []string{"g-1 on b", "placed:  most free", "branch:  rsap/g-1", "note:    mind", "group g: 1 session(s), uds:/p/@group:g.sock"} {
		if !strings.Contains(so.String(), w) {
			t.Errorf("no %q in %s", w, so.String())
		}
	}
	if !strings.Contains(se.String(), "not started: g-2: [machine_full] full") {
		t.Errorf("%s", se.String())
	}
	se.Reset()
	if code := Run([]string{"wait", "x"}, strings.NewReader(""), &so, &se); code != ExitNotFound || !strings.Contains(se.String(), "rsap wait: x: [not_found] nobody") {
		t.Errorf("%d %s", code, se.String())
	}
}
