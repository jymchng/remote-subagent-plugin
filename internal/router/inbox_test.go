package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

const slot = 150 * time.Millisecond

func pacedEnv(t testing.TB, p Pacing, mod func(*Config)) *env {
	e := newEnv(t, mod)
	e.r.SetPacing(p)
	return e
}

func pacedLine(from, id, text string) []byte {
	b, _ := json.Marshal(map[string]any{"msgV": 1, "msg_id": id, "type": "user", "from": "uds:" + from,
		"message": map[string]any{"role": "user", "content": `<cross-session-message from="uds:` + from + `">` + text + `</cross-session-message>`}})
	return b
}

// submitAll submits n messages from one sender and returns a function that waits for the results.
func submitAll(e *env, to entity.ID, from, prefix string, n int, env func(i int) Envelope) func() []Result {
	res := make([]Result, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		var v Envelope
		if env != nil {
			v = env(i)
		}
		e.r.SubmitFunc(context.Background(), string(to), pacedLine(from, fmt.Sprintf("%s-%03d", prefix, i), fmt.Sprintf("body %s-%03d.", prefix, i)), v,
			func(r Result) { res[i] = r; wg.Done() })
	}
	return func() []Result { wg.Wait(); return res }
}

func inOrder(t *testing.T, text, prefix string, n int) {
	t.Helper()
	at := -1
	for i := 0; i < n; i++ {
		tok := fmt.Sprintf("body %s-%03d.", prefix, i)
		if c := strings.Count(text, tok); c != 1 {
			t.Fatalf("%q arrived %d times", tok, c)
		}
		j := strings.Index(text, tok)
		if j < at {
			t.Fatalf("%q out of order", tok)
		}
		at = j
	}
}

func drainBodies(t *testing.T, f *fakeSession) (lines int, text string) {
	t.Helper()
	for {
		select {
		case l := <-f.lines:
			m, err := wire.Parse(l)
			if err != nil {
				t.Fatalf("%v: %s", err, l)
			}
			lines++
			text += m.Body
		default:
			return lines, text
		}
	}
}

// A burst from several senders: the first message goes at once, the rest wait for the slot and arrive as one
// line, every message once and in order per sender, and every sender is told only after the write.
func TestBurstIsPacedAndMerged(t *testing.T) {
	e := pacedEnv(t, Pacing{Interval: slot}, nil)
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", nil)
	dst := e.add(t, "dddddddd", nil)
	f := listen(t, dst.Socket)
	start := time.Now()
	wa := submitAll(e, dst.ID, a.Socket, "a", 50, nil)
	wb := submitAll(e, dst.ID, b.Socket, "b", 50, nil)
	for _, r := range append(wa(), wb()...) {
		if r.Result != Delivered || r.To != string(dst.ID) || r.MsgID == "" {
			t.Fatalf("%+v", r)
		}
	}
	if took := time.Since(start); took < slot || took > 6*slot {
		t.Fatalf("100 messages took %v: want one slot of %v", took, slot)
	}
	time.Sleep(20 * time.Millisecond)
	lines, text := drainBodies(t, f)
	if lines != 2 {
		t.Fatalf("%d lines written, want 2 (one at once, the rest merged)", lines)
	}
	inOrder(t, text, "a", 50)
	inOrder(t, text, "b", 50)
	if !strings.Contains(text, "rsap:msg a-000") || !strings.Contains(text, "rsap:msg b-049") {
		t.Fatal("messages are not marked with their msg_id")
	}
	if !strings.Contains(text, "from uds:"+e.peer(b)) {
		t.Fatal("the merged line does not name the second sender's reply address")
	}
	if got := e.r.Stats().Delivered; got != 100 {
		t.Fatalf("Delivered = %d, want 100", got)
	}
}

func TestMaxBatchSplitsTheMergedLine(t *testing.T) {
	size := len(pacedLine("/x/aaaaaaaa.sock", "a-000", "body a-000."))
	e := pacedEnv(t, Pacing{Interval: 40 * time.Millisecond, MaxBatch: 6 * size}, nil)
	a := e.add(t, "aaaaaaaa", nil)
	dst := e.add(t, "dddddddd", nil)
	f := listen(t, dst.Socket)
	submitAll(e, dst.ID, a.Socket, "a", 20, nil)()
	time.Sleep(20 * time.Millisecond)
	lines, text := drainBodies(t, f)
	if lines < 5 || lines > 12 {
		t.Fatalf("%d lines", lines)
	}
	inOrder(t, text, "a", 20)
}

