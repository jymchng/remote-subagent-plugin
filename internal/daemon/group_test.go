package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/config"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/router"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

func membersOf(d *Daemon, group string) []string {
	v, ok := d.Registry.Snapshot().Group(group)
	if !ok {
		return nil
	}
	out := []string{}
	for _, e := range byAlias(v.Members) {
		out = append(out, firstNonEmpty(e.Alias, string(e.ID)))
	}
	return append(out, v.Starting...)
}

func sameList(got []string, want ...string) bool { return slices.Equal(got, want) }

// prompts are the tasks the fake claude of a rig got.
func (r *rig) prompts() (out []string) {
	b, _ := os.ReadFile(filepath.Join(filepath.Dir(r.d.cfg.Home), "st", "argv.jsonl"))
	for _, l := range strings.Split(string(b), "\n") {
		var x struct {
			Kind string
			Argv []string
		}
		if json.Unmarshal([]byte(l), &x) == nil && x.Kind == "spawn" {
			out = append(out, x.Argv[len(x.Argv)-1])
		}
	}
	slices.Sort(out)
	return out
}

func (r *rig) fan(q hook.SpawnRequest) (hook.FanResult, error) {
	if q.Kind = hook.KindLocal; q.Task == "" {
		q.Task = "go"
	}
	return r.d.fanOut(context.Background(), q)
}

func TestFanOutPutsEachItemInOnceAndNamesTheGroup(t *testing.T) {
	r := policyRig(t)
	file := filepath.Join(t.TempDir(), "items")
	if err := os.WriteFile(file, []byte("linux\r\n\n  {index} $(id)  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := r.fan(hook.SpawnRequest{Alias: "port", Task: "{index}: port to {item}", Wait: long, Fan: hook.Fan{EachFile: file},
		Policy: entity.Policy{Timeout: time.Hour}})
	if err != nil || res.Started() != 2 || res.Group != "port" {
		t.Fatalf("%+v %v", res, err)
	}
	if got := r.prompts(); !sameList(got, "1: port to linux", "2: port to {index} $(id)") {
		t.Errorf("the tasks were %q", got)
	}
	if got := membersOf(r.d, "port"); !sameList(got, "port-1", "port-2") {
		t.Errorf("the group has %v", got)
	}
	for _, it := range res.Items {
		if p := r.rec(it.Res.ID); p.Timeout != time.Hour { // each has its own
			t.Errorf("%s: %+v", it.Alias, p)
		}
		if it.Res.FirstReply == "" || it.Res.GroupPeer != res.Peer {
			t.Errorf("%+v", it)
		}
	}
	if _, err := os.Stat(res.Peer); err != nil {
		t.Errorf("the reply names a socket that does not exist: %v", err)
	}
	// one session, in a group of another name
	one, err := spawnerAdapter{r.d}.Spawn(context.Background(), hook.SpawnRequest{Kind: hook.KindLocal, Alias: "solo", Task: "x", Fan: hook.Fan{Group: "port"}})
	if err != nil || one.Alias != "solo" || one.Group != "port" {
		t.Fatalf("%+v %v", one, err)
	}
	if got := membersOf(r.d, "port"); !sameList(got, "solo", "port-1", "port-2") {
		t.Errorf("the group has %v", got)
	}
}

func TestFanOutThatFailsInPartKeepsTheRest(t *testing.T) {
	t.Setenv("FAKE_BAD_MODEL", "nope")
	r := policyRig(t)
	liveBG(t, r.d, "aaaaaaaa", "w-2")
	res, err := r.fan(hook.SpawnRequest{Alias: "w", Wait: long, Fan: hook.Fan{Count: 3}})
	if err != nil || res.Started() != 2 || errCode(res.Items[1].Err) != "alias_taken" {
		t.Fatalf("%+v %v", res, err)
	}
	if got := membersOf(r.d, "w"); !sameList(got, "w-1", "w-3") {
		t.Errorf("the group has %v: a session of that name that was there before is not in it", got)
	}
	// what claude refuses fails alone too, and leaves no name behind
	res, err = r.fan(hook.SpawnRequest{Alias: "x", Model: "nope", Fan: hook.Fan{Count: 2}})
	if err != nil || res.Started() != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := membersOf(r.d, "x"); got != nil {
		t.Errorf("a group of sessions that never started: %v", got)
	}
	if rep := fanReply(res, ""); rep.OK || rep.Code != hook.CodeNone || len(rep.Sessions) != 2 || rep.Sessions[0].Code == "" {
		t.Errorf("%+v", rep)
	}
}

