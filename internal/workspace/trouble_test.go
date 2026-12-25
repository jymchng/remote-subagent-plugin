package workspace

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReposThatCannotBeSent(t *testing.T) {
	d := isolate(t)
	ctx := context.Background()
	if err := HaveGit(); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(d, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, empty, "init", "-q")
	if _, err := Take(ctx, empty, SnapshotOptions{}); code(err) != CodeNoRepo || !strings.Contains(err.Error(), "no commit yet") {
		t.Errorf("a repository without a commit: %v", err)
	}
	src := newRepo(t, filepath.Join(d, "app"))
	write(t, src, map[string]string{"a.txt": "two\n"})
	git(t, src, "commit", "-q", "-am", "two")
	git(t, d, "clone", "-q", "--depth", "1", "file://"+src, "shallow")
	if _, err := Take(ctx, filepath.Join(d, "shallow"), SnapshotOptions{}); code(err) != CodeNoRepo || !strings.Contains(err.Error(), "--unshallow") {
		t.Errorf("a shallow clone: %v", err)
	}
	if _, _, err := FetchHave(ctx, d); code(err) != CodeNoRepo {
		t.Errorf("commits of no repository: %v", err)
	}
	// many committed files that must not leave: the message names some and counts the rest
	secrets := map[string]string{}
	for _, n := range []string{"1", "2", "3", "4", "5", "6", "7"} {
		secrets[n+".pem"] = "k"
	}
	write(t, src, secrets)
	git(t, src, "add", "-A")
	git(t, src, "commit", "-q", "-m", "keys")
	if _, err := Take(ctx, src, SnapshotOptions{Exclude: Excluder{"*.pem"}}); code(err) != CodeExcluded || !strings.Contains(err.Error(), "5.pem and 2 more") {
		t.Errorf("seven committed keys: %v", err)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Take(gone, src, SnapshotOptions{}); err == nil {
		t.Error("a snapshot after the caller went away")
	}
	if !(Excluder{"k/*.key"}).Match("k/a.key") || (Excluder{"k/*.key"}).Match("x/a.key") {
		t.Error("a pattern with a directory matches the whole path only")
	}
	t.Setenv("PATH", d)
	if err := HaveGit(); code(err) != CodeGitMissing {
		t.Errorf("without git: %v", err)
	}
	if _, err := Take(ctx, src, SnapshotOptions{}); code(err) != CodeGitMissing {
		t.Errorf("a snapshot without git: %v", err)
	}
	if _, _, err := FetchHave(ctx, src); code(err) != CodeGitMissing {
		t.Errorf("commits without git: %v", err)
	}
	if _, err := (&Cache{Dir: d}).Unpack(ctx, "p", d, Handoff{}); code(err) != CodeGitMissing {
		t.Errorf("unpack without git: %v", err)
	}
}

func TestUnpackAndImportRefuseADifferentPack(t *testing.T) {
	d := isolate(t)
	ctx := context.Background()
	src := newRepo(t, filepath.Join(d, "app"))
	first := git(t, src, "rev-parse", "HEAD")
	write(t, src, map[string]string{"a.txt": "two\n"})
	git(t, src, "commit", "-q", "-am", "two")
	write(t, src, map[string]string{"a.txt": "three\n"})
	s, err := Take(ctx, src, SnapshotOptions{Message: "x"})
	if err != nil || !s.Dirty() {
		t.Fatalf("dirty %v: %v", s.Dirty(), err)
	}
	pack := filepath.Join(d, "p")
	ref, _, err := s.Pack(ctx, pack, nil, big)
	if err != nil {
		t.Fatal(err)
	}
	c, w := &Cache{Dir: filepath.Join(d, "cache")}, filepath.Join(d, "w")
	h := Handoff{Root: s.Root, Head: s.Head, Tip: s.Tip, Ref: ref, Name: strings.Repeat("n", 100)}
	bad := h
	bad.Tip = s.Head
	if _, err := c.Unpack(ctx, pack, w, bad); code(err) != CodeTransfer || !strings.Contains(err.Error(), "the pack holds "+s.Tip) {
		t.Errorf("another tip: %v", err)
	}
	bad = h
	bad.Head = first
	if _, err := c.Unpack(ctx, pack, w, bad); code(err) != CodeTransfer || !strings.Contains(err.Error(), "does not build on") {
		t.Errorf("another base: %v", err)
	}
	out, err := c.Unpack(ctx, pack, w, h) // no branch: HEAD is detached at the commit, with the changes uncommitted
	if err != nil {
		t.Fatal(err)
	}
	if git(t, out.Top, "rev-parse", "HEAD") != s.Head || git(t, out.Top, "rev-parse", "--abbrev-ref", "HEAD") != "HEAD" || git(t, out.Top, "status", "--porcelain") != "M a.txt" {
		t.Errorf("the checkout: %s", git(t, out.Top, "status", "--branch", "--porcelain"))
	}
	if n := filepath.Base(out.Top); len(n) > 80 {
		t.Errorf("the directory's name has %d letters", len(n))
	}
	if !IsCopy(out.Top) || !IsCopy(filepath.Join(out.Top, "sub")) || IsCopy(src) || IsCopy(d) {
		t.Error("only what Unpack made is a copy")
	}
	if err := Discard(w, src); code(err) != CodeBadPath {
		t.Errorf("discarding a user's repository: %v", err)
	}
	if err := Discard(w, out.Top); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Error("the user's repository is gone")
	}

	for name, x := range map[string]struct{ pack, ref, tip, branch, code string }{
		"a bad commit":           {pack, ref, "x", "b", CodeBadRequest},
		"a ref outside RSAP's":   {pack, "refs/heads/main", s.Tip, "b", CodeBadRequest},
		"a bad branch":           {pack, ref, s.Tip, "a..b", CodeBadRequest},
		"a branch like a flag":   {pack, ref, s.Tip, "-f", CodeBadRequest},
		"a pack of another tip":  {pack, ref, s.Head, "b", CodeTransfer},
		"a file that is no pack": {filepath.Join(src, "a.txt"), ref, s.Tip, "b", CodeFailed},
	} {
		if _, err := Import(ctx, src, x.pack, x.ref, x.tip, x.branch); code(err) != x.code {
			t.Errorf("%s: %v, want %s", name, err, x.code)
		}
	}
	if git(t, src, "for-each-ref", "refs/heads/b", "refs/rsap/in") != "" {
		t.Error("a refused import left a ref")
	}
}

