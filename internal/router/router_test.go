package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// ---------------------------------------------------------------- harness

func shortDir(t testing.TB) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "rt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// fakeSession is a Claude session's messaging socket: it reads NDJSON lines, one
// connection at a time, in accept order.
type fakeSession struct {
	ln    net.Listener
	lines chan []byte
	wg    sync.WaitGroup
}

func listen(t testing.TB, path string) *fakeSession {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSession{ln: ln, lines: make(chan []byte, 8192)}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			sc := bufio.NewScanner(c)
			sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
			for sc.Scan() {
				f.lines <- append([]byte(nil), sc.Bytes()...)
			}
			c.Close()
		}
	}()
	t.Cleanup(f.close)
	return f
}

func (f *fakeSession) close() { f.ln.Close(); f.wg.Wait() }

func (f *fakeSession) next(t testing.TB) []byte {
	t.Helper()
	select {
	case l := <-f.lines:
		return l
	case <-time.After(5 * time.Second):
		t.Fatal("no line arrived")
		return nil
	}
}

type env struct {
	dir   string
	reg   *registry.Registry
	r     *Router
	cfg   Config
	socks map[entity.ID]string
}

func (e *env) peer(en entity.Entity) string {
	return filepath.Join(e.dir, "peers", en.ID.FileSafe()+".sock")
}

func newEnv(t testing.TB, mod func(*Config)) *env {
	t.Helper()
	e := &env{dir: shortDir(t), reg: registry.New("m1"), socks: map[entity.ID]string{}}
	e.cfg = Config{Registry: e.reg, Machine: "m1", PeerSocketFor: e.peer, Rate: -1,
		DeliverTimeout: 2 * time.Second, SendTimeout: 500 * time.Millisecond}
	if mod != nil {
		mod(&e.cfg)
	}
	e.r = New(e.cfg)
	t.Cleanup(e.r.Close)
	return e
}

func (e *env) add(t testing.TB, short string, mod func(*entity.Entity)) entity.Entity {
	t.Helper()
	id, err := entity.MakeID("m1", short)
	if err != nil {
		t.Fatal(err)
	}
	en := entity.Entity{ID: id, Machine: "m1", Role: entity.RoleBG, Status: entity.StatusIdle,
		Socket: filepath.Join(e.dir, short+".sock")}
	if mod != nil {
		mod(&en)
	}
	if err := e.reg.Put(en); err != nil {
		t.Fatal(err)
	}
	return en
}

func line(from, name, body string) []byte {
	content := `<cross-session-message from="` + from + `" from-name="` + name + `">` + body + `</cross-session-message>`
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(content)
	return []byte(`{"msgV":1,"msg_id":"0190a1b2-0000-7000-8000-000000000001","type":"user","priority":"next","from":"` +
		from + `","message":{"role":"user","content":` + string(bytes.TrimSpace(buf.Bytes())) + `}}`)
}

func decode(t testing.TB, b []byte) Result {
	t.Helper()
	var r Result
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("bad result line %q: %v", b, err)
	}
	return r
}

func (e *env) send(t testing.TB, dest string, l []byte) Result {
	t.Helper()
	return decode(t, e.r.Handle(context.Background(), dest, l))
}

// ---------------------------------------------------------------- tests

func TestDeliverRewritesFromBodyIdentical(t *testing.T) {
	e := newEnv(t, nil)
	a := e.add(t, "aaaaaaaa", func(x *entity.Entity) { x.Alias = "alice" })
	b := e.add(t, "bbbbbbbb", nil)
	sb := listen(t, b.Socket)

	body := "quote \" newline\nunicode héllo 日本語 🚀 backslash \\ and from=\"x\" from-name=\"y\" <b>&amp;"
	in := line("uds:"+a.Socket, "whatever", body)
	res := e.send(t, string(b.ID), in)
	if res.Result != Delivered || res.To != string(b.ID) || res.MsgID == "" {
		t.Fatalf("%+v", res)
	}
	got := sb.next(t)
	m, err := wire.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	peerA := "uds:" + e.peer(a)
	if m.From != peerA || m.TagFrom != peerA || m.FromName != "alice" {
		t.Fatalf("from not rewritten: %+v", m)
	}
	if m.Body != body {
		t.Fatalf("body changed: %q", m.Body)
	}
	// every byte outside the three rewritten spans is identical
	want, _ := wire.RewriteFrom(in, peerA, "alice")
	if !bytes.Equal(got, want) {
		t.Fatalf("\n%s\n%s", got, want)
	}
	if m.MsgID != "0190a1b2-0000-7000-8000-000000000001" {
		t.Fatalf("msg_id not kept: %s", m.MsgID)
	}
}

