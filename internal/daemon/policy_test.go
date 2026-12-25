package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/config"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/router"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

func policyRig(t *testing.T) *rig {
	t.Helper()
	t.Setenv("FAKE_STATUS", "1") // sessions say when they are idle
	was := lookEvery
	lookEvery = 50 * time.Millisecond
	r := newRig(t, nil)
	t.Cleanup(func() { r.d.Close(); lookEvery = was })
	<-r.d.settled
	return r
}

func (r *rig) spawn(q hook.SpawnRequest) (hook.SpawnResult, error) {
	q.Kind = hook.KindLocal
	if q.Task == "" {
		q.Task = "go"
	}
	return spawnerAdapter{r.d}.Spawn(context.Background(), q)
}

func (r *rig) mustSpawn(q hook.SpawnRequest) entity.Entity {
	r.t.Helper()
	res, err := r.spawn(q)
	if err != nil {
		r.t.Fatal(err)
	}
	e, ok := r.d.Registry.Get(res.ID)
	if !ok {
		r.t.Fatal("not registered")
	}
	return *e
}

func (r *rig) status(id entity.ID) entity.Status {
	e, ok := r.d.Registry.Get(id)
	if !ok {
		return ""
	}
	return e.Status
}

func (r *rig) stopped(id entity.ID) func() bool {
	return func() bool { return r.status(id) == entity.StatusStopped }
}

// session writes [session] of config.toml and reloads it.
func (r *rig) session(lines string) {
	r.t.Helper()
	if err := os.WriteFile(config.File(r.d.cfg.Home), []byte("[session]\n"+lines+"\n"), 0o600); err != nil {
		r.t.Fatal(err)
	}
	if rep := r.d.Reload(); rep.Error != "" || len(rep.Restart) != 0 {
		r.t.Fatalf("%+v", rep)
	}
}

func (r *rig) rec(id entity.ID) lifeRec {
	r.d.life.mu.Lock()
	defer r.d.life.mu.Unlock()
	if x := r.d.life.recs[id]; x != nil {
		return *x
	}
	return lifeRec{}
}

// bossOf is a session that a user opened, and what it receives.
func bossOf(t *testing.T, d *Daemon) (entity.Entity, *session) {
	t.Helper()
	e, in := liveBG(t, d, "aaaaaaaa", "boss")
	if err := d.Registry.Update(e.ID, func(x *entity.Entity) { x.Label, x.Role = "", entity.RoleFG }); err != nil {
		t.Fatal(err)
	}
	return e, in
}

const long = 20 * time.Second

func TestNothingStopsBySettingNothing(t *testing.T) {
	r := policyRig(t)
	e := r.mustSpawn(hook.SpawnRequest{Alias: "plain", Wait: long})
	x := r.rec(e.ID)
	if x.Policy != (entity.Policy{}) {
		t.Fatalf("%+v", x)
	}
	for _, l := range limits {
		if l.due(&x, r.d.life.now()+int64(1e12)) {
			t.Fatal("a limit nobody asked for")
		}
	}
	if w, err := r.d.servePolicy(context.Background(), wsRequest{}); err != nil || len(w.Policies) != 0 {
		t.Fatalf("%+v %v", w, err)
	}
}