func TestTrimDeletesTheOldest(t *testing.T) {
	c := &Cache{Dir: t.TempDir()}
	now := time.Now()
	for i, n := range []string{"new", "old", "mid"} {
		p := filepath.Join(c.Dir, n+".git")
		write(t, p, map[string]string{"objects/x": strings.Repeat("x", 1000)})
		at := now.Add(-time.Duration([]int{1, 3, 2}[i]) * time.Hour)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	left := func() (s string) {
		l, _ := filepath.Glob(filepath.Join(c.Dir, "*.git"))
		for _, p := range l {
			s += filepath.Base(p) + " "
		}
		return s
	}
	c.Trim(3000)
	if left() != "mid.git new.git old.git " {
		t.Errorf("within the limit: %s", left())
	}
	c.Trim(1500)
	if left() != "new.git " {
		t.Errorf("over the limit: %s", left())
	}
}

type entry struct {
	name, link, text string
	typ              byte
}

func archive(t *testing.T, es ...entry) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, e := range es {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Linkname: e.link, Typeflag: e.typ, Size: int64(len(e.text)), Mode: 0o600}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return &b
}

// The archive comes from another machine: nothing in it may write outside the directory.
func TestUnpackFilesDoesNotTrustTheArchive(t *testing.T) {
	d := t.TempDir()
	dst := filepath.Join(d, "dst")
	write(t, dst, map[string]string{"dir/x": "1", "plain": "p"})
	good := archive(t, entry{"x/", "", "", tar.TypeDir}, entry{"x/a", "", "hello", tar.TypeReg}).Bytes()
	for name, x := range map[string]struct {
		in   []byte
		as   string
		code string
	}{
		"no archive":                   {[]byte("junk"), "y", CodeTransfer},
		"cut off":                      {good[:len(good)-12], "y", CodeTransfer},
		"a path that leads up":         {archive(t, entry{"x/../../evil", "", "e", tar.TypeReg}).Bytes(), "y", CodeBadPath},
		"a name that leads up":         {good, "../y", CodeBadPath},
		"through its own link":         {archive(t, entry{"x/", "", "", tar.TypeDir}, entry{"x/l", "../..", "", tar.TypeSymlink}, entry{"x/l/evil", "", "e", tar.TypeReg}).Bytes(), "y", CodeBadPath},
		"a file over a directory":      {archive(t, entry{"x", "", "e", tar.TypeReg}).Bytes(), "dir", CodeBadPath},
		"a directory over a file":      {archive(t, entry{"x/", "", "", tar.TypeDir}).Bytes(), "plain", CodeFailed},
		"larger than it said it would": {archive(t, entry{"x/a", "", strings.Repeat("a", 200), tar.TypeReg}).Bytes(), "y", CodeTooLarge},
	} {
		if _, err := UnpackFiles(bytes.NewReader(x.in), dst, x.as, 100); code(err) != x.code {
			t.Errorf("%s: %v, want %s", name, err, x.code)
		}
	}
	if _, err := os.Stat(filepath.Join(d, "evil")); err == nil {
		t.Fatal("a file outside the directory")
	}
	if read(t, filepath.Join(dst, "dir/x")) != "1" || read(t, filepath.Join(dst, "plain")) != "p" {
		t.Error("a refused archive changed files")
	}
	p, err := UnpackFiles(archive(t, entry{"x/", "", "", tar.TypeDir}, entry{"x/l", "/etc/passwd", "", tar.TypeSymlink}, entry{"x/a", "", "A", tar.TypeReg}), dst, "z", 100)
	if err != nil || len(p.Skipped) != 1 || p.Skipped[0] != "l" || p.Files != 1 {
		t.Errorf("a link to the outside is left out and named: %+v %v", p, err)
	}
	left := 0
	_ = filepath.Walk(dst, func(p string, _ os.FileInfo, _ error) error {
		if strings.HasPrefix(filepath.Base(p), ".rsap-") {
			left++
		}
		return nil
	})
	if left != 0 {
		t.Errorf("%d temporary files are left", left)
	}
	none := filepath.Join(d, "none")
	if _, err := UnpackFiles(bytes.NewReader(good), none, "y", 100); code(err) != CodeBadPath {
		t.Errorf("into a missing directory: %v", err)
	}
	if _, err := PackFiles(none, "a", "x", nil, 100, &bytes.Buffer{}); code(err) != CodeBadPath {
		t.Errorf("out of a missing directory: %v", err)
	}
	if _, err := Destination(none, "a", "b"); code(err) != CodeBadPath {
		t.Errorf("a destination in a missing directory: %v", err)
	}
	for to, want := range map[string]string{"plain": "plain", "dir": "dir/b"} {
		if as, err := Destination(dst, to, "b"); as != want || err != nil {
			t.Errorf("to %s: %q %v", to, as, err)
		}
	}
	if _, err := Destination(dst, "plain/x", "b"); err == nil {
		t.Error("a file as the parent of a destination")
	}
	if p, err := LocalPath(""); p != "." || err != nil {
		t.Errorf("no path is the directory itself: %q %v", p, err)
	}
}