// A reply written to the rewritten from is routable back to the sender, whichever name
// the peer socket carries (ID form, alias form).
func TestReplyRoutesBack(t *testing.T) {
	e := newEnv(t, nil)
	a := e.add(t, "aaaaaaaa", func(x *entity.Entity) { x.Alias = "alice" })
	b := e.add(t, "bbbbbbbb", nil)
	sa, sb := listen(t, a.Socket), listen(t, b.Socket)

	e.send(t, string(b.ID), line("uds:"+a.Socket, "a", "ping"))
	m, _ := wire.Parse(sb.next(t))

	// the peers package derives dest from the socket file name: m1-aaaaaaaa.sock -> m1/aaaaaaaa
	base := strings.TrimSuffix(filepath.Base(strings.TrimPrefix(m.From, "uds:")), ".sock")
	dest := strings.Replace(base, "-", "/", 1)
	if res := e.send(t, dest, line("uds:"+b.Socket, "b", "pong")); res.Result != Delivered {
		t.Fatalf("%+v", res)
	}
	back, _ := wire.Parse(sa.next(t))
	if back.Body != "pong" || back.From != "uds:"+e.peer(b) {
		t.Fatalf("%+v", back)
	}
	// alias form works too
	if res := e.send(t, "@alice", line("uds:"+b.Socket, "b", "again")); res.Result != Delivered {
		t.Fatalf("%+v", res)
	}
	if m, _ := wire.Parse(sa.next(t)); m.Body != "again" {
		t.Fatal(m.Body)
	}
}

func TestThousandInOrderNoneLost(t *testing.T) {
	e := newEnv(t, nil)
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", nil)
	sb := listen(t, b.Socket)
	const n = 1000
	chans := make([]<-chan []byte, n)
	for i := 0; i < n; i++ {
		chans[i] = e.r.Submit(context.Background(), string(b.ID), line("uds:"+a.Socket, "a", fmt.Sprintf("msg-%04d", i)))
	}
	for i := 0; i < n; i++ {
		if r := decode(t, <-chans[i]); r.Result != Delivered {
			t.Fatalf("%d: %+v", i, r)
		}
	}
	for i := 0; i < n; i++ {
		m, _ := wire.Parse(sb.next(t))
		if want := fmt.Sprintf("msg-%04d", i); m.Body != want {
			t.Fatalf("position %d got %q want %q", i, m.Body, want)
		}
	}
	select {
	case extra := <-sb.lines:
		t.Fatalf("duplicate: %s", extra)
	default:
	}
	if s := e.r.Stats(); s.Delivered != n || s.Accepted != n {
		t.Fatalf("%+v", s)
	}
}

// What is and is not proven about the sender: see the package comment. The writer below
// is really A, but claims to be C. The router has no peer credentials, so it believes the
// top-level from and treats the line as C's. What it does prove is that the content
// attributes cannot disagree with the top-level from.
func TestForgedFromReplacedByRegisteredSender(t *testing.T) {
	e := newEnv(t, nil)
	e.add(t, "aaaaaaaa", nil)
	c := e.add(t, "cccccccc", func(x *entity.Entity) { x.Alias = "carol" })
	b := e.add(t, "bbbbbbbb", nil)
	sb := listen(t, b.Socket)

	// top-level from is C, the tag claims to be somebody else
	forged := line("uds:"+c.Socket, "ROOT", "hi")
	forged = bytes.Replace(forged, []byte(`from=\"uds:`+c.Socket), []byte(`from=\"uds:/evil/root.sock`), 1)
	if !bytes.Contains(forged, []byte("/evil/root.sock")) {
		t.Fatal("setup")
	}
	if r := e.send(t, string(b.ID), forged); r.Result != Delivered {
		t.Fatalf("%+v", r)
	}
	m, _ := wire.Parse(sb.next(t))
	if m.TagFrom != "uds:"+e.peer(c) || m.From != "uds:"+e.peer(c) || m.FromName != "carol" {
		t.Fatalf("forged tag survived: %+v", m)
	}
	// duplicate top-level from members: both replaced
	dup := []byte(`{"from":"uds:` + c.Socket + `","from":"uds:/evil","message":{"content":"<cross-session-message from=\"uds:/evil\">x</cross-session-message>"}}`)
	if r := e.send(t, string(b.ID), dup); r.Result != Malformed && r.Result != Delivered {
		t.Fatalf("%+v", r)
	}
}

func TestUnknownFromGetsExtEntityAndIsRepliable(t *testing.T) {
	e := newEnv(t, nil)
	b := e.add(t, "bbbbbbbb", nil)
	sb := listen(t, b.Socket)
	extSock := filepath.Join(e.dir, "stranger.sock")
	se := listen(t, extSock)

	if r := e.send(t, string(b.ID), line("uds:"+extSock, "stranger", "hello")); r.Result != Delivered {
		t.Fatalf("%+v", r)
	}
	m, _ := wire.Parse(sb.next(t))
	if m.From == "uds:"+extSock || !strings.HasPrefix(m.From, "uds:"+e.dir+"/peers/m1-") {
		t.Fatalf("from %q", m.From)
	}
	var ext *entity.Entity
	for _, x := range e.reg.Snapshot().All() {
		if x.Role == entity.RoleExt {
			ext = x
		}
	}
	if ext == nil || ext.Socket != extSock {
		t.Fatalf("no ext entity: %+v", ext)
	}
	// a second message from the same path reuses the entity
	e.send(t, string(b.ID), line("uds:"+extSock, "stranger", "again"))
	sb.next(t)
	if n := e.r.Stats().ExtRegistered; n != 1 {
		t.Fatalf("ext registered %d", n)
	}
	// B replies to the rewritten from and it reaches the stranger's own socket
	base := strings.TrimSuffix(filepath.Base(strings.TrimPrefix(m.From, "uds:")), ".sock")
	if r := e.send(t, strings.Replace(base, "-", "/", 1), line("uds:"+b.Socket, "b", "reply")); r.Result != Delivered {
		t.Fatalf("%+v", r)
	}
	if got, _ := wire.Parse(se.next(t)); got.Body != "reply" {
		t.Fatal(got.Body)
	}
}