// Pacing off is today's behaviour: every line is written at once and byte for byte what it was.
func TestPacingOffChangesNothing(t *testing.T) {
	e := pacedEnv(t, Pacing{}, nil)
	a := e.add(t, "aaaaaaaa", nil)
	dst := e.add(t, "dddddddd", nil)
	f := listen(t, dst.Socket)
	for i := 0; i < 5; i++ {
		in := pacedLine(a.Socket, fmt.Sprint("m", i), "x")
		if r := e.r.Handle(context.Background(), string(dst.ID), in); !bytes.Contains(r, []byte(`"delivered"`)) {
			t.Fatalf("%s", r)
		}
		want, _ := wire.RewriteFrom(in, "uds:"+e.peer(a), string(a.ID))
		if got := f.next(t); !bytes.Equal(got, want) {
			t.Fatalf("line changed:\n%s\n%s", got, want)
		}
	}
	if n := e.r.inbox.active.Load(); n != 0 {
		t.Fatalf("%d inboxes in use", n)
	}
}

// Turning pacing off while messages wait must not let a new message overtake them.
func TestTurningPacingOffKeepsTheOrder(t *testing.T) {
	e := pacedEnv(t, Pacing{Interval: slot}, nil)
	a := e.add(t, "aaaaaaaa", nil)
	dst := e.add(t, "dddddddd", nil)
	f := listen(t, dst.Socket)
	w := submitAll(e, dst.ID, a.Socket, "a", 10, nil)
	e.r.SetPacing(Pacing{})
	e.r.Handle(context.Background(), string(dst.ID), pacedLine(a.Socket, "late", "late one"))
	w()
	time.Sleep(20 * time.Millisecond)
	_, text := drainBodies(t, f)
	inOrder(t, text, "a", 10)
	if strings.Index(text, "late one") < strings.Index(text, "body a-009.") {
		t.Fatal("a new message overtook the waiting ones")
	}
}

func TestFullInboxRefusesWithBusy(t *testing.T) {
	e := pacedEnv(t, Pacing{Interval: slot, MaxQueue: 5}, nil)
	a := e.add(t, "aaaaaaaa", nil)
	dst := e.add(t, "dddddddd", nil)
	listen(t, dst.Socket)
	res := submitAll(e, dst.ID, a.Socket, "a", 10, nil)()
	n := map[Code]int{}
	for _, r := range res {
		n[r.Result]++
	}
	if n[Busy]+n[Delivered] != 10 || n[Busy] < 4 || n[Delivered] < 5 {
		t.Fatalf("%v", n)
	}
}

// After a failed write no later message of the same group is written: its sender retries the failed one, and
// the later ones must not overtake it. Messages without a group are still tried.
func TestGroupStopsAtTheFirstFailure(t *testing.T) {
	var mu sync.Mutex
	fail := true
	var got []string
	e := pacedEnv(t, Pacing{Interval: slot}, func(c *Config) {
		c.Dial = func(ctx context.Context, socket string) (net.Conn, error) {
			mu.Lock()
			defer mu.Unlock()
			if fail {
				fail = false
				return nil, fmt.Errorf("the session hiccuped")
			}
			p, q := net.Pipe()
			go func() {
				b := make([]byte, 64<<10)
				n, _ := q.Read(b)
				mu.Lock()
				got = append(got, string(b[:n]))
				mu.Unlock()
				q.Close()
			}()
			return p, nil
		}
	})
	dst := e.add(t, "dddddddd", nil)
	local := e.add(t, "aaaaaaaa", nil)
	g := &Group{}
	w := submitAll(e, dst.ID, "/remote", "r", 5, func(int) Envelope { return Envelope{Sender: "m2/00000001", Group: g} })
	wl := submitAll(e, dst.ID, local.Socket, "l", 1, nil)
	for i, r := range w() {
		if r.Result != Unreachable {
			t.Fatalf("message %d after the failure: %+v", i, r)
		}
	}
	if r := wl()[0]; r.Result != Delivered {
		t.Fatalf("an unrelated message was refused: %+v", r)
	}
	// the retry, as a new group
	for _, r := range submitAll(e, dst.ID, "/remote", "r", 5, func(int) Envelope { return Envelope{Sender: "m2/00000001", Group: &Group{}} })() {
		if r.Result != Delivered {
			t.Fatalf("retry: %+v", r)
		}
	}
	text := func() string { mu.Lock(); defer mu.Unlock(); return strings.Join(got, "") }
	for end := time.Now().Add(2 * time.Second); !strings.Contains(text(), "body r-004.") && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond) // the reader records a line just after the write returned
	}
	inOrder(t, text(), "r", 5)
}