func TestTransferTrouble(t *testing.T) {
	d := t.TempDir()
	tr := &Transfers{Dir: filepath.Join(d, "t")}
	write(t, tr.Dir, map[string]string{"left-behind": "x"})
	if err := tr.Reset(); err != nil {
		t.Fatal(err)
	}
	if l, err := os.ReadDir(tr.Dir); err != nil || len(l) != 0 {
		t.Errorf("after Reset: %v %v", l, err)
	}
	id, sum := Nonce(), strings.Repeat("0", 64)
	if err := tr.Open(id, 10, sum, 100); err != nil {
		t.Fatal(err)
	}
	if err := tr.Open(id, 11, sum, 100); code(err) != CodeBadRequest {
		t.Errorf("the same id for other contents: %v", err)
	}
	if _, err := tr.Get(id, 11); code(err) != CodeBadRequest {
		t.Errorf("a chunk behind the end: %v", err)
	}
	if _, err := tr.Get(id, 0); code(err) != CodeFailed {
		t.Errorf("a chunk that has not arrived: %v", err)
	}
	if err := os.Remove(tr.Path(id)); err != nil {
		t.Fatal(err)
	}
	if err := tr.Put(id, 0, []byte("x")); code(err) != CodeFailed {
		t.Errorf("put without the file: %v", err)
	}
	if _, err := tr.Get(id, 0); code(err) != CodeFailed {
		t.Errorf("get without the file: %v", err)
	}
	if _, err := tr.Complete(id); code(err) != CodeFailed {
		t.Errorf("complete without the file: %v", err)
	}
	other := Nonce()
	if err := tr.Put(other, 0, nil); code(err) != CodeTransfer {
		t.Errorf("put into no transfer: %v", err)
	}
	if _, err := tr.Complete(other); code(err) != CodeTransfer {
		t.Errorf("complete no transfer: %v", err)
	}
	if _, _, err := tr.Offer(other); code(err) != CodeFailed {
		t.Errorf("offer no file: %v", err)
	}

	// a transfer that nobody asked about for long is deleted when the next one comes
	old := Nonce()
	if err := tr.Open(old, 1, sum, 100); err != nil {
		t.Fatal(err)
	}
	tr.mu.Lock()
	tr.m[old].used = time.Now().Add(-2 * transferTTL)
	tr.mu.Unlock()
	if err := tr.Open(Nonce(), 1, sum, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tr.Path(old)); err == nil {
		t.Error("the file of an old transfer stays")
	}
	outside := filepath.Join(d, "keep")
	write(t, d, map[string]string{"keep": "k"})
	tr.Drop("../keep")
	if read(t, outside) != "k" {
		t.Error("Drop followed a path")
	}

	file := &Transfers{Dir: filepath.Join(outside, "t")} // under a file
	if err := file.Reset(); code(err) != CodeFailed {
		t.Errorf("reset: %v", err)
	}
	if _, _, err := file.New(); code(err) != CodeFailed {
		t.Errorf("new: %v", err)
	}
	if err := file.Open(Nonce(), 1, sum, 100); code(err) != CodeFailed {
		t.Errorf("open: %v", err)
	}
	if _, err := NewDir(outside, "x"); code(err) != CodeFailed {
		t.Errorf("NewDir under a file: %v", err)
	}
}

func TestSizeAndNames(t *testing.T) {
	for n, want := range map[int64]string{5: "5 bytes", 1536: "1.5 KiB", 3 << 20: "3.0 MiB", 5 << 29: "2.5 GiB"} {
		if got := Size(n); got != want {
			t.Errorf("%d: %s", n, got)
		}
	}
	if cleanName("...") != "workspace" || firstOf("", "") != "" || firstOf("", "b") != "b" {
		t.Errorf("a name of dots only becomes %q", cleanName("..."))
	}
}