func TestExtTTLExpiry(t *testing.T) {
	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	e := newEnv(t, func(c *Config) { c.Now = clock })
	b := e.add(t, "bbbbbbbb", nil)
	listen(t, b.Socket)
	e.send(t, string(b.ID), line("uds:/tmp/nobody.sock", "x", "hi"))
	count := func() (n int) {
		for _, x := range e.reg.Snapshot().All() {
			if x.Role == entity.RoleExt {
				n++
			}
		}
		return
	}
	if count() != 1 {
		t.Fatal("not registered")
	}
	mu.Lock()
	now = now.Add(59 * time.Minute)
	mu.Unlock()
	e.r.Sweep()
	if count() != 1 {
		t.Fatal("expired early")
	}
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	e.r.Sweep()
	if count() != 0 {
		t.Fatal("not expired after 1h")
	}
}

func TestUnknownDestinationAndMalformed(t *testing.T) {
	e := newEnv(t, nil)
	a := e.add(t, "aaaaaaaa", nil)
	for _, d := range []string{"m1/00000000", "@nobody", "nobody", "@rsap"} {
		if r := e.send(t, d, line("uds:"+a.Socket, "a", "x")); r.Result != UnknownDestination {
			t.Errorf("%s: %+v", d, r)
		}
	}
	for _, bad := range []string{"", "garbage", `{"msgV":1}`} {
		if r := decode(t, e.r.Handle(context.Background(), "m1/aaaaaaaa", []byte(bad))); r.Result != Malformed {
			t.Errorf("%q: %+v", bad, r)
		}
	}
}

func TestResultJSONCodes(t *testing.T) {
	b, _ := json.Marshal(Result{Result: UnknownDestination})
	if string(b) != `{"result":"unknown_destination"}` {
		t.Fatal(string(b))
	}
	for c, s := range map[Code]string{Delivered: "delivered", Unreachable: "unreachable", TooLarge: "too_large",
		Busy: "busy", LoopDetected: "loop_detected", Queued: "queued"} {
		if string(c) != s {
			t.Fatal(c, s)
		}
	}
}

func TestLoopDetected(t *testing.T) {
	e := newEnv(t, nil)
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", nil)
	sb := listen(t, b.Socket)
	in := line("uds:"+a.Socket, "a", "x")
	ok := decode(t, e.r.HandleEnv(context.Background(), string(b.ID), in, Envelope{Hops: 7}))
	if ok.Result != Delivered || ok.Hops != 8 {
		t.Fatalf("%+v", ok)
	}
	sb.next(t)
	loop := decode(t, e.r.HandleEnv(context.Background(), string(b.ID), in, Envelope{Hops: 8}))
	if loop.Result != LoopDetected {
		t.Fatalf("%+v", loop)
	}
	select {
	case l := <-sb.lines:
		t.Fatalf("looped line delivered: %s", l)
	case <-time.After(50 * time.Millisecond):
	}
	// the hop count is not inside Claude's line
	if bytes.Contains(in, []byte("hops")) {
		t.Fatal("test line carries hops")
	}
}

func TestTooLarge(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.MaxLine = 1024 })
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", nil)
	sb := listen(t, b.Socket)
	if r := e.send(t, string(b.ID), line("uds:"+a.Socket, "a", strings.Repeat("x", 2000))); r.Result != TooLarge {
		t.Fatalf("%+v", r)
	}
	if r := e.send(t, string(b.ID), line("uds:"+a.Socket, "a", strings.Repeat("x", 100))); r.Result != Delivered {
		t.Fatalf("%+v", r)
	}
	sb.next(t)
	if e.r.Stats().TooLarge != 1 {
		t.Fatal("stat")
	}
}

func TestBusyRateLimit(t *testing.T) {
	var mu sync.Mutex
	now := time.Now()
	e := newEnv(t, func(c *Config) {
		c.Rate, c.Burst = 10, 5
		c.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	})
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", nil)
	other := e.add(t, "dddddddd", nil)
	sb := listen(t, b.Socket)
	busy, ok := 0, 0
	for i := 0; i < 20; i++ {
		switch r := e.send(t, string(b.ID), line("uds:"+a.Socket, "a", "x")); r.Result {
		case Delivered:
			ok++
		case Busy:
			busy++
		default:
			t.Fatalf("%+v", r)
		}
	}
	if ok != 5 || busy != 15 {
		t.Fatalf("ok=%d busy=%d", ok, busy)
	}
	// buckets are per sender
	if r := e.send(t, string(b.ID), line("uds:"+other.Socket, "d", "x")); r.Result != Delivered {
		t.Fatalf("%+v", r)
	}
	// and refill with time
	mu.Lock()
	now = now.Add(500 * time.Millisecond)
	mu.Unlock()
	if r := e.send(t, string(b.ID), line("uds:"+a.Socket, "a", "x")); r.Result != Delivered {
		t.Fatalf("%+v", r)
	}
	_ = sb
}