func TestFanOutIsRefusedAsAWhole(t *testing.T) {
	r := policyRig(t)
	set := func(text string) {
		t.Helper()
		if err := os.WriteFile(config.File(r.d.cfg.Home), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if rep := r.d.Reload(); rep.Error != "" {
			t.Fatalf("%+v", rep)
		}
	}
	refused := func(what, code string, q hook.SpawnRequest) {
		t.Helper()
		if q.Task == "" {
			q.Task = "{item}"
		}
		if q.Alias == "" {
			q.Alias = "w"
		}
		if res, err := r.fan(q); err == nil || errCode(err) != code {
			t.Errorf("%s: %+v, %v (%s), want %s", what, res, err, errCode(err), code)
		}
		if got := r.prompts(); len(got) != 0 {
			t.Fatalf("%s: started %q", what, got)
		}
		if gs := r.d.Registry.Snapshot().Groups(); len(gs) != 0 {
			t.Errorf("%s: left a group %+v", what, gs)
		}
		r.d.tree.mu.Lock()
		if n := len(r.d.tree.pending); n != 0 {
			t.Errorf("%s: %d reservations are left", what, n)
		}
		r.d.tree.mu.Unlock()
	}
	refused("1000 sessions", hook.CodeFanLimit, hook.SpawnRequest{Fan: hook.Fan{Count: 1000}})
	refused("17 sessions", hook.CodeFanLimit, hook.SpawnRequest{Fan: hook.Fan{Count: 17}})
	refused("a long name", hook.CodeBadAlias, hook.SpawnRequest{Alias: strings.Repeat("a", 30), Fan: hook.Fan{Count: 10}})
	refused("flags that do not go together", hook.CodeBadValue, hook.SpawnRequest{Fan: hook.Fan{Count: 2, Each: []string{"a"}}})
	set("[spawn]\nmax_count = 1\n")
	refused("more than the setting", hook.CodeFanLimit, hook.SpawnRequest{Fan: hook.Fan{Each: []string{"a", "b"}}})

	// the whole batch counts against the caller's budget
	set("")
	r.d.cfg.Tree = TreeLimits{Live: 3}
	fg := r.d.seed(t, "mach1/00000001", "", "", 0, 0)
	boss := r.d.seed(t, "mach1/00000002", string(fg), string(fg), 1, 1)
	none := r.d.seed(t, "mach1/00000003", string(fg), string(fg), 1, 0)
	refused("no right to spawn", hook.CodeDepth, hook.SpawnRequest{Parent: none, Fan: hook.Fan{Count: 2}})
	refused("past the budget", codeTreeBudget, hook.SpawnRequest{Parent: boss, Fan: hook.Fan{Count: 4}})

	// and against the room on the machine
	set("[session]\nmax_running = 4\n")
	for _, id := range []entity.ID{boss, none} {
		_ = r.d.Registry.Remove(id)
	}
	busy := r.d.seed(t, "mach1/00000004", "", "", 1, 0)
	_ = r.d.Registry.Update(busy, func(e *entity.Entity) { e.Status = entity.StatusBusy })
	refused("no room", string(spawn.CodeMachineFull), hook.SpawnRequest{Fan: hook.Fan{Count: 4}})
	r.d.fan.ram = 1 << 50
	refused("no RAM", string(spawn.CodeResourceExhausted), hook.SpawnRequest{Fan: hook.Fan{Count: 2}})
	r.d.fan.ram = 0

	dir := t.TempDir()
	file := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for what, f := range map[string]string{"nothing there": filepath.Join(dir, "no"), "a directory": dir, "a pipe": fifo, "too large": file("big", strings.Repeat("a\n", maxItemsFile)),
		"no items": file("empty", "\n \n"), "not text": file("bin", "a\x00b"), "not UTF-8": file("latin", "\xff\xfe")} {
		refused(what, "bad_request", hook.SpawnRequest{Fan: hook.Fan{EachFile: f}})
	}
	if _, err := r.d.fanOut(context.Background(), hook.SpawnRequest{Kind: hook.KindRemote, Machine: "auto", Alias: "w", Task: "x", Fan: hook.Fan{Count: 2}}); errCode(err) != "not_in_mesh" {
		t.Errorf("%v", err)
	}
}

// PRD-26's rule holds for each session of a fan-out: idle sessions make room, one for each, and sessions that must not be
// stopped do not.
func TestFanOutMakesRoomAsSingleSpawnsDo(t *testing.T) {
	r := policyRig(t)
	r.session("max_running = 3")
	a := r.mustSpawn(hook.SpawnRequest{Alias: "a", Wait: long})
	b := r.mustSpawn(hook.SpawnRequest{Alias: "b", Wait: long, Policy: entity.Policy{IdleStop: entity.None}})
	c := r.mustSpawn(hook.SpawnRequest{Alias: "c", Wait: long})
	if _, err := r.fan(hook.SpawnRequest{Alias: "w", Fan: hook.Fan{Count: 3}}); errCode(err) != string(spawn.CodeMachineFull) {
		t.Fatalf("%v", err)
	}
	if r.status(a.ID) == entity.StatusStopped || r.status(c.ID) == entity.StatusStopped {
		t.Fatal("a refused call stopped a session")
	}
	res, err := r.fan(hook.SpawnRequest{Alias: "w", Wait: long, Fan: hook.Fan{Count: 2}})
	if err != nil || res.Started() != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if r.status(a.ID) != entity.StatusStopped || r.status(c.ID) != entity.StatusStopped || r.status(b.ID) == entity.StatusStopped {
		t.Errorf("a %s, b %s, c %s", r.status(a.ID), r.status(b.ID), r.status(c.ID))
	}
}

func TestFanOutGoesOnWithoutItsCaller(t *testing.T) {
	r := policyRig(t)
	boss, inbox := liveBG(t, r.d, "bbbbbbbb", "boss")
	_ = r.d.Registry.Update(boss.ID, func(e *entity.Entity) { e.Role, e.Label = entity.RoleFG, "" })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.d.fanOut(ctx, hook.SpawnRequest{Kind: hook.KindLocal, Alias: "w", Task: "go", Parent: boss.ID, Fan: hook.Fan{Count: 2}}); err == nil {
		t.Fatal("no error for a caller that is gone")
	}
	until(t, long, "both run and are in the group", func() bool {
		v, _ := r.d.Registry.Snapshot().Group("w")
		return len(v.Members) == 2 && len(v.Starting) == 0
	})
	for {
		l := inbox.next(t)
		if strings.Contains(l, "ended before it could be answered") {
			if !strings.Contains(l, "Started 2 of 2 sessions, in the group w") {
				t.Errorf("%s", l)
			}
			break
		}
	}
}

func TestGroupOpWaitResultAndStop(t *testing.T) {
	r := policyRig(t)
	ctx := context.Background()
	res, err := r.fan(hook.SpawnRequest{Alias: "g", Wait: long, Task: "say {item}", Fan: hook.Fan{Each: []string{"one", "two"}}})
	if err != nil || res.Started() != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	user, _ := liveBG(t, r.d, "eeeeeeee", "user")
	_ = r.d.Registry.Update(user.ID, func(e *entity.Entity) { e.Role, e.Label = entity.RoleFG, "" })

	for _, c := range []struct {
		sub, group string
		addrs      []string
		code       string
		members    int
	}{
		{"add", "g", []string{"user"}, "", 3},
		{"add", "@group:g", []string{"@user", string(user.ID)}, "", 3},
		{"add", "g", []string{"g-1", "nobody"}, "not_found", 0},
		{"rm", "none", []string{"g-1"}, "not_found", 0},
		{"add", "all", []string{"g-1"}, "bad_request", 0},
		{"swap", "g", nil, "bad_request", 0},
		{"rm", "g", []string{"g-2"}, "", 2},
		{"add", "g", []string{"g-2"}, "", 3},
		{"ls", "g", nil, "", 3},
		{"ls", "", nil, "", 3},
		{"ls", "none", nil, "not_found", 0},
	} {
		rep := r.d.groupOp(c.sub, c.group, c.addrs)
		n := 0
		if len(rep.Groups) == 1 {
			n = len(rep.Groups[0].Members)
		}
		if rep.Code != c.code || n != c.members {
			t.Errorf("%s %s %v: %+v", c.sub, c.group, c.addrs, rep)
		}
	}
	if x := r.d.resolveOp(res.Peer); x.Kind != "group" || x.Address != "uds:"+res.Peer {
		t.Errorf("%+v", x)
	}

	// each background session once, also when it is named beside the group
	w := r.d.waitOp(ctx, []string{"@group:g", "g-1"}, false, long)
	if len(w.Results) != 2 || w.Results[0].Alias != "g-2" || w.Results[0].Group != "g" || w.Results[1].Alias != "g-1" || w.Results[0].Text != "reply to: say two" {
		t.Errorf("%+v", w)
	}
	for _, a := range []string{"@group:none", "group:empty"} {
		if w = r.d.waitOp(ctx, []string{a}, true, 0); len(w.Results) != 1 || w.Results[0].Code != "not_found" || w.Results[0].Addr != a {
			t.Errorf("%+v", w)
		}
		_ = r.d.Registry.GroupAdd("empty", string(user.ID))
	}
	ctl := controlAdapter{r.d}
	if s := ctl.Result(ctx, "group:g"); !strings.Contains(s, "reply to: say one") || !strings.Contains(s, "reply to: say two") {
		t.Errorf("%s", s)
	}
	if x := r.d.resultOp(ctx, "@group:g", 0, 0, 0); x.Code != "bad_request" {
		t.Errorf("%+v", x)
	}

	stop := func(q adminRequest) StopReply { return r.d.stopOp(ctx, q) }
	if s := stop(adminRequest{To: "@group:g", DryRun: true}); s.Result != "would_stop" || len(s.Tree) != 2 {
		t.Errorf("%+v", s)
	}
	if s := stop(adminRequest{To: "@group:g", Tree: true}); s.Code != "bad_request" {
		t.Errorf("%+v", s)
	}
	if s := stop(adminRequest{To: "@group:none"}); s.Code != "not_found" {
		t.Errorf("%+v", s)
	}
	if s := ctl.Stop(ctx, "group:none", ""); !strings.Contains(s, "Could not stop the group none") {
		t.Errorf("%s", s)
	}
	if s := stopGroupText(stop(adminRequest{To: "@group:g"})); !strings.Contains(s, "2 session(s) stopped") || !strings.Contains(s, "- g-2: stopped") {
		t.Errorf("%s", s)
	}
	if r.status(user.ID) == entity.StatusStopped {
		t.Error("a person's own session was stopped")
	}
	if s := stop(adminRequest{To: "@group:g"}); s.Result != "already_stopped" || s.Tree != nil {
		t.Errorf("%+v", s)
	}
}

func TestStopAndWaitCountSessionsThatAreBeingStarted(t *testing.T) {
	r := policyRig(t)
	_ = r.d.Registry.GroupAdd("g", "late", "lost") // lost: nobody starts it any more
	r.d.fan.begin("g", "late", "")
	if w := r.d.waitOp(context.Background(), []string{"@group:g"}, false, 0); len(w.Results) != 1 || w.Results[0].Code != "starting" {
		t.Errorf("%+v", w)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	if s := r.d.stopGroup(ctx, "g", stopper{}, false); s.Code != "group_partly_stopped" {
		t.Errorf("%+v", s)
	}
	waited, stopped := make(chan WaitReply, 1), make(chan StopReply, 1)
	go func() { waited <- r.d.waitOp(context.Background(), []string{"@group:g"}, false, long) }()
	e := r.mustSpawn(hook.SpawnRequest{Alias: "late"})
	if w := <-waited; len(w.Results) != 1 || w.Results[0].ID != string(e.ID) || w.Results[0].Code != "" {
		t.Errorf("%+v", w)
	}
	go func() { stopped <- r.d.stopGroup(context.Background(), "g", stopper{}, false) }()
	until(t, long, "it is stopped", r.stopped(e.ID))
	r.d.fan.end("g", "late")
	if s := <-stopped; s.Result != "stopped" || len(s.Tree) != 1 {
		t.Errorf("%+v", s)
	}
	if rep := r.d.groupOp("rm", "g", []string{"lost"}); rep.Code != "" || len(rep.Groups[0].Starting) != 0 {
		t.Errorf("%+v", rep)
	}
}

func TestGroupIsForgottenAfterItsLastSession(t *testing.T) {
	r := newRig(t, nil)
	defer r.d.Close()
	if err := r.d.Registry.GroupAdd("g", "mach1/99999999"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.File(r.d.cfg.Home), []byte("[group]\ngc_after = \"1s\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rep := r.d.Reload(); rep.Error != "" || len(rep.Restart) != 0 {
		t.Fatalf("%+v", rep)
	}
	r.d.goRun(func() { r.d.sweepGroups(r.d.ctx) })
	until(t, long, "the group is gone", func() bool { _, ok := r.d.Registry.Snapshot().Group("g"); return !ok })
}

func TestFanOutAcrossTheMesh(t *testing.T) {
	a, b, g := threeDaemons(t)
	call := func(prompt string) string {
		return parseReason(t, a.Hook.PreToolUse(context.Background(), hook.Payload{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "s", Cwd: t.TempDir(),
			ToolInput: hook.ToolInput{SubagentType: "RemoteClaudeSession", Description: "d", Prompt: prompt}}))
	}
	until(t, long, "alpha knows the machines", func() bool {
		_, x := a.invFor("beta")
		_, y := a.invFor("gamma")
		return x && y
	})
	out := call("--count 4 --spread machine --group review --name r\nreview it")
	if !strings.Contains(out, "Started 4 of 4 sessions, in the group review") {
		t.Fatalf("%s", out)
	}
	per := map[string]int{}
	for i := range 4 {
		e, ok := a.Registry.ByAlias(fmt.Sprintf("r-%d", i+1))
		if !ok {
			t.Fatalf("no r-%d", i+1)
		}
		per[e.Machine]++
	}
	if len(per) != 3 {
		t.Errorf("placed on %v", per)
	}
	for _, d := range []*Daemon{a, b, g} {
		until(t, long, d.cfg.Machine+" knows the group and has its socket", func() bool {
			_, err := os.Stat(d.Peers.GroupSocket("review"))
			return err == nil && sameList(membersOf(d, "review"), "r-1", "r-2", "r-3", "r-4")
		})
	}
	if w := b.waitOp(context.Background(), []string{"@group:review"}, false, long); len(w.Results) != 4 || w.Results[3].Text != "reply to: review it" && !strings.HasPrefix(w.Results[3].Text, "reply to: review it") {
		t.Errorf("%+v", w)
	}

	// A machine that has no room is left out, and what does not fit anywhere is refused before anything starts.
	zero := 0
	rec := b.Inventory.Current()
	rec.Room = &zero
	a.inv.put("beta", rec, time.Now().Add(time.Hour))
	if out = call("--count 2 --machine beta --name full\nx"); !strings.Contains(out, "machine_full") || !strings.Contains(out, "No session was started") {
		t.Errorf("%s", out)
	}
	if out = call("--count 3 --name two\nx"); !strings.Contains(out, "Started 3 of 3") || strings.Contains(out, "on machine beta") {
		t.Errorf("%s", out)
	}
	if s := g.stopGroup(context.Background(), "review", stopper{}, false); s.Result != "stopped" || len(s.Tree) != 4 {
		t.Errorf("%+v", s)
	}
}

func parseReason(t *testing.T, s string) string {
	t.Helper()
	var d struct {
		HookSpecificOutput struct{ PermissionDecisionReason string }
	}
	if err := json.Unmarshal([]byte(s), &d); err != nil {
		t.Fatal(err)
	}
	return d.HookSpecificOutput.PermissionDecisionReason
}

func TestAdmitAllIsAllOrNothing(t *testing.T) {
	d := treeDaemon(t, TreeLimits{Live: 3, Total: 5})
	fg := d.seed(t, "alpha/00000001", "", "", 0, 0)
	boss := d.seed(t, "alpha/00000002", string(fg), string(fg), 1, 1)
	next := 0
	ask := func(n int) ([]func(bool), string) {
		var names []string
		for range n {
			next++
			names = append(names, fmt.Sprintf("s%d", next))
		}
		_, done, err := d.admitAll(context.Background(), boss, names, 0, false, true)
		return done, errCodeOf(err)
	}
	if _, code := ask(4); code != codeTreeBudget {
		t.Errorf("4 of 3: %q", code)
	}
	done, code := ask(2)
	if code != "" || len(done) != 2 {
		t.Fatalf("%q", code)
	}
	if _, code = ask(2); code != codeTreeBudget {
		t.Errorf("2 more while 2 are being started: %q", code)
	}
	for _, f := range done {
		f(false)
	}
	if done, code = ask(3); code != "" {
		t.Errorf("after they failed: %q", code)
	}
	for _, f := range done {
		f(true)
		f(true)
	}
	if e, _ := d.Registry.Get(boss); e.Started != 3 {
		t.Errorf("started %d", e.Started)
	}
	if _, code = ask(3); code != codeTreeBudget {
		t.Errorf("past the total: %q", code)
	}
}

func errCodeOf(err error) string {
	if err == nil {
		return ""
	}
	return errCode(err)
}

// P30 acceptance: a message to a group is seen by each member once. Those of other machines count too: a line without an ID
// of its own must keep, on the machine it is delivered on, the ID that its sender asks about.
func TestGroupMessageIsSeenByEachMemberOnce(t *testing.T) {
	t.Setenv("FAKE_LISTEN", "1")
	a, b := twoDaemons(t)
	a.Router.SetPacing(router.Pacing{Interval: 50 * time.Millisecond})
	b.Router.SetPacing(router.Pacing{Interval: 50 * time.Millisecond})
	until(t, long, "alpha knows beta", func() bool { _, ok := a.invFor("beta"); return ok })
	res, err := a.fanOut(context.Background(), hook.SpawnRequest{Kind: hook.KindRemote, Machine: "auto", Alias: "g", Task: "go", Wait: long, Fan: hook.Fan{Count: 4, Spread: hook.SpreadMachine}})
	if err != nil || res.Started() != 4 {
		t.Fatalf("%+v %v", res, err)
	}
	s := a.send(context.Background(), "@group:g", "to-all-of-you")
	if s.Result != "queued" && s.Result != "delivered" && s.Result != "accepted" {
		t.Fatalf("%+v", s)
	}
	seen := 0
	until(t, long, "all have seen it", func() bool {
		seen = 0
		m := a.msgOp(context.Background(), s.MsgID, "", 0)
		for _, x := range m.Messages {
			if x.State == MsgSeen {
				seen++
			}
		}
		return len(m.Messages) == 4 && seen == 4
	})
	for _, it := range res.Items {
		d := map[string]*Daemon{"alpha": a, "beta": b}[it.Res.Machine]
		e, _ := d.Registry.Get(it.Res.ID)
		n := 0
		for _, l := range strings.Split(transcriptOf(d, e.SessionID), "\n") {
			if strings.Contains(l, `"type":"user"`) {
				n += strings.Count(l, "to-all-of-you")
			}
		}
		if n != 1 {
			t.Errorf("%s on %s has it %d times", it.Alias, it.Res.Machine, n)
		}
	}
}

// The figures of a machine are a little old: when it turns out to be full, --machine auto takes the next one, and only a
// session that no machine takes fails.
func TestFanOutGoesToTheNextMachineWhenOneIsFull(t *testing.T) {
	a, b := twoDaemons(t)
	limit := func(d *Daemon, n string) {
		t.Helper()
		if err := os.WriteFile(config.File(d.cfg.Home), []byte("[session]\nmax_running = "+n+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if rep := d.Reload(); rep.Error != "" {
			t.Fatalf("%+v", rep)
		}
	}
	old := func() {
		rec := b.Inventory.Current()
		rec.Room = nil
		a.inv.put("beta", rec, time.Now().Add(time.Hour))
	}
	fan := func(name string) hook.FanResult {
		t.Helper()
		old()
		res, err := a.fanOut(context.Background(), hook.SpawnRequest{Kind: hook.KindRemote, Machine: "auto", Alias: name, Task: "go", Fan: hook.Fan{Count: 2, Spread: hook.SpreadMachine}, Policy: entity.Policy{IdleStop: entity.None}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	busy := entity.Entity{ID: "beta/00000001", Machine: "beta", Role: entity.RoleBG, Label: entity.LabelLocal, Status: entity.StatusBusy}
	if err := b.Registry.Put(busy); err != nil {
		t.Fatal(err)
	}
	limit(b, "1")
	if n := b.life.free(); n == nil || *n != 0 {
		t.Fatalf("free %v", n)
	}
	res := fan("w")
	if res.Started() != 2 || res.Items[0].Machine != "alpha" || res.Items[1].Machine != "alpha" || !strings.Contains(res.Items[0].Res.Placement, "this machine") {
		t.Fatalf("%+v", res)
	}
	limit(a, "3") // room for one more
	res = fan("x")
	if res.Started() != 1 {
		t.Fatalf("%+v", res)
	}
	for _, it := range res.Items {
		if it.Err != nil && errCode(it.Err) != string(spawn.CodeMachineFull) {
			t.Errorf("%v", it.Err)
		}
	}
	if got := membersOf(a, "x"); len(got) != 1 {
		t.Errorf("the group has %v", got)
	}
}

func TestSpawnOpWithSeveral(t *testing.T) {
	r := policyRig(t)
	boss, _ := liveBG(t, r.d, "bbbbbbbb", "boss")
	dir := t.TempDir()
	_ = r.d.Registry.Update(boss.ID, func(e *entity.Entity) { e.Role, e.Label, e.Cwd = entity.RoleFG, "", dir })
	if err := os.WriteFile(filepath.Join(dir, "items"), []byte("one\ntwo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	file := adminRequest{Prompt: "say {item}", Alias: "w", Wait: 20, Fan: hook.Fan{EachFile: "items"}}
	if s := r.d.spawnLocal(ctx, file); s.Code != "bad_request" { // a shell sends an absolute path
		t.Errorf("%+v", s)
	}
	file.CallerID = string(boss.ID)
	s := r.d.spawnLocal(ctx, file)
	if !s.OK || len(s.Sessions) != 2 || s.Sessions[1].Item != "two" || !strings.HasPrefix(s.Sessions[1].FirstReply, "reply to: say two") || !strings.HasSuffix(s.GroupAddress, "/@group:w.sock") {
		t.Errorf("%+v", s)
	}
	s = r.d.spawnLocal(ctx, adminRequest{Prompt: "x", Alias: "one", Wait: 20, Fan: hook.Fan{Group: "w"}})
	if !s.OK || s.Group != "w" || s.ID == "" || !strings.HasSuffix(s.GroupAddress, "/@group:w.sock") {
		t.Errorf("%+v", s)
	}
	liveBG(t, r.d, "aaaaaaaa", "p-1")
	if s = r.d.spawnLocal(ctx, adminRequest{Prompt: "x", Alias: "p", Fan: hook.Fan{Count: 2}}); s.OK || s.Code != hook.CodePartly || len(s.Sessions) != 2 {
		t.Errorf("%+v", s)
	}
}

// killRig has the session boss, which has started the group g of two, and the session other, which boss did not start.
func killRig(t *testing.T) (r *rig, boss, other entity.Entity, own []entity.ID) {
	t.Helper()
	r = policyRig(t)
	boss, _ = liveBG(t, r.d, "bbbbbbbb", "boss")
	_ = r.d.Registry.Update(boss.ID, func(e *entity.Entity) { e.Role, e.Label = entity.RoleFG, "" })
	res, err := r.d.fanOut(context.Background(), hook.SpawnRequest{Kind: hook.KindLocal, Alias: "g", Task: "go", Wait: long, Parent: boss.ID, Fan: hook.Fan{Count: 2}})
	if err != nil || res.Started() != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	e := r.mustSpawn(hook.SpawnRequest{Alias: "other", Wait: long})
	got, _ := r.d.Registry.Get(e.ID)
	return r, boss, *got, []entity.ID{res.Items[0].Res.ID, res.Items[1].Res.ID}
}

// A session stops only a group that it started. The control form and the MCP tool go through the same check.
func TestASessionStopsOnlyItsOwnGroup(t *testing.T) {
	r, boss, other, own := killRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), long)
	defer cancel()
	kill := func(caller entity.ID) string { return controlAdapter{r.d}.Stop(ctx, "group:g", caller) }
	tool := func(caller entity.ID, force, dry bool) StopReply {
		return r.d.stopOp(ctx, adminRequest{To: "@group:g", CallerID: string(caller), Force: force, DryRun: dry})
	}
	allRun := func(when string) {
		t.Helper()
		for _, id := range append(own, other.ID) {
			if r.status(id) == entity.StatusStopped {
				t.Fatalf("%s: %s was stopped", when, id)
			}
		}
	}

	if s := kill(""); !strings.Contains(s, "caller_unknown") {
		t.Errorf("%s", s)
	}
	allRun("an unknown caller")

	_ = r.d.Registry.GroupAdd("g", string(other.ID))
	if s := kill(boss.ID); !strings.Contains(s, "not_yours") || !strings.Contains(s, "did not start other:") || !strings.Contains(s, "`rsap stop @group:g`") || !strings.Contains(s, "one by one") {
		t.Errorf("%s", s)
	}
	for _, dry := range []bool{true, false} {
		if s := tool(boss.ID, false, dry); s.Code != "not_yours" || len(s.Tree) != 0 {
			t.Errorf("%+v", s)
		}
	}
	allRun("a foreign member")

	// one that is just being started by somebody else is foreign, too
	_ = r.d.Registry.GroupRemove("g", string(other.ID))
	_ = r.d.Registry.GroupAdd("g", "theirs")
	r.d.fan.begin("g", "theirs", other.ID)
	if s := kill(boss.ID); !strings.Contains(s, "did not start theirs:") {
		t.Errorf("%s", s)
	}
	r.d.fan.end("g", "theirs")
	allRun("a foreign member that starts")

	// a member does not stop its own group, whoever started the others, and not with force either
	_ = r.d.Registry.GroupAdd("g", string(other.ID))
	if err := r.d.Registry.Update(own[0], func(e *entity.Entity) { e.Parent = other.ID }); err != nil {
		t.Fatal(err)
	}
	if err := r.d.Registry.Update(own[1], func(e *entity.Entity) { e.Parent = other.ID }); err != nil {
		t.Fatal(err)
	}
	if s := kill(other.ID); !strings.Contains(s, "bad_request") || !strings.Contains(s, "in the group g itself") {
		t.Errorf("%s", s)
	}
	if s := tool(other.ID, true, false); s.Code != "bad_request" {
		t.Errorf("%+v", s)
	}
	allRun("a caller that is a member")

	if s := tool(boss.ID, true, false); s.Result != "stopped" || len(s.Tree) != 3 {
		t.Errorf("%+v", s)
	}
}

// What is stopped is what was checked, and the sessions of the caller that are being started belong to that.
func TestASessionThatIsAddedMeanwhileGoesOn(t *testing.T) {
	r, boss, other, own := killRig(t)
	_ = r.d.Registry.GroupAdd("g", "late")
	r.d.fan.begin("g", "late", boss.ID)
	replied := make(chan string, 1)
	go func() { replied <- controlAdapter{r.d}.Stop(context.Background(), "group:g", boss.ID) }()
	until(t, long, "the first are stopped", func() bool {
		return r.status(own[0]) == entity.StatusStopped && r.status(own[1]) == entity.StatusStopped
	})
	select {
	case s := <-replied:
		t.Fatalf("it did not wait for the one that is being started: %s", s)
	case <-time.After(time.Second):
	}
	if err := r.d.Registry.GroupAdd("g", string(other.ID)); err != nil {
		t.Fatal(err)
	}
	late := r.mustSpawn(hook.SpawnRequest{Alias: "late", Parent: boss.ID, Wait: long})
	until(t, long, "the late one is stopped", r.stopped(late.ID))
	_ = r.d.Registry.GroupStarted("g", "late", late.ID)
	r.d.fan.end("g", "late")
	if s := <-replied; !strings.Contains(s, "3 session(s) stopped") || strings.Contains(s, "other") {
		t.Errorf("%s", s)
	}
	if r.status(other.ID) == entity.StatusStopped {
		t.Error("a session that was added after the check was stopped")
	}
}