func TestIdleStop(t *testing.T) {
	r := policyRig(t)
	boss, inbox := bossOf(t, r.d)
	e := r.mustSpawn(hook.SpawnRequest{Alias: "w", Wait: long, Parent: boss.ID, Policy: entity.Policy{IdleStop: 2 * time.Second}})
	until(t, long, "it is seen at rest", func() bool { return r.rec(e.ID).Idle > 0 })
	idle := r.rec(e.ID).Idle
	until(t, long, "stopped", r.stopped(e.ID))
	if d := time.Now().UnixMilli() - idle; d < 2000 {
		t.Errorf("stopped %d ms after it came to rest", d)
	}
	if m := bodyOf(t, inbox.next(t)); !strings.Contains(m, "w ("+string(e.ID)+") stopped: idle 2s.") || !strings.Contains(m, "background shells") {
		t.Errorf("%s", m)
	}
	b, _ := os.ReadFile(filepath.Join(r.d.cfg.Home, "audit.log"))
	if !strings.Contains(string(b), "policy: idle 2s") {
		t.Errorf("not in the audit trail: %s", b)
	}
	// A message wakes it, and afterwards it is stopped again.
	if s := r.d.deliverLine(context.Background(), string(e.ID), messageLine("", "uds:"+boss.Socket, "boss", "more"), router.Envelope{Local: boss.ID}); s.Result != "delivered" {
		t.Fatalf("%+v", s)
	}
	until(t, long, "awake, and it has answered", func() bool { return strings.Contains(transcriptOf(r.d, e.SessionID), "more") })
	until(t, long, "stopped again", r.stopped(e.ID))
}

func TestTimeLimit(t *testing.T) {
	t.Setenv("FAKE_TURN_DELAY_MS", "600000") // it never finishes its turn
	r := policyRig(t)
	boss, inbox := bossOf(t, r.d)
	e := r.mustSpawn(hook.SpawnRequest{Alias: "w", Parent: boss.ID, Policy: entity.Policy{Timeout: 2 * time.Second, IdleStop: time.Second}})
	kid, _ := liveBG(t, r.d, "cccccccc", "kid")
	r.d.watchSpawn(kid.ID, e.ID, hook.NotifyEvery, false)
	r.d.watchSpawn(e.ID, boss.ID, hook.NotifyAuto, false)
	until(t, long, "stopped", r.stopped(e.ID))
	if age := time.Now().UnixMilli() - r.rec(e.ID).From; age < 2000 {
		t.Errorf("stopped after %d ms", age)
	}
	m := bodyOf(t, inbox.next(t))
	if !strings.Contains(m, "stopped: time limit 2s") || !strings.Contains(m, "middle of a turn") {
		t.Errorf("%s", m)
	}
	silent(t, inbox, 700*time.Millisecond) // told once
	r.d.notify.mu.Lock()
	for id := range r.d.notify.todo {
		t.Errorf("%s is still watched", id)
	}
	r.d.notify.mu.Unlock()

	ctx := context.Background()
	if s := r.d.deliverLine(ctx, string(e.ID), messageLine("", "uds:"+boss.Socket, "boss", "more"), router.Envelope{Local: boss.ID}); s.Result != codeTimeUp || !strings.Contains(s.Detail, "rsap policy set w") {
		t.Errorf("%+v", s)
	}
	if s := r.d.resumeOp(ctx, "w", ""); s.Code != codeTimeUp {
		t.Errorf("%+v", s)
	}
	if p := r.d.policyOp(ctx, "w", nil); p.Refuses != codeTimeUp || p.Timeout == "" {
		t.Errorf("%+v", p)
	}
	if p := r.d.policyOp(ctx, "w", &policyOrder{Set: &entity.Policy{Timeout: entity.None}}); p.Refuses != "" || p.TimeoutAt != nil {
		t.Errorf("%+v", p)
	}
	if s := r.d.resumeOp(ctx, "w", ""); s.Code != "" {
		t.Errorf("%+v", s)
	}
}