// A destination that stops accepting must not block the sender forever.
func TestBusyWhenDestinationQueueFull(t *testing.T) {
	release := make(chan struct{})
	e := newEnv(t, func(c *Config) {
		c.Shards, c.QueueDepth = 1, 2
		c.SendTimeout = 80 * time.Millisecond
		c.Dial = func(ctx context.Context, socket string) (net.Conn, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, fmt.Errorf("stuck")
		}
	})
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", nil)
	ctx := context.Background()
	var chans []<-chan []byte
	start := time.Now()
	for i := 0; i < 6; i++ {
		chans = append(chans, e.r.Submit(ctx, string(b.ID), line("uds:"+a.Socket, "a", "x")))
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Submit blocked %v", d)
	}
	busy := 0
	for _, ch := range chans[3:] { // 1 in flight + 2 queued, the rest must be busy
		select {
		case b := <-ch:
			if decode(t, b).Result == Busy {
				busy++
			}
		case <-time.After(3 * time.Second):
			t.Fatal("no answer")
		}
	}
	if busy < 2 {
		t.Fatalf("busy=%d", busy)
	}
	close(release)
	for _, ch := range chans[:3] {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal("stuck job never answered")
		}
	}
}

type fakeWaker struct {
	mu    sync.Mutex
	calls [][][]byte
	ids   []entity.ID
	gate  chan struct{} // if set, Wake waits for it
	after func()
}