// The origin sends a message again when the owner took too long to answer. While the first copy still waits,
// the second joins it: one delivery, two answers.
func TestRepeatOfAWaitingMessageJoinsIt(t *testing.T) {
	e := pacedEnv(t, Pacing{Interval: slot}, nil)
	dst := e.add(t, "dddddddd", nil)
	f := listen(t, dst.Socket)
	env := func(int) Envelope { return Envelope{Sender: "m2/00000001", Group: &Group{}} }
	w1 := submitAll(e, dst.ID, "/remote", "r", 4, env)
	w2 := submitAll(e, dst.ID, "/remote", "r", 4, env)
	for _, r := range append(w1(), w2()[1:]...) { // the first may have been written before its repeat came
		if r.Result != Delivered {
			t.Fatalf("%+v", r)
		}
	}
	time.Sleep(2 * slot)
	_, text := drainBodies(t, f)
	for i := 1; i < 4; i++ {
		if n := strings.Count(text, fmt.Sprintf("body r-%03d.", i)); n != 1 {
			t.Fatalf("message %d delivered %d times", i, n)
		}
	}
}

func TestIdleInboxesAreDropped(t *testing.T) {
	e := pacedEnv(t, Pacing{Interval: 30 * time.Millisecond}, nil)
	a := e.add(t, "aaaaaaaa", nil)
	dst := e.add(t, "dddddddd", nil)
	listen(t, dst.Socket)
	submitAll(e, dst.ID, a.Socket, "a", 5, nil)()
	deadline := time.Now().Add(3 * time.Second)
	for e.r.inbox.active.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the inbox of an idle session was not dropped")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCloseAnswersWaitingMessages(t *testing.T) {
	e := pacedEnv(t, Pacing{Interval: time.Hour}, nil)
	a := e.add(t, "aaaaaaaa", nil)
	dst := e.add(t, "dddddddd", nil)
	listen(t, dst.Socket)
	w := submitAll(e, dst.ID, a.Socket, "a", 5, nil)
	time.Sleep(50 * time.Millisecond)
	e.r.Close()
	for i, r := range w()[1:] {
		if r.Result != Unreachable {
			t.Fatalf("%d: %+v", i+1, r)
		}
	}
}

// Observe hears of every message a local session sent, first that it waits and then its outcome, and of
// nothing that came from another machine.
func TestObserveReportsEachOutcome(t *testing.T) {
	var mu sync.Mutex
	seen := map[string][]Code{}
	e := pacedEnv(t, Pacing{Interval: slot}, func(c *Config) {
		c.Observe = func(sender entity.Entity, line []byte, r Result) {
			m, err := wire.Parse(line)
			if err != nil || m.MsgID != r.MsgID {
				t.Errorf("line %q for %+v (%v)", line, r, err)
			}
			mu.Lock()
			seen[r.MsgID] = append(seen[r.MsgID], r.Result)
			mu.Unlock()
		}
	})
	a := e.add(t, "aaaaaaaa", nil)
	dst := e.add(t, "dddddddd", nil)
	listen(t, dst.Socket)
	submitAll(e, dst.ID, a.Socket, "a", 2, nil)()
	submitAll(e, "m1/99999999", a.Socket, "gone", 1, nil)()
	submitAll(e, dst.ID, "/remote", "r", 1, func(int) Envelope { return Envelope{Sender: "m2/00000001"} })()
	mu.Lock()
	defer mu.Unlock()
	want := map[string][]Code{"a-000": {Delivered}, "a-001": {Waiting, Delivered}, "gone-000": {UnknownDestination}}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Fatalf("observed %v, want %v", seen, want)
	}
}
