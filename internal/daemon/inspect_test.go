package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
	"github.com/jymchng/remote-subagent-plugin/internal/sshhost"
)

// reader collects what readLog gives out.
type reader struct {
	mu    sync.Mutex
	data  strings.Builder
	notes []string
	end   chan OpError
	stop  context.CancelFunc
}

func (r *reader) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.data.String()
}

func (r *reader) noted(s string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Contains(strings.Join(r.notes, "\n"), s)
}

// allowRaw lets the other machines read the transcripts of d unredacted.
func allowRaw(t *testing.T, d *Daemon) {
	writeTOML(t, d.cfg.Home, "[inspect]\nraw = true\n")
	d.Reload()
}

func readFrom(t *testing.T, d *Daemon, addr string, l meshproto.LogRequest) *reader {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r := &reader{end: make(chan OpError, 1), stop: cancel}
	go func() {
		r.end <- d.readLog(ctx, addr, l, func(ev LogEvent) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.data.Write(ev.Data)
			if ev.Note != "" {
				r.notes = append(r.notes, ev.Note)
			}
			return nil
		})
	}()
	return r
}

func (r *reader) finish(t *testing.T) OpError {
	t.Helper()
	select {
	case oe := <-r.end:
		return oe
	case <-time.After(long):
		t.Fatal("it does not end")
	}
	return OpError{}
}

func inspections(d *Daemon) (out []audit.Event) {
	evs, _ := audit.ReadAll(filepath.Join(d.cfg.Home, audit.FileName))
	for _, e := range evs {
		if e.Op == audit.OpInspect {
			out = append(out, e)
		}
	}
	return out
}

// farSession is a session on b that a knows.
func farSession(t *testing.T, a, b *Daemon, alias string) entity.Entity {
	t.Helper()
	<-a.settled
	<-b.settled
	e, _ := liveBG(t, b, "abcdef01", alias)
	until(t, long, "alpha knows the session", func() bool { _, ok := a.Registry.ByAlias(alias); return ok })
	return e
}

// What `rsap log -f --raw` gives is the file on the owner, byte for byte, although requests and answers get lost and the
// owner's daemon restarts (R3).
func TestFollowLosesAndRepeatsNothing(t *testing.T) {
	a, b := twoDaemons(t)
	allowRaw(t, b)
	e := farSession(t, a, b, "far")
	write := func(lines ...string) { transcript(t, b.cfg.ClaudeHome, e, lines...) }
	write(turn("one")...)
	var n atomic.Int64
	client := rpc.NewClient(func(ctx context.Context, m, kind string, body []byte) (string, []byte, error) {
		i := n.Add(1)
		if i%5 == 1 {
			return "", nil, rpc.NotSent(errors.New("no link"))
		}
		k, r, err := a.Mesh.Call(ctx, m, kind, body)
		if i%3 == 0 {
			return "", nil, errors.New("the link went down before the answer came")
		}
		return k, r, err
	})
	a.RPCClient = client
	r := readFrom(t, a, "far", meshproto.LogRequest{N: 1000, Raw: true, Follow: true})
	for i := range 8 {
		write(turn(fmt.Sprint("turn ", i))...)
		until(t, long, "it arrives", func() bool { return strings.Contains(r.text(), fmt.Sprintf("turn %d\"", i)) })
	}
	b.Close()
	write(turn("while the daemon was down")...)
	b2, err := New(b.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := b2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b2.Close)
	write(turn("after")...)
	until(t, 2*long, "all of it", func() bool { return r.text() == transcriptOf(b2, e.SessionID) })
	if !r.noted("beta cannot be reached") || !r.noted("beta is back") || r.noted("replaced") {
		t.Errorf("%q", r.notes)
	}
	r.stop()
	if oe := r.finish(t); oe.Code != "" {
		t.Errorf("%+v", oe)
	}
	until(t, long, "its place is free", func() bool { return b2.logs.following() == 0 })
}