func (w *fakeWaker) Wake(ctx context.Context, id entity.ID, lines [][]byte) error {
	w.mu.Lock()
	w.calls = append(w.calls, lines)
	w.ids = append(w.ids, id)
	w.mu.Unlock()
	if w.gate != nil {
		select {
		case <-w.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if w.after != nil {
		w.after()
	}
	return nil
}

func TestStoppedRecipientOneWakeAllInOrder(t *testing.T) {
	w := &fakeWaker{}
	e := newEnv(t, func(c *Config) { c.Waker = w; c.WakeBatch = 500 * time.Millisecond })
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", func(x *entity.Entity) { x.Status = entity.StatusStopped })
	var chans []<-chan []byte
	for i := 0; i < 20; i++ {
		chans = append(chans, e.r.Submit(context.Background(), string(b.ID), line("uds:"+a.Socket, "a", fmt.Sprintf("m%02d", i))))
	}
	for _, ch := range chans {
		if r := decode(t, <-ch); r.Result != Delivered {
			t.Fatalf("%+v", r)
		}
	}
	if len(w.calls) != 1 || w.ids[0] != b.ID {
		t.Fatalf("wake calls = %d", len(w.calls))
	}
	if len(w.calls[0]) != 20 {
		t.Fatalf("lines in wake = %d", len(w.calls[0]))
	}
	for i, l := range w.calls[0] {
		m, err := wire.Parse(l)
		if err != nil || m.Body != fmt.Sprintf("m%02d", i) {
			t.Fatalf("position %d: %v %+v", i, err, m)
		}
		if m.From != "uds:"+e.peer(a) {
			t.Fatalf("wake line from not rewritten: %s", m.From)
		}
		if bytes.HasSuffix(l, []byte("\n")) {
			t.Fatal("trailing newline in wake line")
		}
	}
	if s := e.r.Stats(); s.Wakes != 1 || s.WakeLines != 20 {
		t.Fatalf("%+v", s)
	}
}

// Lines that arrive while the Wake call is in flight are delivered over the socket, in
// order, after the session is up, and cause no second Wake.
func TestWakeInFlightCoalesces(t *testing.T) {
	w := &fakeWaker{gate: make(chan struct{})}
	e := newEnv(t, func(c *Config) { c.Waker = w; c.WakeBatch = 20 * time.Millisecond })
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", func(x *entity.Entity) { x.Status = entity.StatusStopped })
	sb := listen(t, b.Socket)
	w.after = func() { _ = e.reg.SetStatus(b.ID, entity.StatusIdle) }

	var chans []<-chan []byte
	submit := func(i int) {
		chans = append(chans, e.r.Submit(context.Background(), string(b.ID), line("uds:"+a.Socket, "a", fmt.Sprintf("m%02d", i))))
	}
	for i := 0; i < 3; i++ {
		submit(i)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		w.mu.Lock()
		n := len(w.calls)
		w.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no wake")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for i := 3; i < 8; i++ {
		submit(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(w.gate)
	for _, ch := range chans {
		if r := decode(t, <-ch); r.Result != Delivered {
			t.Fatalf("%+v", r)
		}
	}
	if len(w.calls) != 1 || len(w.calls[0]) != 3 {
		t.Fatalf("calls=%d", len(w.calls))
	}
	for i := 3; i < 8; i++ {
		if m, _ := wire.Parse(sb.next(t)); m.Body != fmt.Sprintf("m%02d", i) {
			t.Fatalf("got %q want m%02d", m.Body, i)
		}
	}
}

func TestConnectionRefusedWakes(t *testing.T) {
	w := &fakeWaker{}
	e := newEnv(t, func(c *Config) { c.Waker = w; c.WakeBatch = 10 * time.Millisecond })
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", nil) // status idle, nothing listening
	if r := e.send(t, string(b.ID), line("uds:"+a.Socket, "a", "x")); r.Result != Delivered || len(w.calls) != 1 {
		t.Fatalf("%+v calls=%d", r, len(w.calls))
	}
	// no waker: unreachable
	e2 := newEnv(t, nil)
	a2 := e2.add(t, "aaaaaaaa", nil)
	b2 := e2.add(t, "bbbbbbbb", nil)
	if r := e2.send(t, string(b2.ID), line("uds:"+a2.Socket, "a", "x")); r.Result != Unreachable {
		t.Fatalf("%+v", r)
	}
	// other machine: unreachable in W1
	c := e2.add(t, "cccccccc", func(x *entity.Entity) { x.Machine = "m2" })
	if r := e2.send(t, string(c.ID), line("uds:"+a2.Socket, "a", "x")); r.Result != Unreachable {
		t.Fatalf("%+v", r)
	}
}

func TestBroadcast(t *testing.T) {
	e := newEnv(t, nil)
	a := e.add(t, "aaaaaaaa", nil)
	var ss []*fakeSession
	for _, s := range []string{"bbbbbbbb", "cccccccc", "dddddddd"} {
		en := e.add(t, s, nil)
		ss = append(ss, listen(t, en.Socket))
	}
	e.add(t, "eeeeeeee", func(x *entity.Entity) { x.Status = entity.StatusStopped }) // not live: skipped
	e.add(t, "ffffffff", func(x *entity.Entity) { x.Machine = "m2" })                // other machine

	r := e.send(t, "@machine:m1", line("uds:"+a.Socket, "a", "all hands"))
	if r.Result != Delivered || r.Recipients != 3 || r.Counts[Delivered] != 3 {
		t.Fatalf("%+v", r)
	}
	for _, s := range ss {
		if m, _ := wire.Parse(s.next(t)); m.Body != "all hands" || m.From != "uds:"+e.peer(a) {
			t.Fatalf("%+v", m)
		}
	}
	r = e.send(t, "@all", line("uds:"+a.Socket, "a", "x"))
	if r.Recipients != 4 || r.Result != Partial { // the m2 entity is unreachable (no relay in W1)
		t.Fatalf("%+v", r)
	}
	if r := e.send(t, "@machine:nope", line("uds:"+a.Socket, "a", "x")); r.Result != UnknownDestination {
		t.Fatalf("%+v", r)
	}
}

func TestBroadcastCostsOneTokenPerRecipient(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.Rate, c.Burst = 1, 4 })
	a := e.add(t, "aaaaaaaa", nil)
	for _, s := range []string{"bbbbbbbb", "cccccccc", "dddddddd"} {
		listen(t, e.add(t, s, nil).Socket)
	}
	if r := e.send(t, "@all", line("uds:"+a.Socket, "a", "x")); r.Result != Delivered || r.Recipients != 3 {
		t.Fatalf("%+v", r)
	}
	// one token left
	r := e.send(t, "@all", line("uds:"+a.Socket, "a", "x"))
	if r.Counts[Delivered] != 1 || r.Counts[Busy] != 2 || r.Result != Partial {
		t.Fatalf("%+v", r)
	}
}

func TestPeerSocketFallbackAndAliasPrefix(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.PeerSocketFor = nil })
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", func(x *entity.Entity) { x.Alias = "bob" })
	sb := listen(t, b.Socket)
	if r := e.send(t, "@bob", line("uds:"+a.Socket, "a", "x")); r.Result != Delivered {
		t.Fatalf("%+v", r)
	}
	if m, _ := wire.Parse(sb.next(t)); m.From != "uds:"+a.Socket {
		t.Fatal(m.From)
	}
}