func TestTurnBudget(t *testing.T) {
	r := policyRig(t)
	boss, inbox := bossOf(t, r.d)
	e := r.mustSpawn(hook.SpawnRequest{Alias: "w", Parent: boss.ID, Policy: entity.Policy{MaxTurns: 1}})
	r.d.watchSpawn(e.ID, boss.ID, hook.NotifyAuto, false)
	until(t, long, "stopped", r.stopped(e.ID))
	got := bodyOf(t, inbox.next(t)) + bodyOf(t, inbox.next(t))
	if !strings.Contains(got, "stopped: turn budget 1") || !strings.Contains(got, "reply to: go") {
		t.Errorf("the parent needs the answer and the reason: %s", got)
	}
	ctx := context.Background()
	if s := r.d.deliverLine(ctx, string(e.ID), messageLine("", "uds:"+boss.Socket, "boss", "more"), router.Envelope{Local: boss.ID}); s.Result != codeTurnsUsed {
		t.Errorf("%+v", s)
	}
	// Through its peer socket, as Claude Code sends: the sender gets a notice that says why.
	sendTo(t, r.d.Peers.SocketFor(e), string(idLine(boss.Socket, "m-1", "hello?")))
	if m := inbox.next(t); !strings.Contains(m, codeTurnsUsed) {
		t.Errorf("%s", m)
	}
	if p := r.d.policyOp(ctx, "w", &policyOrder{Set: &entity.Policy{MaxTurns: 2}}); p.TurnsLeft == nil || *p.TurnsLeft != 2 {
		t.Fatalf("%+v", p)
	}
	if s := r.d.resumeOp(ctx, "w", "again"); s.Code != "" {
		t.Fatalf("%+v", s)
	}
	until(t, long, "one is used", func() bool { p := r.d.policyOp(ctx, "w", nil); return p.TurnsLeft != nil && *p.TurnsLeft == 1 })
}

func TestQuietSessionTellsNobody(t *testing.T) {
	r := policyRig(t)
	boss, inbox := bossOf(t, r.d)
	e := r.mustSpawn(hook.SpawnRequest{Alias: "w", Wait: long, Parent: boss.ID, Notify: hook.NotifyOff, Policy: entity.Policy{IdleStop: 1500 * time.Millisecond}})
	r.d.watchSpawn(e.ID, boss.ID, hook.NotifyOff, false)
	until(t, long, "stopped", r.stopped(e.ID))
	silent(t, inbox, 500*time.Millisecond)
	// A parent that is stopped is not woken either.
	r.d.life.mu.Lock()
	r.d.life.recs[e.ID].Quiet = false
	r.d.life.mu.Unlock()
	if err := r.d.Registry.SetStatus(boss.ID, entity.StatusStopped); err != nil {
		t.Fatal(err)
	}
	r.d.life.stopped(e.ID, "idle", "")
	silent(t, inbox, 200*time.Millisecond)
	r.d.life.stopped("mach1/00000000", "idle", "")
}

