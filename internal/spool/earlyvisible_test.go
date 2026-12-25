package spool

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// gateFS is the strict in-memory filesystem whose log fsyncs can be held back, or made to fail.
type gateFS struct {
	vfs.FS
	mem  *vfs.MemFS
	mu   sync.Mutex
	hold chan struct{} // fsyncs wait until it is closed
	err  error
	held chan struct{} // one value for every fsync that waits
}

type gateFile struct {
	vfs.File
	fs *gateFS
}

func withGateFS(t *testing.T) *gateFS {
	mem := withStrictFS(t)
	g := &gateFS{FS: mem, mem: mem, held: make(chan struct{}, 1000)}
	testFS = g
	return g
}

func (g *gateFS) wrap(name string, f vfs.File, err error) (vfs.File, error) {
	if err != nil || !strings.HasSuffix(name, ".log") {
		return f, err
	}
	return &gateFile{f, g}, nil
}

func (g *gateFS) Create(name string) (vfs.File, error) {
	f, err := g.FS.Create(name)
	return g.wrap(name, f, err)
}

func (g *gateFS) ReuseForWrite(old, name string) (vfs.File, error) {
	f, err := g.FS.ReuseForWrite(old, name)
	return g.wrap(name, f, err)
}

func (f *gateFile) wait() error {
	f.fs.mu.Lock()
	hold, err := f.fs.hold, f.fs.err
	f.fs.mu.Unlock()
	if hold != nil {
		f.fs.held <- struct{}{}
		<-hold
	}
	return err
}

func (f *gateFile) Sync() error {
	if err := f.wait(); err != nil {
		return err
	}
	return f.File.Sync()
}

func (f *gateFile) SyncData() error {
	if err := f.wait(); err != nil {
		return err
	}
	return f.File.SyncData()
}

// block holds back every fsync from now on; the function it returns lets them go.
func (g *gateFS) block() (release func()) {
	ch := make(chan struct{})
	g.mu.Lock()
	g.hold = ch
	g.mu.Unlock()
	return sync.OnceFunc(func() {
		g.mu.Lock()
		g.hold = nil
		g.mu.Unlock()
		close(ch)
	})
}

func notYet[T any](t *testing.T, what string, ch <-chan T) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("%s before the fsync was done: %v", what, v)
	case <-time.After(100 * time.Millisecond):
	}
}

func recv[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: nothing for 10 s", what)
		panic("unreachable")
	}
}

// A message can be delivered while its append is still being synced, but the sender is not answered
// until it is on disk, not even when the message has been delivered and acknowledged by then. The
// same goes for a sender that repeats the message ID meanwhile.
func TestAppendAnswersOnlyWhenDurable(t *testing.T) {
	g := withGateFS(t)
	s := open(t, "/spool", opts())
	defer s.Close()
	visible := make(chan entity.ID, 10)
	s.OnAppend(func(d entity.ID) { visible <- d })
	release := g.block()
	defer release()
	first, again := make(chan error, 1), make(chan error, 1)
	go func() { _, err := s.Append(msg("m1", fA, dA)); first <- err }()
	if d := recv(t, "OnAppend", visible); d != dA {
		t.Fatal(d)
	}
	p := s.Pending(dA, 0)
	if len(p) != 1 || p[0].MsgID != "m1" {
		t.Fatalf("pending while syncing: %v", p)
	}
	go func() { _, err := s.Append(msg("m1", fA, dA)); again <- err }()
	notYet(t, "a repeated Append was answered", again)
	if err := s.AckMany([]AckRef{p[0].Ref()}); err != nil { // delivered: it leaves the spool
		t.Fatal(err)
	}
	notYet(t, "Append was answered", first)
	durable := make(chan bool, 1)
	go func() { s.WaitDurable(p); durable <- true }()
	notYet(t, "WaitDurable returned", durable)
	release()
	if err := recv(t, "first Append", first); err != nil {
		t.Fatal(err)
	}
	if err := recv(t, "repeated Append", again); err != nil {
		t.Fatal(err)
	}
	recv(t, "WaitDurable", durable)
}

// The origin loses power after a message went out and before it was on disk. Its sender was told nothing.
// What was accepted before is still there and in order, the message is forgotten, and the ones
// accepted after the restart come after the survivors.
func TestPowerCutBeforeTheFsyncForgetsOnlyTheUnanswered(t *testing.T) {
	g := withGateFS(t)
	s := open(t, "/spool", opts())
	for _, id := range []string{"m1", "m2"} {
		if _, err := s.Append(msg(id, fA, dA)); err != nil {
			t.Fatal(err)
		}
	}
	visible := make(chan entity.ID, 10)
	s.OnAppend(func(d entity.ID) { visible <- d })
	release := g.block()
	defer release()
	answered := make(chan error, 1)
	go func() { _, err := s.Append(msg("m3", fA, dA)); answered <- err }()
	recv(t, "OnAppend", visible)
	if n := len(s.Pending(dA, 0)); n != 3 {
		t.Fatalf("%d pending", n)
	}
	recv(t, "fsync", g.held)
	notYet(t, "Append was answered", answered)
	g.mem.SetIgnoreSyncs(true) // the power is gone: what was not synced never will be
	release()
	_ = s.Close()
	g.mem.ResetToSyncedState()
	g.mem.SetIgnoreSyncs(false)
	s = open(t, "/spool", opts())
	defer s.Close()
	if _, err := s.Append(msg("m4", fA, dA)); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range s.Pending(dA, 0) {
		got = append(got, m.MsgID)
	}
	if join(got) != "m1 m2 m4" {
		t.Fatalf("after the cut: %q", join(got))
	}
}