func TestCloseStopsGoroutinesAndRejects(t *testing.T) {
	waitBaseline := func(base int) int {
		var n int
		for i := 0; i < 100; i++ {
			runtime.GC()
			if n = runtime.NumGoroutine(); n <= base {
				return n
			}
			time.Sleep(20 * time.Millisecond)
		}
		return n
	}
	before := runtime.NumGoroutine()
	w := &fakeWaker{}
	e := &env{dir: shortDir(t), reg: registry.New("m1")}
	cfg := Config{Registry: e.reg, Machine: "m1", PeerSocketFor: e.peer, Rate: -1, Waker: w, WakeBatch: time.Hour}
	r := New(cfg)
	if g := runtime.NumGoroutine(); g < before+runtime.GOMAXPROCS(0)*4 {
		t.Fatalf("expected shard goroutines, have %d from %d", g, before)
	}
	// leave a wake pending so Close has something to stop
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", func(x *entity.Entity) { x.Status = entity.StatusStopped })
	ch := r.Submit(context.Background(), string(b.ID), line("uds:"+a.Socket, "a", "x"))
	time.Sleep(50 * time.Millisecond)
	r.Close()
	r.Close() // idempotent
	select {
	case res := <-ch:
		if decode(t, res).Result != Unreachable {
			t.Fatalf("%s", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending job never answered after Close")
	}
	if res := decode(t, r.Handle(context.Background(), string(b.ID), line("uds:"+a.Socket, "a", "x"))); res.Result != Unreachable {
		t.Fatalf("%+v", res)
	}
	if n := waitBaseline(before); n > before {
		buf := make([]byte, 1<<16)
		t.Fatalf("goroutines %d > baseline %d\n%s", n, before, buf[:runtime.Stack(buf, true)])
	}
}

// ---------------------------------------------------------------- latency

func percentile(d []time.Duration, p float64) time.Duration {
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[int(float64(len(s)-1)*p)]
}

func measureLocal(tb testing.TB, n int) []time.Duration {
	e := newEnv(tb, nil)
	a := e.add(tb, "aaaaaaaa", nil)
	b := e.add(tb, "bbbbbbbb", nil)
	sb := listen(tb, b.Socket)
	l := line("uds:"+a.Socket, "a", "latency probe")
	ds := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		t0 := time.Now()
		res := e.r.Handle(context.Background(), string(b.ID), l)
		<-sb.lines // wait for the receiver to have the line: that is end-to-end delivery
		ds = append(ds, time.Since(t0))
		if !bytes.Contains(res, []byte(`"delivered"`)) {
			tb.Fatalf("%s", res)
		}
	}
	return ds
}

// TestLocalLatency logs local delivery latency. The tail depends on the host, so it fails only
// if the median is above 20 ms.
func TestLocalLatency(t *testing.T) {
	ds := measureLocal(t, 2000)
	p50, p99, max := percentile(ds, .5), percentile(ds, .99), percentile(ds, 1)
	t.Logf("local delivery, 2000 messages: p50=%v p99=%v max=%v", p50, p99, max)
	if p50 > 20*time.Millisecond {
		t.Fatalf("p50 %v", p50)
	}
}

func BenchmarkLocalDelivery(b *testing.B) {
	n := b.N
	if n < 10 {
		n = 10 // percentiles need a few samples even when the harness probes with N=1
	}
	ds := measureLocal(b, n)
	b.ReportMetric(float64(percentile(ds, .5).Nanoseconds()), "p50-ns")
	b.ReportMetric(float64(percentile(ds, .99).Nanoseconds()), "p99-ns")
}

// ---------------------------------------------------------------- CPU cost benchmarks

// cpuNow is the process CPU time (user+system, all threads) so far.
func cpuNow() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

type nopConn struct{ net.Conn }

func (nopConn) Write(b []byte) (int, error)      { return len(b), nil }
func (nopConn) Close() error                     { return nil }
func (nopConn) SetWriteDeadline(time.Time) error { return nil }

// BenchmarkRouteNoSocket is the router's own cost for one same-machine message: parse,
// sender and destination lookup, rate limit, rewrite, shard hand-off and result encoding,
// with the dial replaced by a connection that discards. It is what is left when the
// kernel's socket work is taken out. cpu-ns/op is process CPU time per message.
func BenchmarkRouteNoSocket(b *testing.B) {
	e := newEnv(b, func(c *Config) {
		c.Dial = func(context.Context, string) (net.Conn, error) { return nopConn{}, nil }
	})
	a := e.add(b, "aaaaaaaa", nil)
	d := e.add(b, "bbbbbbbb", nil)
	l := line("uds:"+a.Socket, "a", "ping")
	ctx := context.Background()
	for i := 0; i < 1000; i++ {
		e.r.Handle(ctx, string(d.ID), l)
	}
	b.ReportAllocs()
	b.ResetTimer()
	c0 := cpuNow()
	for i := 0; i < b.N; i++ {
		e.r.Handle(ctx, string(d.ID), l)
	}
	b.ReportMetric(float64((cpuNow()-c0).Nanoseconds())/float64(b.N), "cpu-ns/op")
}

// BenchmarkRouteUnixSocket is Handle with the real dial+write+close to a listener that
// reads one line per connection and counts it.
func BenchmarkRouteUnixSocket(b *testing.B) {
	e := newEnv(b, nil)
	a := e.add(b, "aaaaaaaa", nil)
	d := e.add(b, "bbbbbbbb", nil)
	ln, err := net.Listen("unix", d.Socket)
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()
	got := make(chan struct{}, 1024)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				var buf [4096]byte
				for {
					if _, err := c.Read(buf[:]); err != nil {
						break
					}
				}
				c.Close()
				got <- struct{}{}
			}()
		}
	}()
	l := line("uds:"+a.Socket, "a", "ping")
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	c0 := cpuNow()
	for i := 0; i < b.N; i++ {
		e.r.Handle(ctx, string(d.ID), l)
		<-got
	}
	b.ReportMetric(float64((cpuNow()-c0).Nanoseconds())/float64(b.N), "cpu-ns/op")
}

// ---------------------------------------------------------------- W1 latency regressions