func TestMaxRunning(t *testing.T) {
	t.Setenv("FAKE_LISTEN", "1")
	r := policyRig(t)
	r.session("max_running = 2")
	one := r.mustSpawn(hook.SpawnRequest{Alias: "one", Wait: long})
	two := r.mustSpawn(hook.SpawnRequest{Alias: "two", Wait: long})
	user, _ := liveBG(t, r.d, "eeeeeeee", "users") // one the user opened does not count
	_ = r.d.Registry.Update(user.ID, func(e *entity.Entity) { e.Label, e.Role = "", entity.RoleFG })
	three := r.mustSpawn(hook.SpawnRequest{Alias: "three", Wait: long})
	if r.status(one.ID) != entity.StatusStopped || r.status(two.ID) == entity.StatusStopped || r.status(user.ID) == entity.StatusStopped {
		t.Fatal("the one that was idle longest should have been stopped")
	}
	// Waking one is subject to the limit as well.
	if s := r.d.resumeOp(context.Background(), "one", ""); s.Code != "" {
		t.Fatalf("%+v", s)
	}
	until(t, long, "two makes room", r.stopped(two.ID))
	// Sessions that must not be idle-stopped, or that are at work, do not make room.
	p := r.d.policyOp(context.Background(), "three", &policyOrder{Set: &entity.Policy{IdleStop: entity.None}})
	if p.IdleStop != "0" {
		t.Fatalf("%+v", p)
	}
	r.d.policyOp(context.Background(), "one", &policyOrder{Set: &entity.Policy{IdleStop: entity.None}})
	_, err := r.spawn(hook.SpawnRequest{Alias: "four"})
	if errCode(err) != string(spawn.CodeMachineFull) || !strings.Contains(err.Error(), "session.max_running") {
		t.Fatalf("%v", err)
	}
	if n := len(r.d.life.occupied("")); n != 2 {
		t.Errorf("%d places are taken: a failed spawn must give its place back", n)
	}
	r.session("max_running = 0")
	r.mustSpawn(hook.SpawnRequest{Alias: "four"})
	if r.status(three.ID) == entity.StatusStopped {
		t.Error("three")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.d.life.roomMu <- struct{}{}
	if _, err := r.d.life.makeRoom(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	<-r.d.life.roomMu
}

func TestDefaultsAndPersistence(t *testing.T) {
	r := policyRig(t)
	r.session("default_timeout = \"3d\"\ndefault_idle_stop = \"2h\"")
	a := r.mustSpawn(hook.SpawnRequest{Alias: "a"})
	b := r.mustSpawn(hook.SpawnRequest{Alias: "b", Policy: entity.Policy{Timeout: entity.None, IdleStop: entity.None, MaxTurns: 9}})
	if p := r.rec(a.ID); p.Timeout != 72*time.Hour || p.IdleStop != 2*time.Hour {
		t.Fatalf("%+v", p)
	}
	if p := r.rec(b.ID); p.Timeout != 0 || p.IdleStop != entity.None || p.MaxTurns != 9 {
		t.Fatalf("%+v", p)
	}
	l := newLife(r.d)
	l.load()
	if got, want := *l.recs[a.ID], r.rec(a.ID); got.Policy != want.Policy || got.From != want.From || got.From == 0 {
		t.Fatalf("%+v, want %+v", got, want)
	}
	if err := os.WriteFile(l.path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	l = newLife(r.d)
	l.load()
	if len(l.recs) != 0 {
		t.Fatal(l.recs)
	}
	if _, err := os.Stat(l.path + ".bad"); err != nil {
		t.Fatal(err)
	}
	if i := r.d.life.info(entity.Entity{ID: "mach1/00000000"}); i.Timeout != "" {
		t.Fatal(i)
	}
	if c := r.d.life.take(a.ID); c == nil || c.Policy != r.rec(a.ID).Policy || r.d.life.take("mach1/00000000") != nil {
		t.Fatal(c)
	}
}

// The clocks: set forward or back, a machine that slept, and one that cannot say whether it slept.
func TestClockJumps(t *testing.T) {
	r := newRig(t, nil)
	r.d.Close()
	t0 := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		wall, mono, boot time.Duration
		noBoot           bool
		from, idle       time.Duration // how far they are moved
	}{
		"nothing":        {wall: time.Minute, mono: time.Minute, boot: time.Minute},
		"a little":       {wall: time.Minute + 2*time.Second, mono: time.Minute, boot: time.Minute},
		"set forward":    {wall: time.Hour, mono: time.Minute, boot: time.Minute, from: 59 * time.Minute, idle: 59 * time.Minute},
		"set back":       {wall: -time.Hour, mono: time.Minute, boot: time.Minute, from: -61 * time.Minute, idle: -61 * time.Minute},
		"slept":          {wall: time.Hour, mono: time.Minute, boot: time.Hour, idle: 59 * time.Minute},
		"slept and set":  {wall: 3 * time.Hour, mono: time.Minute, boot: time.Hour, from: 2 * time.Hour, idle: 179 * time.Minute},
		"slept, no boot": {wall: time.Hour, mono: time.Minute, noBoot: true, idle: 59 * time.Minute},
		"back, no boot":  {wall: -time.Hour, mono: time.Minute, noBoot: true, from: -61 * time.Minute, idle: -61 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLife(r.d)
			at := reading{wall: t0, mono: time.Hour, boot: 2 * time.Hour, hasBoot: !c.noBoot}
			l.read = func() reading { return at }
			ms := t0.UnixMilli()
			l.recs["mach1/aaaaaaaa"] = &lifeRec{From: ms, Idle: ms, touched: ms}
			l.recs["mach1/bbbbbbbb"] = &lifeRec{From: ms}
			l.lastGC = ms
			l.shift()
			at.wall, at.mono, at.boot = t0.Add(c.wall), at.mono+c.mono, at.boot+c.boot
			l.shift()
			x := l.recs["mach1/aaaaaaaa"]
			if x.From-ms != c.from.Milliseconds() || x.Idle-ms != c.idle.Milliseconds() || x.touched-ms != c.idle.Milliseconds() || l.lastGC-ms != c.from.Milliseconds() {
				t.Errorf("from moved %d, idle %d, gc %d", x.From-ms, x.Idle-ms, l.lastGC-ms)
			}
			if y := l.recs["mach1/bbbbbbbb"]; y.Idle != 0 {
				t.Error("a session at work became idle")
			}
		})
	}
	if c := readClocks(); c.wall.IsZero() || c.mono <= 0 {
		t.Errorf("%+v", c)
	}
}

func TestPolicyRefusals(t *testing.T) {
	r := policyRig(t)
	ctx := context.Background()
	user, _ := liveBG(t, r.d, "eeeeeeee", "users")
	_ = r.d.Registry.Update(user.ID, func(e *entity.Entity) { e.Label = "" })
	if p := r.d.policyOp(ctx, "users", &policyOrder{Set: &entity.Policy{Timeout: time.Hour}}); p.Code != "forbidden_role" {
		t.Errorf("%+v", p)
	}
	if p := r.d.policyOp(ctx, "nobody", nil); p.Code == "" {
		t.Errorf("%+v", p)
	}
	for _, q := range []adminRequest{{Timeout: "x"}, {IdleStop: "5"}, {MaxTurns: "-1"}} {
		if _, err := q.policy(); err == nil {
			t.Errorf("%+v was accepted", q)
		}
	}
	if p, err := (adminRequest{Timeout: "0", IdleStop: "1h30m", MaxTurns: "4"}).policy(); err != nil || p != (entity.Policy{Timeout: entity.None, IdleStop: 90 * time.Minute, MaxTurns: 4}) {
		t.Errorf("%+v %v", p, err)
	}
	if f := policyFail("m", &codedErr{"unsupported", "x"}); !strings.Contains(f.Error, "upgrade") {
		t.Errorf("%+v", f)
	}
	if f := policyFail("m", errors.New("x")); strings.Contains(f.Error, "upgrade") {
		t.Errorf("%+v", f)
	}
}

func TestPoliciesAcrossTheMesh(t *testing.T) {
	t.Setenv("FAKE_STATUS", "1")
	was := lookEvery
	lookEvery = 50 * time.Millisecond
	a, b := twoDaemons(t)
	t.Cleanup(func() { a.Close(); b.Close(); lookEvery = was })
	<-a.settled
	<-b.settled
	ctx := context.Background()
	boss, inbox := bossOf(t, a)
	// bossOf registers it first and then takes its label away: beta refuses a parent it still knows by the first version
	until(t, long, "beta knows the parent", func() bool { e, ok := b.Registry.Get(boss.ID); return ok && !e.Spawned() })
	res, err := a.spawnRemote(ctx, hook.SpawnRequest{Kind: hook.KindRemote, Machine: "beta", Alias: "far", Task: "go", Wait: long, Parent: boss.ID,
		Policy: entity.Policy{MaxTurns: 1, Timeout: time.Hour}})
	if err != nil {
		t.Fatal(err)
	}
	if m := bodyOf(t, inbox.next(t)); !strings.Contains(m, "turn budget 1") {
		t.Errorf("%s", m)
	}
	until(t, long, "alpha knows that it is stopped", func() bool { e, _ := a.Registry.Get(res.ID); return e != nil && e.Status == entity.StatusStopped })
	if s := a.resumeOp(ctx, "far", ""); s.Code != codeTurnsUsed {
		t.Errorf("%+v", s)
	}
	e, _ := a.Registry.Get(res.ID)
	sendTo(t, a.Peers.SocketFor(*e), string(idLine(boss.Socket, "m-1", "hello?")))
	if m := inbox.next(t); !strings.Contains(m, codeTurnsUsed) {
		t.Errorf("%s", m)
	}
	list := []Listed{{ID: string(res.ID), Label: "REMOTE", Role: "bg"}, {ID: "alpha/aaaaaaaa", Label: "REMOTE", Role: "bg"}}
	a.listPolicies(ctx, list)
	if list[0].TurnsLeft == nil || *list[0].TurnsLeft != 0 || list[0].TimeoutAt == nil || list[0].Refuses != codeTurnsUsed || list[1].TurnsLeft != nil {
		t.Errorf("%+v", list)
	}
	if p := a.policyOp(ctx, "far", &policyOrder{Set: &entity.Policy{MaxTurns: 3}}); p.Code != "" || *p.TurnsLeft != 3 {
		t.Errorf("%+v", p)
	}
	if s := a.resumeOp(ctx, "far", "again"); s.Code != "" {
		t.Errorf("%+v", s)
	}
}

// With auto placement a full machine is left out; named, it is an error.
func TestPlacementPassesOverAFullMachine(t *testing.T) {
	t.Setenv("FAKE_TURN_DELAY_MS", "600000")
	a, b := twoDaemons(t)
	<-a.settled
	<-b.settled
	setMax := func(d *Daemon, n string) {
		if err := os.WriteFile(config.File(d.cfg.Home), []byte("[session]\nmax_running = "+n+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if r := d.Reload(); r.Error != "" {
			t.Fatal(r.Error)
		}
	}
	setMax(b, "1")
	ctx := context.Background()
	start := func(m, alias string) (hook.SpawnResult, error) {
		return a.spawnRemote(ctx, hook.SpawnRequest{Kind: hook.KindRemote, Machine: m, Alias: alias, Task: "go"})
	}
	if _, err := start("beta", "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := start("beta", "two"); errCode(err) != "machine_full" {
		t.Fatalf("%v", err)
	}
	for _, n := range []string{"two", "three", "four"} { // some of them would go to beta
		res, err := start("auto", n)
		if err != nil {
			t.Fatal(err)
		}
		if m, _, _ := res.ID.Split(); m != "alpha" {
			t.Fatalf("%s runs on %s", n, m)
		}
	}
	setMax(a, "1")
	if _, err := start("auto", "five"); errCode(err) != "machine_full" {
		t.Fatalf("%v", err)
	}
}

func TestPolicyMovesWithTheSession(t *testing.T) {
	a, b := twoDaemons(t)
	e := mover(t, a, b, hook.NotifyOff, "")
	ctx := context.Background()
	a.policyOp(ctx, "nomad", &policyOrder{Set: &entity.Policy{Timeout: time.Hour, IdleStop: 2 * time.Hour}})
	from := a.life.take(e.ID).From
	if r := a.moveOp(ctx, "nomad", "beta", ""); r.Code != "" {
		t.Fatalf("%+v", r)
	}
	id, _ := entity.MakeID("beta", strings.SplitN(string(e.ID), "/", 2)[1])
	got := b.life.take(id)
	if got == nil || got.Timeout != time.Hour || got.IdleStop != 2*time.Hour || got.From != from {
		j, _ := json.Marshal(got)
		t.Fatalf("%s", j)
	}
}

// A message that comes while an idle stop is being decided, and calls it off, reaches the session as it runs.
func TestMessageCallsOffAStop(t *testing.T) {
	t.Setenv("FAKE_LISTEN", "1")
	r := policyRig(t)
	boss, _ := bossOf(t, r.d)
	e := r.mustSpawn(hook.SpawnRequest{Alias: "w", Wait: long, Parent: boss.ID})
	until(t, long, "at rest", func() bool { a, ok := r.d.Spawner.Follow(e.ID).Look(); return ok && a.AtRest })
	before, _ := r.d.Registry.Get(e.ID)
	sent := make(chan SendReply, 1)
	n := 0
	done, err := r.d.Spawner.StopIf(context.Background(), e.ID, "idle", func(spawn.Activity) bool {
		if n++; n == 1 {
			go func() {
				sent <- r.d.deliverLine(context.Background(), string(e.ID), messageLine("", "uds:"+boss.Socket, "boss", "just in time"), router.Envelope{Local: boss.ID})
			}()
		}
		return n == 1
	})
	if s := <-sent; done || err != nil || s.Result != "delivered" {
		t.Fatal(done, err, s)
	}
	until(t, long, "it has the message", func() bool { return strings.Contains(transcriptOf(r.d, e.SessionID), "just in time") })
	if x, _ := r.d.Registry.Get(e.ID); x.PID != before.PID || strings.Contains(transcriptOf(r.d, e.SessionID), "reply to: <cross") {
		t.Fatalf("it was stopped and started again: %+v", x)
	}
}

// The daemon ends between the decision to stop a session and the message to its parent.
func TestStopInterruptedByACrash(t *testing.T) {
	t.Setenv("FAKE_LISTEN", "1")
	r := policyRig(t)
	// a parent with a process of its own, or the next daemon rightly finds that it does not run, and tells it nothing
	boss := r.mustSpawn(hook.SpawnRequest{Alias: "boss", Wait: long, AllowSpawn: 1})
	gone := r.mustSpawn(hook.SpawnRequest{Alias: "gone", Wait: long, Parent: boss.ID, Policy: entity.Policy{IdleStop: time.Hour}})
	runs := r.mustSpawn(hook.SpawnRequest{Alias: "runs", Wait: long, Parent: boss.ID, Policy: entity.Policy{IdleStop: 2 * time.Second}})
	if _, err := r.d.Spawner.StopIf(context.Background(), gone.ID, "idle 1h", nil); err != nil {
		t.Fatal(err)
	}
	r.d.life.mu.Lock()
	r.d.life.recs[gone.ID].End = "idle 1h"
	r.d.life.recs[runs.ID].End = "idle 2s"
	r.d.life.save()
	saved, _ := os.ReadFile(r.d.life.path)
	r.d.life.mu.Unlock()
	reg := *mustGet(t, r.d, runs.ID)
	r.d.Close()
	if err := os.WriteFile(r.d.life.path, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := New(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	r.d = d
	<-d.settled
	if e := mustGet(t, d, runs.ID); !running(e) || e.PID != reg.PID {
		t.Fatalf("the session that runs: %+v", e)
	}
	for _, want := range []string{"gone (" + string(gone.ID) + ") stopped: idle 1h", "runs (" + string(runs.ID) + ") stopped: idle 2s"} {
		until(t, long, "the parent hears: "+want, func() bool { return strings.Contains(transcriptOf(d, boss.SessionID), want) })
	}
	until(t, long, "stopped", r.stopped(runs.ID))
	until(t, long, "nothing more to tell", func() bool { return r.rec(gone.ID).End == "" && r.rec(runs.ID).End == "" })
}

func mustGet(t *testing.T, d *Daemon, id entity.ID) *entity.Entity {
	t.Helper()
	e, ok := d.Registry.Get(id)
	if !ok {
		t.Fatalf("%s is not registered", id)
	}
	return e
}

// BenchmarkBefore is what policies cost each delivery to a session that has none, on a machine where 100 others do.
func BenchmarkBefore(b *testing.B) {
	d := &Daemon{cfg: Config{Home: b.TempDir()}}
	l := newLife(d)
	for i := range 100 {
		l.recs[entity.ID(fmt.Sprintf("mach1/%08x", i))] = &lifeRec{Policy: entity.Policy{IdleStop: time.Hour}}
	}
	l.recs["mach1/ffffffff"] = &lifeRec{}
	l.gate()
	b.ReportAllocs()
	for b.Loop() {
		if err := l.before("mach1/ffffffff"); err != nil {
			b.Fatal(err)
		}
	}
}
