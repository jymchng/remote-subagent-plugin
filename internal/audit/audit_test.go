package audit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRecordWritesOneJSONLine0600(t *testing.T) {
	dir := t.TempDir()
	l := Open(filepath.Join(dir, FileName))
	l.SetMachine("alpha")
	if err := l.Record(Event{Op: OpSpawn, ActorMachine: "beta", ActorEntity: "beta/0123abcd", Target: "alpha/89abcdef", Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(l.Path())
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %04o, want 0600", st.Mode().Perm())
	}
	evs, err := ReadAll(l.Path())
	if err != nil || len(evs) != 1 {
		t.Fatalf("ReadAll = %v, %v", evs, err)
	}
	e := evs[0]
	if e.Op != OpSpawn || e.Result != ResultOK || e.Machine != "alpha" || e.ActorMachine != "beta" || e.ActorEntity != "beta/0123abcd" || e.Time.IsZero() {
		t.Fatalf("record %+v", e)
	}
}

func TestRecordTightensLooseFileAndRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, FileName)
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	l := Open(p)
	if err := l.Record(Event{Op: OpStop}); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("loose file not tightened: %04o", st.Mode().Perm())
	}

	dir2 := t.TempDir()
	victim := filepath.Join(dir2, "victim")
	if err := os.WriteFile(victim, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir2, FileName)
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	if err := Open(link).Record(Event{Op: OpStop}); err == nil {
		t.Fatal("Record followed a symlink")
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep\n" {
		t.Fatalf("symlink target written: %q", b)
	}
}

func TestDetailNeverCarriesMoreThanALine(t *testing.T) {
	dir := t.TempDir()
	l := Open(filepath.Join(dir, FileName))
	long := strings.Repeat("é", 300) + "\nsecond line"
	if err := l.Record(Event{Op: OpSpawn, Detail: long, Code: "x\ny"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(l.Path())
	if strings.Count(string(b), "\n") != 1 {
		t.Fatalf("record is not one line: %q", b)
	}
	evs, _ := ReadAll(l.Path())
	if n := len(evs[0].Detail); n > MaxDetail+3 {
		t.Fatalf("detail is %d bytes", n)
	}
	if strings.Contains(evs[0].Detail, "second line") || strings.ContainsRune(evs[0].Code, '\n') {
		t.Fatalf("detail not cut: %q / %q", evs[0].Detail, evs[0].Code)
	}
}

func TestRotateDailyAndPrune90Days(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, FileName)
	l := Open(p)
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	l.SetClock(func() time.Time { return now })

	// an archive older than 90 days and one younger
	old := filepath.Join(dir, "audit-20251120.log")
	young := filepath.Join(dir, "audit-20260115.log")
	stranger := filepath.Join(dir, "audit-notes.log")
	for _, f := range []string{old, young, stranger} {
		if err := os.WriteFile(f, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Record(Event{Op: OpRevoke, Target: "gamma"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("archive older than 90 days kept: %v", err)
	}
	for _, f := range []string{young, stranger} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("%s removed: %v", f, err)
		}
	}
	// the active file was last written yesterday: the next record rotates it
	yesterday := now.Add(-24 * time.Hour)
	if err := os.Chtimes(p, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
	if err := l.Record(Event{Op: OpUnrevoke, Target: "gamma"}); err != nil {
		t.Fatal(err)
	}
	arch := filepath.Join(dir, "audit-20260228.log")
	evs, err := ReadAll(arch)
	if err != nil || len(evs) != 1 || evs[0].Op != OpRevoke {
		t.Fatalf("archive %s = %v, %v", arch, evs, err)
	}
	evs, _ = ReadAll(p)
	if len(evs) != 1 || evs[0].Op != OpUnrevoke {
		t.Fatalf("active file = %v", evs)
	}
	// 91 days on, Prune removes yesterday's archive and keeps the active file
	now = now.Add(91 * 24 * time.Hour)
	l.Prune()
	if _, err := os.Stat(arch); !os.IsNotExist(err) {
		t.Fatalf("archive not pruned after 91 days: %v", err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("active file removed: %v", err)
	}
}

func TestArchiveNameNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	l := Open(filepath.Join(dir, FileName))
	if err := os.WriteFile(filepath.Join(dir, "audit-20260101.log"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := filepath.Base(l.archiveName("20260101")); got != "audit-20260101.1.log" {
		t.Fatalf("archiveName = %s", got)
	}
	if _, ok := archiveDay("audit-20260101.1.log"); !ok {
		t.Fatal("numbered archive not recognised")
	}
	for _, bad := range []string{"audit-2026.log", "audit-20260101.x.log", "audit-20260101", "other-20260101.log", "audit-20260101..log"} {
		if _, ok := archiveDay(bad); ok {
			t.Fatalf("archiveDay accepted %q", bad)
		}
	}
}

func TestConcurrentRecordsStayWholeLines(t *testing.T) {
	dir := t.TempDir()
	l1 := Open(filepath.Join(dir, FileName)) // two Logs on one file: two processes
	l2 := Open(filepath.Join(dir, FileName))
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		l := l1
		if i%2 == 1 {
			l = l2
		}
		go func() {
			defer wg.Done()
			_ = l.Record(Event{Op: OpAliasGrant, Alias: strings.Repeat("a", 30), Detail: strings.Repeat("d", 150)})
		}()
	}
	wg.Wait()
	evs, err := ReadAll(filepath.Join(dir, FileName))
	if err != nil || len(evs) != 200 {
		t.Fatalf("got %d whole records, want 200 (%v)", len(evs), err)
	}
}

func TestNilLogAndForAreSafe(t *testing.T) {
	var l *Log
	if err := l.Record(Event{Op: OpSpawn}); err != nil {
		t.Fatal(err)
	}
	l.Prune()
	l.SetMachine("x")
	if For("") != nil {
		t.Fatal("For(\"\") should discard")
	}
	d := t.TempDir()
	if For(d) != For(d+"/") {
		t.Fatal("For does not share one Log per directory")
	}
	if err := Open(filepath.Join(d, FileName)).Record(Event{}); err == nil {
		t.Fatal("an event without op was recorded")
	}
}

func TestActorContext(t *testing.T) {
	if _, ok := ActorFrom(context.Background()); ok {
		t.Fatal("actor from an empty context")
	}
	ctx := WithActor(context.Background(), Actor{Machine: "beta", Entity: "beta/0123abcd"})
	a, ok := ActorFrom(ctx)
	if !ok || a.Machine != "beta" || a.Entity != "beta/0123abcd" {
		t.Fatalf("ActorFrom = %+v, %v", a, ok)
	}
}