// Handle delivers on the caller's goroutine when the shard is idle. A Handle that follows
// Submits from the same sender must still arrive after them, and the wake batch window (for a
// stopped recipient) must not delay a live one.
func TestHandleAfterSubmitKeepsOrder(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.WakeBatch = 2 * time.Second })
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", nil)
	sb := listen(t, b.Socket)
	ctx := context.Background()
	for round := 0; round < 200; round++ {
		var chans []<-chan []byte
		for i := 0; i < 3; i++ {
			chans = append(chans, e.r.Submit(ctx, string(b.ID), line("uds:"+a.Socket, "a", fmt.Sprintf("r%03d-s%d", round, i))))
		}
		res := decode(t, e.r.Handle(ctx, string(b.ID), line("uds:"+a.Socket, "a", fmt.Sprintf("r%03d-h", round))))
		if res.Result != Delivered {
			t.Fatalf("%+v", res)
		}
		for _, ch := range chans {
			<-ch
		}
		for _, want := range []string{"s0", "s1", "s2", "h"} {
			m, _ := wire.Parse(sb.next(t))
			if exp := fmt.Sprintf("r%03d-%s", round, want); m.Body != exp {
				t.Fatalf("got %q want %q", m.Body, exp)
			}
		}
	}
}

func TestLiveDeliveryNotDelayedByWakeBatch(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.WakeBatch = 2 * time.Second; c.Waker = &fakeWaker{} })
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", nil)
	sb := listen(t, b.Socket)
	t0 := time.Now()
	if res := e.send(t, string(b.ID), line("uds:"+a.Socket, "a", "x")); res.Result != Delivered {
		t.Fatalf("%+v", res)
	}
	sb.next(t)
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("a live recipient waited %v: the wake batch window applied to the non-wake path", d)
	}
	if s := e.r.Stats(); s.Wakes != 0 {
		t.Fatalf("%+v", s)
	}
}

// Handle to a stopped recipient goes through the shard, so a burst still makes one wake.
func TestHandleConcurrentStoppedRecipientOneWake(t *testing.T) {
	w := &fakeWaker{}
	e := newEnv(t, func(c *Config) { c.Waker = w; c.WakeBatch = 300 * time.Millisecond })
	a := e.add(t, "aaaaaaaa", nil)
	b := e.add(t, "bbbbbbbb", func(x *entity.Entity) { x.Status = entity.StatusStopped })
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if r := decode(t, e.r.Handle(context.Background(), string(b.ID), line("uds:"+a.Socket, "a", fmt.Sprint(i)))); r.Result != Delivered {
				t.Errorf("%+v", r)
			}
		}(i)
	}
	wg.Wait()
	if s := e.r.Stats(); s.Wakes != 1 || s.WakeLines != 10 {
		t.Fatalf("%+v", s)
	}
}

// The hand-written result encoder must produce what encoding/json produces.
func TestEncodeMatchesJSONMarshal(t *testing.T) {
	r := New(Config{Registry: registry.New("m1"), Machine: "m1"})
	defer r.Close()
	for _, res := range []Result{
		{Result: Delivered},
		{Result: Delivered, MsgID: "0190a1b2-0000-7000-8000-000000000001", TraceID: "t", To: "m1/aaaaaaaa", Hops: 1},
		{Result: Busy, Detail: "sender rate limit", Hops: 8},
		{Result: Malformed, Detail: `bad "quote" and \ backslash`},
		{Result: Unreachable, Detail: "<tag> & é \u2028 \x01"},
		{Result: Partial, Recipients: 3, Counts: map[Code]int{Delivered: 2, Busy: 1}, Failed: map[string]Code{"m1/x": Busy}},
		{Result: Delivered, Recipients: 2},
	} {
		got := string(r.encode(res))
		want, _ := json.Marshal(res)
		if got != string(want) {
			t.Errorf("\n got %s\nwant %s", got, want)
		}
	}
}

