package spawn

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func (w *world) spawn(alias string) Result {
	w.t.Helper()
	r, err := w.sp.Spawn(context.Background(), Request{Alias: alias, Prompt: "x"})
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

func (w *world) rests(f *Follower) Activity {
	w.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if a, ok := f.Look(); ok && a.AtRest {
			return a
		}
	}
	w.t.Fatal("the session never came to rest")
	return Activity{}
}

func atRest(a Activity) bool { return a.AtRest }

func TestActivityOfASession(t *testing.T) {
	w := newWorld(t, map[string]string{"FAKE_STATUS": "1", "FAKE_TURN_DELAY_MS": "300"})
	r := w.spawn("one")
	f := w.sp.Follow(r.ID)
	if a, ok := f.Look(); !ok || !a.Running || a.AtRest || a.Turns != 0 {
		t.Fatalf("in its first turn: %+v %v", a, ok)
	}
	if a := w.rests(f); a.Turns != 1 || !a.Running || time.Since(a.Last) > time.Minute {
		t.Fatalf("after it: %+v", a)
	}
	// At a question for permission it is not at rest, whatever the transcript says.
	file, _ := w.sp.findBySession(r.SessionID)
	path := filepath.Join(w.home, "sessions", strconv.Itoa(file.PID)+".json")
	b, _ := os.ReadFile(path)
	set := func(st string) {
		if err := os.WriteFile(path, []byte(strings.Replace(string(b), `"idle"`, `"`+st+`"`, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, st := range []string{"waiting", "busy"} {
		set(st)
		if a, _ := f.Look(); a.AtRest {
			t.Fatalf("at rest with status %s", st)
		}
	}
	set("idle")
	// A turn that its user broke off never ends in the transcript: the session's own word counts, after a while.
	writeTranscript(t, w.home, "other") // makes the directory
	tp := w.sp.Transcript(r.SessionID)
	tf, _ := os.OpenFile(tp, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = tf.WriteString(`{"type":"user","message":{"content":"go"}}` + "\n")
	tf.Close()
	if a, _ := f.Look(); a.AtRest {
		t.Fatal("at rest in a turn")
	}
	old := time.Now().Add(-2 * interrupted)
	if err := os.Chtimes(tp, old, old); err != nil {
		t.Fatal(err)
	}
	if a, _ := f.Look(); !a.AtRest {
		t.Fatal("a turn that was broken off keeps the session busy for ever")
	}
	if _, ok := w.sp.Follow("mach1/00000000").Look(); ok {
		t.Fatal("a session that does not exist has an activity")
	}
}

func TestStopIf(t *testing.T) {
	stops := 0
	w := newWorld(t, map[string]string{"FAKE_STATUS": "1", "FAKE_TURN_DELAY_MS": "200"}, func(c *Config) { c.OnStop = func(entity.ID) { stops++ } })
	r := w.spawn("one")
	ctx := context.Background()
	if done, err := w.sp.StopIf(ctx, r.ID, "idle", atRest); done || err != nil {
		t.Fatal("a session in its turn was stopped", err)
	}
	w.rests(w.sp.Follow(r.ID))
	before, _ := w.reg.Get(r.ID)
	for end := time.Now().Add(10 * time.Second); before.Status != entity.StatusIdle && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		before, _ = w.reg.Get(r.ID)
	}
	asked := 0
	during := make(chan bool, 1)
	done, err := w.sp.StopIf(ctx, r.ID, "idle", func(a Activity) bool { // work arrives in between
		if e, _ := w.reg.Get(r.ID); *e != *before {
			t.Errorf("nobody may take it for stopped yet: %+v", e)
		}
		if asked++; asked == 2 {
			go func() { during <- w.sp.Closing(ctx, r.ID) }()
			select {
			case x := <-during:
				t.Errorf("a message did not wait for the decision: %v", x)
			case <-time.After(50 * time.Millisecond):
			}
		}
		return asked == 1
	})
	if <-during {
		t.Error("the stop was called off, and the message goes to Wake all the same")
	}
	if e, _ := w.reg.Get(r.ID); done || err != nil || asked != 2 || !w.sp.Alive(r.ID) || e.Status != before.Status || e.PID != before.PID || e.Socket != before.Socket {
		t.Fatalf("called off: %v %v, asked %d, %+v", done, err, asked, e)
	}
	if done, err := w.sp.StopIf(ctx, r.ID, "idle", func(a Activity) bool {
		if e, _ := w.reg.Get(r.ID); *e != *before {
			t.Errorf("%+v", e)
		}
		if asked++; asked == 4 {
			go func() { during <- w.sp.Closing(ctx, r.ID) }()
		}
		time.Sleep(50 * time.Millisecond)
		return a.AtRest
	}); !done || err != nil {
		t.Fatal(done, err)
	}
	if !<-during || w.sp.Closing(ctx, r.ID) {
		t.Error("a message during the stop belongs to Wake, and later the socket is free")
	}
	if e, _ := w.reg.Get(r.ID); e.Status != entity.StatusStopped || w.sp.Alive(r.ID) {
		t.Fatalf("%+v", e)
	}
	if stops != 0 {
		t.Fatal("OnStop was called: it makes the parent miss the answer")
	}
	if done, _ := w.sp.StopIf(ctx, r.ID, "idle", nil); done {
		t.Fatal("stopped twice")
	}
	if err := w.sp.Wake(ctx, r.ID, [][]byte{[]byte("again")}); err != nil { // as after any stop
		t.Fatal(err)
	}
	if a := w.rests(w.sp.Follow(r.ID)); a.Turns != 2 {
		t.Fatalf("%+v", a)
	}
	if _, err := w.sp.StopIf(ctx, "mach1/00000000", "idle", nil); CodeOf(err) != CodeUnknownSession {
		t.Fatal(err)
	}
}

// A message that comes while a session is being stopped starts it again: it is not lost.
func TestMessageDuringAPolicyStop(t *testing.T) {
	w := newWorld(t, map[string]string{"FAKE_STATUS": "1"})
	r := w.spawn("one")
	w.rests(w.sp.Follow(r.ID))
	var wg sync.WaitGroup
	wg.Add(1)
	n := 0
	done, err := w.sp.StopIf(context.Background(), r.ID, "idle", func(Activity) bool {
		if n++; n == 2 {
			go func() {
				defer wg.Done()
				if err := w.sp.Wake(context.Background(), r.ID, [][]byte{[]byte("late")}); err != nil {
					t.Error(err)
				}
			}()
		}
		return true
	})
	if !done || err != nil {
		t.Fatal(done, err)
	}
	wg.Wait()
	if a := w.rests(w.sp.Follow(r.ID)); a.Turns != 2 {
		t.Fatalf("%+v", a)
	}
	if n := len(w.argvOf("resume")); n != 1 || len(w.db()) != 1 {
		t.Fatal(n, w.db())
	}
}

type testRoom struct{ log *[]string }

func (r *testRoom) Is(entity.ID) { *r.log = append(*r.log, "is") }
func (r *testRoom) Done()        { *r.log = append(*r.log, "done") }

func TestRoomIsAskedBeforeAProcessStarts(t *testing.T) {
	var log []string
	full := false
	var started []Request
	w := newWorld(t, map[string]string{"FAKE_STATUS": "1"}, func(c *Config) {
		c.OnStart = func(_ entity.ID, r Request) { started = append(started, r) }
		c.MakeRoom = func(_ context.Context, id entity.ID) (Room, error) {
			if full {
				return nil, newErr(CodeMachineFull, "full")
			}
			log = append(log, "ask "+string(id))
			return &testRoom{log: &log}, nil
		}
	})
	r, err := w.sp.Spawn(context.Background(), Request{Alias: "one", Prompt: "x", Policy: entity.Policy{MaxTurns: 3}})
	if err != nil || strings.Join(log[:3], ",") != "ask ,is,done" {
		t.Fatal(err, log)
	}
	if len(started) != 1 || started[0].Policy.MaxTurns != 3 {
		t.Fatal(started)
	}
	w.rests(w.sp.Follow(r.ID))
	full = true
	if _, err := w.sp.Spawn(context.Background(), Request{Alias: "two", Prompt: "x"}); CodeOf(err) != CodeMachineFull {
		t.Fatal(err)
	}
	if _, taken := w.reg.AliasHeld("two"); taken || len(w.argvOf("spawn")) != 1 {
		t.Fatal("a refused spawn left something behind")
	}
	// A message to a running session needs no room, one to a stopped session does.
	if err := w.sp.Wake(context.Background(), r.ID, [][]byte{[]byte("m")}); err != nil {
		t.Fatal(err)
	}
	if err := w.sp.Stop(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.sp.Wake(context.Background(), r.ID, [][]byte{[]byte("m")}); CodeOf(err) != CodeMachineFull {
		t.Fatal(err)
	}
	full, log = false, nil
	if err := w.sp.Wake(context.Background(), r.ID, [][]byte{[]byte("m")}); err != nil || strings.Join(log, ",") != "ask "+string(r.ID)+",done" {
		t.Fatal(err, log)
	}
}

func TestDropAClaudeSession(t *testing.T) {
	w := newWorld(t, nil)
	r := w.spawn("one")
	if err := w.sp.Stop(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if left := w.sp.Forget(context.Background(), r.ID); left != "" {
		t.Fatal(left)
	}
	if err := w.sp.Drop(r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.sp.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.reg.Get(r.ID); ok {
		t.Fatal("it came back")
	}
	if w.sp.Transcript(r.SessionID) == "" {
		t.Fatal("the transcript is gone")
	}
	if w.sp.Alive(r.ID) {
		t.Fatal("alive")
	}
}

func TestPoliciesOnAnotherAgent(t *testing.T) {
	w := newOtherWorld(t, "codex")
	ctx := context.Background()
	r, err := w.sp.Spawn(ctx, Request{Alias: "cx", With: "codex", Prompt: "x", Wait: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	f := w.sp.Follow(r.ID)
	var a Activity
	for end := time.Now().Add(20 * time.Second); !a.AtRest && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		a, _ = f.Look()
	}
	if !a.AtRest || a.Turns != 1 {
		t.Fatalf("%+v", a)
	}
	if done, err := w.sp.StopIf(ctx, r.ID, "idle", func(Activity) bool { return false }); done || err != nil || !w.sp.Alive(r.ID) {
		t.Fatal(done, err)
	}
	if done, err := w.sp.StopIf(ctx, r.ID, "idle", atRest); !done || err != nil || w.sp.Alive(r.ID) {
		t.Fatal(done, err)
	}
	if a, ok := f.Look(); !ok || a.Running || a.AtRest {
		t.Fatalf("%+v", a)
	}
	dir := w.sp.other(r.ID).s.Dir
	if err := w.sp.Drop(r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("RSAP's own record of the session is still there")
	}
	w.sp.loadOthers()
	if _, ok := w.reg.Get(r.ID); ok {
		t.Fatal("it came back")
	}
}

// Files that have not changed are not read again, and every change is seen: a status of the same length, a turn, a new file.
func TestFollowerReadsOnlyWhatChanged(t *testing.T) {
	w := newWorld(t, map[string]string{"FAKE_STATUS": "1"})
	r := w.spawn("one")
	f := w.sp.Follow(r.ID)
	w.rests(f)
	file, _ := w.sp.findBySession(r.SessionID)
	sess, tp := w.sp.sessionFile(file.PID), w.sp.Transcript(r.SessionID)
	age := func() {
		t.Helper()
		old := time.Now().Add(-10 * time.Second)
		for _, p := range []string{sess, tp} {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		f.Look()
	}
	age()
	// Marks in memory that a read would overwrite show whether there was one.
	f.status, f.tl.st.turns = "waiting", 7
	if a, _ := f.Look(); a.AtRest || a.Turns != 7 {
		t.Fatalf("read again without a change: %+v", a)
	}
	b, err := os.ReadFile(sess)
	if err != nil {
		t.Fatal(err)
	}
	f.status, f.tl.st.turns = "idle", 1
	write := func(st string) {
		if err := os.WriteFile(sess, []byte(strings.Replace(string(b), `"idle"`, `"`+st+`"`, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, st := range []string{"busy", "idle", "busy", "idle"} { // equally long, and as close together as can be
		write(st)
		if a, _ := f.Look(); a.AtRest != (st == "idle") {
			t.Fatalf("%s: %+v", st, a)
		}
	}
	age()
	tf, err := os.OpenFile(tp, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = tf.WriteString(`{"type":"system","subtype":"turn_duration"}` + "\n")
	tf.Close()
	if a, _ := f.Look(); a.Turns != 2 {
		t.Fatalf("a turn was missed: %+v", a)
	}
}