// A refused message is refused before anyone can see it: nothing goes out for a sender that is told
// queue_full.
func TestRefusedAppendIsNeverVisible(t *testing.T) {
	withGateFS(t)
	o := opts()
	o.MaxPerDest = 1
	free := uint64(1 << 40)
	o.FreeDisk = func(string) (uint64, error) { return free, nil }
	s := open(t, "/spool", o)
	defer s.Close()
	if _, err := s.Append(msg("m1", fA, dA)); err != nil {
		t.Fatal(err)
	}
	s.OnAppend(func(d entity.ID) { t.Errorf("a refused message for %s was announced", d) })
	if _, err := s.Append(msg("m2", fA, dA)); !errors.Is(err, ErrQueueFull) {
		t.Fatal(err)
	}
	free = 0
	if _, err := s.Append(msg("b1", fA, dB)); !errors.Is(err, ErrDiskLow) {
		t.Fatal(err)
	}
	if n := s.Stats().TotalDepth; n != 1 {
		t.Fatalf("%d pending", n)
	}
}

// When the fsync itself fails the message may be out already. The daemon stops, as it does for any
// failed commit, and the sender is told neither "queued" nor "refused": both could be false.
func TestFailedFsyncEndsTheDaemonWithoutAnAnswer(t *testing.T) {
	g := withGateFS(t)
	died := make(chan string, 10)
	old := fatalf
	never := make(chan struct{})
	fatalf = func(f string, a ...interface{}) { died <- fmt.Sprintf(f, a...); <-never } // the process is gone
	defer func() { fatalf = old }()
	s := open(t, "/spool", opts())
	g.mu.Lock()
	g.err = errors.New("i/o error")
	g.mu.Unlock()
	answered := make(chan error, 1)
	go func() { _, err := s.Append(msg("m1", fA, dA)); answered <- err }()
	if why := recv(t, "the daemon's end", died); !strings.Contains(why, "i/o error") {
		t.Fatal(why)
	}
	notYet(t, "Append was answered", answered)
	close(never) // let the test's goroutines end
	<-answered
	_ = s.Close()
}

// The origin forgets a message answered "delivered before", so that answer waits until the record
// behind it is on disk. And the record of a delivery is the only thing written: asking leaves nothing that
// could make an undelivered message look delivered.
func TestDuplicateAnswerWaitsForItsRecord(t *testing.T) {
	g := withGateFS(t)
	d := openDedup(t, "/dedup", DedupOptions{})
	defer d.Close()
	if was, err := d.Delivered("a", []string{"m1", "m2"}); err != nil || was[0] || was[1] {
		t.Fatal(was, err)
	}
	release := g.block()
	defer release()
	done, dup := make(chan error, 1), make(chan []bool, 1)
	go func() { done <- d.DoneMany("a", []string{"m1"}) }()
	recv(t, "fsync", g.held)
	// Another message is not held up by that fsync, whatever stripe it falls in.
	for i := 0; i < 200; i++ {
		if was, err := d.Delivered("a", []string{fmt.Sprint("other", i)}); err != nil || was[0] {
			t.Fatal(was, err)
		}
	}
	go func() { was, _ := d.Delivered("a", []string{"m1"}); dup <- was }()
	notYet(t, "a duplicate was answered", dup)
	notYet(t, "DoneMany returned", done)
	release()
	if was := recv(t, "duplicate", dup); !was[0] {
		t.Fatal("a delivered message was not recognised")
	}
	if err := recv(t, "DoneMany", done); err != nil {
		t.Fatal(err)
	}
}

// Power cut on the owner between the write to the session and the record: the message is delivered
// again. It is never taken for delivered.
func TestPowerCutBeforeTheRecordRedelivers(t *testing.T) {
	g := withGateFS(t)
	d := openDedup(t, "/dedup", DedupOptions{})
	if err := d.DoneMany("a", []string{"before"}); err != nil {
		t.Fatal(err)
	}
	if was, _ := d.Delivered("a", []string{"m1"}); was[0] {
		t.Fatal("new message taken for delivered")
	}
	cut(g.mem, d.Close) // m1 is on its session's socket, DoneMany was not reached
	d = openDedup(t, "/dedup", DedupOptions{})
	defer d.Close()
	was, err := d.Delivered("a", []string{"m1", "before"})
	if err != nil || was[0] || !was[1] {
		t.Fatalf("after the cut: %v %v, want m1 again and the recorded one not", was, err)
	}
}