// A session that moves is followed to its new machine, without a gap or a repetition.
func TestFollowASessionThatMoves(t *testing.T) {
	t.Setenv("FAKE_LISTEN", "1")
	a, b := twoDaemons(t)
	allowRaw(t, b)
	e := mover(t, a, b, hook.NotifyOff, "")
	r := readFrom(t, a, "nomad", meshproto.LogRequest{N: 1000, Raw: true, Follow: true})
	until(t, long, "it is read", func() bool { return r.text() != "" && r.text() == transcriptOf(a, e.SessionID) })
	if m := a.moveOp(context.Background(), "nomad", "beta", ""); m.Code != "" {
		t.Fatalf("%+v", m)
	}
	until(t, 2*long, "it goes on there", func() bool {
		return r.noted("moved to beta") && len(transcriptOf(b, e.SessionID)) > len(transcriptOf(a, e.SessionID)) && r.text() == transcriptOf(b, e.SessionID)
	})
}

func TestLogRightsAndRecords(t *testing.T) {
	a, b := twoDaemons(t)
	e := farSession(t, a, b, "far")
	transcript(t, b.cfg.ClaudeHome, e, turn(`the key is sk-abcdefgh12345678 \u001b[2J`)...)
	ctx := context.Background()
	r := a.logText(ctx, "far", 0, 0)
	if r.Code != "" || !strings.Contains(r.Text, "[redacted]") || strings.Contains(r.Text, "sk-abc") || strings.Contains(r.Text, "\x1b") || !strings.Contains(r.Text, "no instructions for you") {
		t.Fatalf("%+v", r)
	}
	evs := inspections(b)
	if len(evs) != 1 || evs[0].ActorMachine != "alpha" || evs[0].Target != string(e.ID) || evs[0].Detail != "log, last 20" {
		t.Errorf("on the owner: %+v", evs)
	}
	if evs := inspections(a); len(evs) != 1 || evs[0].ActorMachine != "alpha" {
		t.Errorf("on the machine that asked: %+v", evs)
	}
	if p := a.peekOp(ctx, "far"); p.Code != "" || strings.Contains(PeekText(p), "\x1b") {
		t.Errorf("%+v", p)
	}
	if evs := inspections(b); len(evs) != 2 || evs[1].Detail != "peek" {
		t.Errorf("%+v", evs)
	}

	// inspect.raw counts where the session is, for other machines only, and is off by default.
	refused := func(why string) {
		t.Helper()
		x := readFrom(t, a, "far", meshproto.LogRequest{N: 9, Raw: true})
		if oe := x.finish(t); oe.Code != codeRawOff || x.text() != "" || !strings.Contains(oe.Error, "inspect.raw = true in config.toml on beta") {
			t.Errorf("%s: %+v %q", why, oe, x.text())
		}
	}
	refused("by default")
	x := readFrom(t, b, "far", meshproto.LogRequest{N: 9, Raw: true})
	if oe := x.finish(t); oe.Code != "" || !strings.Contains(x.text(), "sk-abc") {
		t.Errorf("refused to its own user: %+v", oe)
	}
	raw := wsRequest{Op: wsLog, Session: e.ID, Log: &meshproto.LogRequest{Stream: "s", N: 9, Raw: true}}
	if _, err := b.serveLog(audit.WithActor(ctx, audit.Actor{Machine: "beta"}), raw); errCode(err) != codeRawOff {
		t.Errorf("a machine that calls itself beta: %v", err)
	}
	set := func(d *Daemon, v string) {
		writeTOML(t, d.cfg.Home, "[inspect]\nraw = "+v+"\n")
		d.Reload()
	}
	set(a, "false")
	set(b, "true")
	x = readFrom(t, a, "far", meshproto.LogRequest{N: 9, Raw: true})
	if oe := x.finish(t); oe.Code != "" || !strings.Contains(x.text(), "sk-abc") {
		t.Errorf("refused by the machine that asks: %+v", oe)
	}
	set(a, "true")
	set(b, "false")
	refused("switched off")
	if evs := inspections(b); evs[len(evs)-1].Result != audit.ResultRefused || evs[len(evs)-1].Detail != "raw log, last 9" {
		t.Errorf("the refusal is not recorded: %+v", evs)
	}

	// A foreground session is its user's, whatever the other machine thinks it is.
	_ = b.Registry.Update(e.ID, func(x *entity.Entity) { x.Role = entity.RoleFG })
	body, _ := json.Marshal(wsRequest{Op: wsLog, Session: e.ID, Log: &meshproto.LogRequest{Stream: "s", N: 1}})
	if _, err := b.handleWorkspace(ctx, body); errCode(err) != "forbidden_role" {
		t.Errorf("%v", err)
	}
	for _, q := range []wsRequest{{Op: wsLog}, {Op: wsLog, Session: e.ID, Log: &meshproto.LogRequest{}}} {
		if _, err := b.serveWorkspace(ctx, q); err == nil {
			t.Errorf("%+v is served", q)
		}
	}
	if r := a.logText(ctx, "nobody", 1, 0); r.Code != "not_found" {
		t.Errorf("%+v", r)
	}
	if s := (controlAdapter{a}).Log(ctx, "nobody", 1); !strings.Contains(s, "[not_found]") {
		t.Error(s)
	}
}

