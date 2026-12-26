package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
)

func TestPolicyAndGCCommands(t *testing.T) {
	e := newEnv(t)
	for _, args := range [][]string{{"policy"}, {"policy", "frob"}, {"policy", "show"}, {"policy", "set", "a", "b"}, {"policy", "show", "a", "--timeout", "1h"},
		{"gc", "x"}, {"gc", "--ignored", "x"}, {"stop", "x", "--tree", "--keep-workdir"}} {
		if _, _, code := e.run(nil, args...); code != ExitUsage {
			t.Errorf("%v exits %d", args, code)
		}
	}
	for _, args := range [][]string{{"policy", "show", "a"}, {"gc"}} {
		if _, _, code := e.run(nil, args...); code != ExitNotRunning {
			t.Errorf("%v without a daemon exits %d", args, code)
		}
	}
	e.up()
	if _, se, code := e.run(nil, "spawn", "local", "--timeout", "never", "hello"); code != ExitUsage || !strings.Contains(se, "--timeout") {
		t.Errorf("a bad time: %d %s", code, se)
	}
	if so, se, code := e.run(nil, "spawn", "local", "--name", "w1", "--wait", "10", "--timeout", "2h", "--max-turns", "5", "hello"); code != 0 {
		t.Fatalf("spawn: %d %q %q", code, so, se)
	}
	so, _, _ := e.run(nil, "ls")
	if !strings.Contains(so, "[time limit in 2h0m") && !strings.Contains(so, "[time limit in 1h59m") || !strings.Contains(so, "turn(s) left]") {
		t.Errorf("ls: %s", so)
	}
	so, _, code := e.run(nil, "policy", "set", "w1", "--timeout", "0", "--idle-stop", "3d")
	if code != 0 || !strings.Contains(so, "timeout:    none") || !strings.Contains(so, "idle stop:  3d") || !strings.Contains(so, "max turns:  5, ") {
		t.Errorf("policy set: %d %s", code, so)
	}
	if _, se, code := e.run(nil, "policy", "set", "w1"); code != ExitUsage || !strings.Contains(se, "nothing to set") {
		t.Errorf("policy set without a flag: %d %s", code, se)
	}
	if _, _, code := e.run(nil, "policy", "show", "nobody"); code != ExitNotFound {
		t.Errorf("policy show nobody: %d", code)
	}
	var p daemon.PolicyReply
	so, _, code = e.run(nil, "policy", "show", "w1", "--json")
	if code != 0 || json.Unmarshal([]byte(so), &p) != nil || p.IdleStop != "3d" || p.MaxTurns != 5 || p.TimeoutAt != nil {
		t.Errorf("policy show --json: %d %s", code, so)
	}

	if so, _, code := e.run(nil, "stop", "w1", "--yes"); code != 0 {
		t.Fatal(so)
	}
	if so, se, code := e.run(nil, "stop", "w1", "--keep-workdir"); code != 0 || !strings.Contains(so, "already stopped") {
		t.Errorf("stop --keep-workdir of a stopped session: %d %s %s", code, so, se)
	}
	if so, _, _ := e.run(nil, "policy", "show", "w1"); !strings.Contains(so, "kept by") {
		t.Errorf("policy show: %s", so)
	}
	if so, _, code := e.run(nil, "gc"); code != 0 || !strings.Contains(so, "longer than 7d") {
		t.Errorf("gc: %d %s", code, so)
	}
	if _, se, code := e.run(nil, "gc", "--older-than", "soon"); code != ExitUsage || !strings.Contains(se, "--older-than") {
		t.Errorf("gc --older-than soon: %d %s", code, se)
	}
	if so, _, code := e.run(nil, "gc", "--dry-run", "--older-than", "0"); code != 0 || !strings.Contains(so, "would remove") {
		t.Errorf("gc --dry-run: %d %s", code, so)
	}
	var g daemon.GCReply
	so, _, code = e.run(nil, "gc", "--older-than", "0", "--json")
	if code != 0 || json.Unmarshal([]byte(so), &g) != nil || len(g.Removed) != 1 || g.Removed[0].Alias != "w1" || g.Kept == nil {
		t.Errorf("gc --json: %d %s", code, so)
	}
	if so, _, _ := e.run(nil, "ls"); strings.Contains(so, "w1") {
		t.Errorf("ls after gc: %s", so)
	}
}

func TestPolicyText(t *testing.T) {
	now := time.Unix(1e9, 0)
	at := func(d time.Duration) *time.Time { x := now.Add(d); return &x }
	n := 2
	for want, e := range map[string]daemon.Listed{
		"":                                   {Status: "idle"},
		"  [idle stop in 12m]":               {Status: "idle", IdleStop: "15m", IdleStopAt: at(12 * time.Minute)},
		"  [idle stop after 15m]":            {Status: "busy", IdleStop: "15m"},
		"  [time limit in 3d]":               {Status: "busy", TimeoutAt: at(80 * time.Hour), IdleStop: "0"},
		"  [time limit now, 2 turn(s) left]": {Status: "busy", TimeoutAt: at(-time.Hour), TurnsLeft: &n},
		"  [time_limit_reached]":             {Status: "stopped", Refuses: "time_limit_reached", TimeoutAt: at(-time.Hour)},
	} {
		if got := deadlines(e, now); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	if got := deadlines(daemon.Listed{Status: "stopped", IdleStop: "15m"}, now); got != "" {
		t.Error(got)
	}
	if got := in(*at(90 * time.Minute), now); got != "in 1h30m" {
		t.Error(got)
	}
	if got := in(*at(42 * time.Second), now); got != "in 42s" {
		t.Error(got)
	}
	var b strings.Builder
	printPolicy(&b, daemon.PolicyInfo{ID: "a/1", Alias: "w", Status: "idle", Timeout: "2h", TimeoutAt: at(time.Hour), IdleStop: "15m", IdleStopAt: at(time.Minute), Refuses: "x", Reason: "y"}, now)
	printPolicy(&b, daemon.PolicyInfo{ID: "a/2", Alias: "v", Status: "busy", IdleStop: "15m"}, now)
	printPolicy(&b, daemon.PolicyInfo{ID: "a/3", Alias: "u", Status: "busy", IdleStop: "0"}, now)
	for _, want := range []string{"2h, over in 1h0m", "15m, due in 1m", "takes no messages (x): y", "15m, at work now", "never, not even"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in\n%s", want, b.String())
		}
	}
}