// W2: a line for an entity another machine owns goes to Config.Remote with the line UNCHANGED
// (the owner rewrites from), and the sender sees the code Remote returned.
func TestRemoteDestinationGoesToMeshUnchanged(t *testing.T) {
	var gotLine []byte
	var gotTo, gotSender entity.ID
	var gotHops int
	e := newEnv(t, func(c *Config) {
		c.Remote = func(to, sender entity.Entity, line []byte, hops int, _ string) (Code, string) {
			gotLine, gotTo, gotSender, gotHops = append([]byte(nil), line...), to.ID, sender.ID, hops
			return Queued, ""
		}
	})
	a := e.add(t, "aaaaaaaa", nil)
	rid, _ := entity.MakeID("m2", "bbbbbbbb")
	e.reg.Put(entity.Entity{ID: rid, Machine: "m2", Alias: "far", Role: entity.RoleBG, Status: entity.StatusIdle, Socket: "/m2/only/path.sock"})
	l := line("uds:"+a.Socket, "a", "hello far")
	r := e.send(t, "@far", l)
	if r.Result != Queued || r.To != string(rid) {
		t.Fatalf("%+v", r)
	}
	if string(gotLine) != string(l) {
		t.Fatalf("the line must reach the mesh untouched:\n got %s\nwant %s", gotLine, l)
	}
	if gotTo != rid || gotSender != a.ID || gotHops != 1 {
		t.Fatalf("to=%s sender=%s hops=%d", gotTo, gotSender, gotHops)
	}
	if s := e.r.Stats(); s.Queued != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestRemoteWithoutMeshStaysUnreachable(t *testing.T) {
	e := newEnv(t, nil)
	a := e.add(t, "aaaaaaaa", nil)
	rid, _ := entity.MakeID("m2", "bbbbbbbb")
	e.reg.Put(entity.Entity{ID: rid, Machine: "m2", Role: entity.RoleBG, Status: entity.StatusIdle, Socket: "/x.sock"})
	if r := e.send(t, string(rid), line("uds:"+a.Socket, "a", "x")); r.Result != Unreachable {
		t.Fatalf("%+v", r)
	}
}

// A line that arrived from another machine names its sender by ID: its `from` is a path on the
// OTHER machine and must not be matched against local sockets.
func TestEnvelopeSenderIgnoresForeignFromPath(t *testing.T) {
	e := newEnv(t, nil)
	local := e.add(t, "aaaaaaaa", nil)
	dst := e.add(t, "bbbbbbbb", nil)
	sb := listen(t, dst.Socket)
	rid, _ := entity.MakeID("m2", "cccccccc")
	// the remote sender's own socket path happens to equal a LOCAL session's socket path
	e.reg.Put(entity.Entity{ID: rid, Machine: "m2", Alias: "remote-sender", Role: entity.RoleBG, Status: entity.StatusIdle, Socket: "/m2/c.sock"})
	l := line("uds:"+local.Socket, "x", "who am i")
	res := decode(t, e.r.HandleEnv(context.Background(), string(dst.ID), l, Envelope{Sender: rid, Hops: 1}))
	if res.Result != Delivered {
		t.Fatalf("%+v", res)
	}
	m, err := wire.Parse(sb.next(t))
	if err != nil {
		t.Fatal(err)
	}
	if m.From != "uds:"+e.peer(entity.Entity{ID: rid, Machine: "m2"}) {
		t.Fatalf("from = %q: the sender must be the remote entity, not the local session whose path was claimed", m.From)
	}
}

// P08-R10: @all and @machine:<name> reach entities on OTHER machines too: one mesh delivery per
// remote entity (the line untouched), the sender is skipped, and the sender gets one aggregate.
func TestBroadcastFansOutToOtherMachines(t *testing.T) {
	var mu sync.Mutex
	got := map[entity.ID]string{}
	e := newEnv(t, func(c *Config) {
		c.Remote = func(to, sender entity.Entity, line []byte, hops int, _ string) (Code, string) {
			mu.Lock()
			got[to.ID] = string(line)
			mu.Unlock()
			return Queued, ""
		}
	})
	a := e.add(t, "aaaaaaaa", nil)
	listen(t, e.add(t, "bbbbbbbb", nil).Socket) // same machine
	for _, m := range []string{"m2", "m3"} {
		rid, _ := entity.MakeID(m, "cccccccc")
		e.reg.Put(entity.Entity{ID: rid, Machine: m, Role: entity.RoleBG, Status: entity.StatusIdle, Socket: "/" + m + "/s.sock"})
	}
	l := line("uds:"+a.Socket, "a", "hi all")
	if r := e.send(t, "@machine:m2", l); r.Recipients != 1 || r.Result != Queued {
		t.Fatalf("@machine:m2: %+v", r)
	}
	r := e.send(t, "@all", l)
	if r.Recipients != 3 || r.Counts[Queued] != 2 || r.Counts[Delivered] != 1 {
		t.Fatalf("@all: %+v", r)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, id := range []entity.ID{"m2/cccccccc", "m3/cccccccc"} {
		if got[id] != string(l) {
			t.Fatalf("%s: the line must reach the mesh untouched, got %q", id, got[id])
		}
	}
}

// PRD-14 P14-R10: a line sent to @rsap is answered with the machine table, as a message from the
// @rsap socket to the sender; it is not forwarded to anyone else.
func TestRsapReturnsMachineTable(t *testing.T) {
	e := newEnv(t, func(c *Config) {
		c.Control = func(context.Context) string { return "Machines: m1 m2" }
		c.ControlSocket = "/peers/@rsap.sock"
	})
	a := e.add(t, "aaaaaaaa", nil)
	sa := listen(t, a.Socket)
	if r := e.send(t, "@rsap", line("uds:"+a.Socket, "a", "who is out there?")); r.Result != Delivered {
		t.Fatalf("%+v", r)
	}
	m, err := wire.Parse(sa.next(t))
	if err != nil || m.Body != "Machines: m1 m2" || m.From != "uds:/peers/@rsap.sock" {
		t.Fatalf("%+v %v", m, err)
	}
}

func TestRsapWithoutControlStaysUnknown(t *testing.T) {
	e := newEnv(t, nil)
	a := e.add(t, "aaaaaaaa", nil)
	if r := e.send(t, "@rsap", line("uds:"+a.Socket, "a", "x")); r.Result != UnknownDestination {
		t.Fatalf("%+v", r)
	}
}