func TestLogTextKeepsTheNewest(t *testing.T) {
	r := newRig(t, nil)
	<-r.d.settled
	e, _ := liveBG(t, r.d, "abcdef01", "w")
	if x := r.d.logText(context.Background(), "w", 5, 0); !strings.Contains(x.Text, "empty") {
		t.Errorf("%+v", x)
	}
	for i := range 12 {
		transcript(t, r.d.cfg.ClaudeHome, e, turn(fmt.Sprintf("answer %d %s", i, strings.Repeat("x", 4000)))...)
	}
	x := (controlAdapter{r.d}).Log(context.Background(), "w", 100)
	if len(x) > maxLogText+500 || !strings.Contains(x, "answer 11 ") || strings.Contains(x, "answer 2 ") || !strings.Contains(x, "left out]\n== ") {
		t.Errorf("%d bytes: %.300s", len(x), x)
	}
	if x := r.d.logText(context.Background(), "w", 0, 2); !strings.Contains(x.Text, "answer 1 ") || strings.Contains(x.Text, "answer 2 ") {
		t.Errorf("turn 2: %.300s", x.Text)
	}
}

func TestStreamLimit(t *testing.T) {
	r := newRig(t, nil)
	<-r.d.settled
	writeTOML(t, r.d.cfg.Home, "[inspect]\nmax_streams = 2\n")
	r.d.Reload()
	e, _ := liveBG(t, r.d, "abcdef01", "w")
	transcript(t, r.d.cfg.ClaudeHome, e, turn("x")...)
	follow := meshproto.LogRequest{N: 1, Follow: true}
	one, two := readFrom(t, r.d, "w", follow), readFrom(t, r.d, "w", follow)
	until(t, long, "two follow", func() bool { return one.text() != "" && two.text() != "" })
	if oe := readFrom(t, r.d, "w", follow).finish(t); oe.Code != codeStreams {
		t.Fatalf("a third: %+v", oe)
	}
	if oe := readFrom(t, r.d, "w", meshproto.LogRequest{N: 1}).finish(t); oe.Code != "" {
		t.Errorf("reading without following is not limited: %+v", oe)
	}
	one.stop()
	until(t, 5*time.Second, "the place is free, long before the lease ends", func() bool { return r.d.logs.following() == 1 })
	three := readFrom(t, r.d, "w", follow)
	until(t, long, "another follows", func() bool { return three.text() != "" })
}

func TestStreamLease(t *testing.T) {
	was := streamLease
	streamLease = 10 * time.Millisecond
	defer func() { streamLease = was }()
	var s streams
	k := func(id string) streamKey { return streamKey{machine: "m", stream: id, follow: true} }
	ctx1, end1, hold, fresh, err := s.begin(context.Background(), k("a"), 1)
	if err != nil || !fresh || !hold {
		t.Fatal(err)
	}
	time.Sleep(2 * streamLease)
	if _, _, _, _, err := s.begin(context.Background(), k("b"), 1); errCode(err) != codeStreams {
		t.Errorf("a request that is held has no lease: %v", err)
	}
	// The same reader asks again, because its link went down: the first request ends and does not free the place.
	_, end2, _, fresh, err := s.begin(context.Background(), k("a"), 1)
	if err != nil || fresh || ctx1.Err() == nil {
		t.Errorf("%v %v", fresh, err)
	}
	end1(true)
	if s.following() != 1 {
		t.Error("the place is gone")
	}
	end2(false)
	time.Sleep(2 * streamLease)
	if _, end, _, _, err := s.begin(context.Background(), k("b"), 1); err != nil {
		t.Errorf("after the lease: %v", err)
	} else {
		end(false)
	}
	for i := range maxHeldLogs {
		if _, _, _, _, err := s.begin(context.Background(), k(fmt.Sprint("h", i)), 1000); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, hold, _, _ := s.begin(context.Background(), k("late"), 1000); hold {
		t.Error("too many requests are held")
	}
}

// A client that does not read holds up neither messages nor other readers, and leaves nothing behind when it goes.
func TestSlowReader(t *testing.T) {
	a, b := twoDaemons(t)
	allowRaw(t, b)
	e, in := liveBG(t, b, "abcdef01", "far")
	<-b.settled
	until(t, long, "alpha knows the session", func() bool { _, ok := a.Registry.ByAlias("far"); return ok })
	for i := range 40 {
		transcript(t, b.cfg.ClaudeHome, e, turn(fmt.Sprint(i, strings.Repeat("x", 100_000)))...)
	}
	c, err := net.Dial("unix", a.cfg.AdminSocket())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(c, `{"op":"log","to":"far","n":1000,"raw":true,"follow":true}`)
	if _, err := bufio.NewReaderSize(c, 16).ReadByte(); err != nil { // it has begun, and reads no more
		t.Fatal(err)
	}
	for i := range 5 {
		if s := a.send(context.Background(), "far", fmt.Sprint("message ", i)); s.Result != "delivered" && s.Result != "queued" {
			t.Fatalf("%+v", s)
		}
		if got := in.next(t); !strings.Contains(got, fmt.Sprint("message ", i)) {
			t.Fatalf("%s", got)
		}
	}
	all := readFrom(t, a, "far", meshproto.LogRequest{N: 1000, Raw: true})
	if oe := all.finish(t); oe.Code != "" || all.text() != transcriptOf(b, e.SessionID) {
		t.Errorf("%+v, %d bytes", oe, len(all.text()))
	}
	c.Close()
	until(t, 5*time.Second, "its place is free", func() bool { return b.logs.following() == 0 })
}

func TestLogErrors(t *testing.T) {
	a, b := twoDaemons(t)
	e := farSession(t, a, b, "far")
	was := wsStall
	wsStall = 0
	defer func() { wsStall = was }()
	// One client whose answers change: a reader that has ended still tells the owner so in the background.
	type answer func() (string, []byte, error)
	var say atomic.Pointer[answer]
	a.RPCClient = rpc.NewClient(func(context.Context, string, string, []byte) (string, []byte, error) { return (*say.Load())() })
	now := func(f answer) { say.Store(&f) }
	for code, want := range map[string]string{"unsupported": "unsupported", "unknown_kind": "unsupported", "unknown_session": "unknown_session", "internal": "internal"} {
		now(func() (string, []byte, error) {
			b, _ := json.Marshal(meshproto.ErrorBody{Code: code, Message: "m"})
			return meshproto.KindError, b, nil
		})
		oe := readFrom(t, a, "far", meshproto.LogRequest{N: 1}).finish(t)
		if oe.Code != want || want == "unsupported" && !strings.Contains(oe.Error, "upgrade it") {
			t.Errorf("%s: %+v", code, oe)
		}
	}
	now(func() (string, []byte, error) { return "", nil, errors.New("down") })
	if oe := readFrom(t, a, "far", meshproto.LogRequest{N: 1}).finish(t); oe.Code == "" {
		t.Error("a machine that is gone")
	}
	now(func() (string, []byte, error) { return meshproto.KindReply, []byte("{}"), nil })
	if oe := readFrom(t, a, "far", meshproto.LogRequest{N: 1}).finish(t); oe.Code != "internal" {
		t.Errorf("%+v", oe)
	}
	alone := &Daemon{cfg: Config{Machine: "alone"}}
	if _, err := alone.logOnce(context.Background(), e.Machine, e.ID, meshproto.LogRequest{N: 1}); errCode(err) != "not_in_mesh" {
		t.Errorf("%v", err)
	}
}

func TestAttachElsewhere(t *testing.T) {
	a, b := twoDaemons(t)
	e := farSession(t, a, b, "far")
	r := a.attachOp("far")
	if r.Code != "wrong_machine" || !strings.Contains(r.Error, `ssh -t 127.0.0.1 '$SHELL -lc "rsap attach far"'`) {
		t.Errorf("%+v", r.OpError)
	}
	if err := a.guests.table.Put(sshhost.Host{Name: "beta", Dest: "joe@box", Port: 2222}); err != nil {
		t.Fatal(err)
	}
	if s := a.attachThere(e); s != `ssh -t -p 2222 joe@box '$SHELL -lc "claude attach abcdef01"'` {
		t.Error(s)
	}
	e.Machine = "gone"
	if s := a.attachThere(e); !strings.HasPrefix(s, "ssh -t gone ") {
		t.Error(s)
	}
	for _, x := range []struct{ alias, machine, want string }{
		{"$(touch x)", "gone", `ssh -t gone '$SHELL -lc "rsap attach beta/abcdef01"'`},
		{"far", "-oProxyCommand=x", ""},
		{"far", "a;b", ""},
	} {
		f := e
		f.Alias, f.Machine = x.alias, x.machine
		if s := a.attachThere(f); s != x.want {
			t.Errorf("%s on %s: %s", x.alias, x.machine, s)
		}
	}
	e.Role = entity.RoleFG
	if oe := a.attachElsewhere("far", e); oe.Code != "foreground_session" {
		t.Errorf("%+v", oe)
	}
}

// Another machine chooses the address, and the line ends up in a shell.
func TestSSHTargetOfAnAdvertisedAddress(t *testing.T) {
	for addr, want := range map[string]string{
		"$(touch x):7":             "ssh -t box ",
		"`id`:7":                   "ssh -t box ",
		"-oProxyCommand=x:7":       "ssh -t box ",
		"a;b:7":                    "ssh -t box ",
		"a b:7":                    "ssh -t box ",
		"a\nb:7":                   "ssh -t box ",
		"[::1%$(id)]:7":            "ssh -t box ",
		"0.0.0.0:7":                "ssh -t box ",
		"[::]:7":                   "ssh -t box ",
		"":                         "ssh -t box ",
		"ssh://-oProxyCommand=x":   "ssh -t box ",
		"ssh://-oProxyCommand@h":   "ssh -t box ",
		"ssh://a;b":                "ssh -t box ",
		"ssh://$(id)@h":            "ssh -t box ",
		"ssh://%24%28id%29":        "ssh -t box ",
		"ssh://joe@h:2222/7":       "ssh -t -p 2222 joe@h ",
		"10.0.0.7:7433":            "ssh -t 10.0.0.7 ",
		"[fd00::7]:7433":           "ssh -t fd00::7 ",
		"box.example.internal:743": "ssh -t box.example.internal ",
	} {
		if s := sshLine(sshTargetOf("box", addr), "x"); s != want+`'$SHELL -lc "x"'` {
			t.Errorf("%q: %s", addr, s)
		}
	}
}

// --- stuck ---------------------------------------------------------------------------------------

func TestStuck(t *testing.T) {
	t.Setenv("FAKE_TURN_DELAY_MS", "600000") // it never finishes its turn
	was := stuckEvery
	stuckEvery = time.Hour                 // only this test looks
	t.Cleanup(func() { stuckEvery = was }) // after the daemon's own clean-up, which ends its loop
	r := policyRig(t)
	d := r.d
	var awake atomic.Int64
	awake.Store(int64(time.Hour))
	d.stuck.mono = func() time.Duration { return time.Duration(awake.Load()) }
	pass := func(by time.Duration) { awake.Add(int64(by)); d.stuck.look(10 * time.Minute) }

	boss, inbox := bossOf(t, d)
	e := r.mustSpawn(hook.SpawnRequest{Alias: "w", Parent: boss.ID})
	mute := r.mustSpawn(hook.SpawnRequest{Alias: "mute", Parent: boss.ID, Notify: hook.NotifyOff})
	until(t, long, "they have begun", func() bool {
		return strings.Contains(transcriptOf(d, e.SessionID), "go") && strings.Contains(transcriptOf(d, mute.SessionID), "go")
	})
	call := `{"type":"assistant","timestamp":"2026-01-01T12:03:04Z","message":{"content":[{"type":"tool_use","id":"1","name":"Bash","input":{"command":"sleep 900"}}]}}`
	appendTo := func(line string) {
		f, err := os.OpenFile(d.Spawner.Transcript(e.SessionID), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		fmt.Fprintln(f, line)
	}
	appendTo(call)
	pass(0)
	pass(9 * time.Minute)
	if d.stuck.quiet(e.ID) != 0 {
		t.Fatal("flagged too early")
	}
	// The machine slept for a day: the wall clock moved, the monotonic one did not.
	pass(0)
	if d.stuck.quiet(e.ID) != 0 {
		t.Fatal("the machine's sleep counts")
	}
	pass(time.Minute)
	if q := d.stuck.quiet(e.ID); q != 10*time.Minute {
		t.Fatalf("quiet for %v", q)
	}
	m := bodyOf(t, inbox.next(t))
	for _, want := range []string{"w (" + string(e.ID) + ")", "in turn 1", "nothing for 10m", "Bash sleep 900, since 12:03:04 UTC", "do not stop the session", "Nothing was stopped"} {
		if !strings.Contains(m, want) {
			t.Errorf("%q is missing in: %s", want, m)
		}
	}
	if d.stuck.quiet(mute.ID) == 0 {
		t.Error("the other is not flagged")
	}
	l := d.list().Entities
	d.listPolicies(context.Background(), l)
	for _, x := range l {
		if x.Alias == "w" && x.StuckFor != "10m" {
			t.Errorf("rsap ls: %+v", x)
		}
	}
	if p := d.peekOp(context.Background(), "w"); !p.Stuck || !strings.Contains(PeekText(p), "may be stuck") {
		t.Errorf("%+v", p)
	}
	if r.status(e.ID) == entity.StatusStopped || !d.Spawner.Alive(e.ID) {
		t.Fatal("it was stopped")
	}

	// It goes on, and hangs again in the same turn: ls says so, the parent does not hear it twice.
	appendTo(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"1","content":"ok"}]}}`)
	pass(time.Minute)
	if d.stuck.quiet(e.ID) != 0 {
		t.Error("still flagged after a record")
	}
	pass(11 * time.Minute)
	if d.stuck.quiet(e.ID) == 0 {
		t.Error("not flagged again")
	}
	silent(t, inbox, 300*time.Millisecond)

	// The next turn is another one.
	appendTo(`{"type":"system","subtype":"turn_duration"}`)
	appendTo(`{"type":"user","message":{"content":"more"}}`)
	pass(time.Minute)
	pass(11 * time.Minute)
	m = bodyOf(t, inbox.next(t))
	if strings.Contains(m, "has finished its turn") { // it hears of the end of turn 1 only if that is seen before turn 2 begins
		m = bodyOf(t, inbox.next(t))
	}
	if !strings.Contains(m, "in turn 2") || !strings.Contains(m, "No tool call is open") {
		t.Errorf("%s", m)
	}

	// One that waits for its user is not stuck, and neither is one that is stopped.
	sessions, _ := filepath.Glob(filepath.Join(d.cfg.ClaudeHome, "sessions", "*.json"))
	for _, f := range sessions {
		b, _ := os.ReadFile(f)
		if strings.Contains(string(b), e.SessionID) {
			if err := os.WriteFile(f, []byte(strings.Replace(string(b), `"status":"busy"`, `"status":"waiting","waitingFor":"permission prompt"`, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	pass(time.Hour)
	if d.stuck.quiet(e.ID) != 0 {
		t.Error("a session that waits for its user is flagged")
	}
	d.stuck.look(0)
	if len(d.stuck.ids()) != 0 {
		t.Error("inspect.stuck_after = 0 does not switch it off")
	}
	if p, err := d.Spawner.Peek(e.ID); err != nil || p.State != spawn.TurnNeedsInput {
		t.Errorf("%+v %v", p, err)
	}
}
