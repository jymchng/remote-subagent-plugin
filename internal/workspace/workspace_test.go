package workspace

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const big = 1 << 30

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@localhost"}, args...)...)
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for n, c := range files {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func isolate(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	d := t.TempDir()
	t.Setenv("HOME", d)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	return d
}

func newRepo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main")
	noise := make([]byte, 400<<10) // does not compress, so that sizes mean something
	rand.New(rand.NewSource(1)).Read(noise)
	write(t, dir, map[string]string{"a.txt": "one\n", "sub/b.txt": "b\n", "gone.txt": "x\n", "noise": string(noise), ".gitignore": "ignored\n"})
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "first")
	return dir
}

func code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// handoff sends the repository at dir as the daemon does and returns the checkout and the size of the pack.
func handoff(t *testing.T, c *Cache, dir, parent string, o SnapshotOptions) (Checkout, *Snapshot, int64) {
	t.Helper()
	ctx := context.Background()
	o.Message, o.Always = "hand-off "+Nonce(), true
	s, err := Take(ctx, dir, o)
	if err != nil {
		t.Fatal(err)
	}
	pack := filepath.Join(t.TempDir(), "p")
	ref, _, err := s.Pack(ctx, pack, c.Have(ctx, s.Root), big)
	if err != nil || ref == "" {
		t.Fatalf("pack: %q %v", ref, err)
	}
	st, _ := os.Stat(pack)
	out, err := c.Unpack(ctx, pack, parent, Handoff{Root: s.Root, Head: s.Head, Tip: s.Tip, Ref: ref, Name: filepath.Base(s.Top), Sub: s.Sub, Branch: "rsap/x", User: "u", Email: "u@localhost"})
	if err != nil {
		t.Fatal(err)
	}
	return out, s, st.Size()
}

func TestHandoff(t *testing.T) {
	d := isolate(t)
	src := newRepo(t, filepath.Join(d, "app"))
	write(t, src, map[string]string{"a.txt": "one\ntwo\n", "staged.txt": "s\n", "new.txt": "n\n", ".env": "SECRET=1\n", "ignored": "i\n"})
	git(t, src, "add", "staged.txt", ".env")
	if err := os.Remove(filepath.Join(src, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	before := git(t, src, "status", "--porcelain")
	refs := git(t, src, "for-each-ref")
	x := Excluder{".env", "*.pem"}
	c := &Cache{Dir: filepath.Join(d, "cache")}
	work := filepath.Join(d, "work")

	out, s, first := handoff(t, c, filepath.Join(src, "sub"), work, SnapshotOptions{Exclude: x})
	if after := git(t, src, "status", "--porcelain"); after != before || git(t, src, "for-each-ref") != refs {
		t.Fatalf("the hand-off changed the repository:\n%s\n--\n%s", before, after)
	}
	if out.Top != filepath.Join(work, "app") || out.Cwd != filepath.Join(out.Top, "sub") {
		t.Fatalf("checkout %+v", out)
	}
	if git(t, out.Top, "rev-parse", "HEAD") != s.Head || git(t, out.Top, "branch", "--show-current") != "rsap/x" {
		t.Fatal("not at HEAD on rsap/x")
	}
	if diff := git(t, out.Top, "diff"); !strings.Contains(diff, "+two") || !strings.Contains(diff, "deleted file") {
		t.Fatalf("git diff there:\n%s", diff)
	}
	if read(t, filepath.Join(out.Top, "staged.txt")) != "s\n" {
		t.Fatal("a staged new file is missing")
	}
	for _, n := range []string{".env", "new.txt", "ignored"} {
		if _, err := os.Stat(filepath.Join(out.Top, n)); err == nil {
			t.Errorf("%s was sent", n)
		}
	}
	if !slices.Equal(s.Excluded, []string{".env"}) || s.Skipped != 1 {
		t.Fatalf("excluded %v, skipped %d", s.Excluded, s.Skipped)
	}
	if git(t, out.Top, "config", "user.email") == "" {
		t.Fatal("the session cannot commit")
	}

	again, s2, second := handoff(t, c, src, work, SnapshotOptions{Exclude: x, Untracked: true})
	if again.Top == out.Top || !strings.HasPrefix(again.Top, out.Top+"-") {
		t.Fatalf("second checkout in %s", again.Top)
	}
	if second*20 > first {
		t.Fatalf("the second hand-off took %d bytes, the first %d", second, first)
	}
	if read(t, filepath.Join(again.Top, "new.txt")) != "n\n" || s2.Skipped != 0 {
		t.Fatal("--repo-untracked did not send new.txt")
	}
	if _, err := os.Stat(filepath.Join(again.Top, ".env")); err == nil {
		t.Fatal(".env was sent")
	}

	if err := Discard(work, again.Top); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(again.Top); err == nil {
		t.Fatal("not discarded")
	}
	for _, p := range []string{src, work, filepath.Join(work, "..", "app")} {
		if code(Discard(work, p)) != CodeBadPath {
			t.Errorf("discarded %s", p)
		}
	}

	c.Trim(big)
	if len(c.Have(context.Background(), s.Root)) != 1 {
		t.Fatal("trimmed too much")
	}
	c.Trim(10)
	if len(c.Have(context.Background(), s.Root)) != 0 {
		t.Fatal("not trimmed")
	}
}

func TestHandoffRefusals(t *testing.T) {
	d := isolate(t)
	ctx := context.Background()
	if _, err := Take(ctx, d, SnapshotOptions{}); code(err) != CodeNoRepo {
		t.Fatalf("no repository: %v", err)
	}
	src := newRepo(t, filepath.Join(d, "app"))
	s, err := Take(ctx, src, SnapshotOptions{Always: true, Message: "x"})
	if err != nil {
		t.Fatal(err)
	}
	pack := filepath.Join(d, "p")
	if _, _, err := s.Pack(ctx, pack, nil, 100<<10); code(err) != CodeTooLarge || !strings.Contains(err.Error(), "noise (400.0 KiB)") {
		t.Fatalf("too large: %v", err)
	}
	if _, err := os.Stat(pack); err == nil {
		t.Fatal("the cut-off pack is still there")
	}
	if refs := git(t, src, "for-each-ref", "refs/rsap"); refs != "" {
		t.Fatalf("left refs: %s", refs)
	}
	ref, _, err := s.Pack(ctx, pack, nil, big)
	if err != nil {
		t.Fatal(err)
	}
	c := &Cache{Dir: filepath.Join(d, "cache")}
	h := Handoff{Root: s.Root, Head: s.Head, Tip: s.Tip, Ref: ref, Name: "../../evil", Branch: "b"}
	for _, bad := range []func(h *Handoff){
		func(h *Handoff) { h.Root = "../x" }, func(h *Handoff) { h.Sub = "../.." }, func(h *Handoff) { h.Ref = "refs/heads/main" },
		func(h *Handoff) { h.Head = h.Root[1:] + "0" }, func(h *Handoff) { h.Branch = "--x" },
	} {
		h := h
		bad(&h)
		if _, err := c.Unpack(ctx, pack, filepath.Join(d, "w"), h); err == nil {
			t.Errorf("accepted %+v", h)
		}
	}
	if l, _ := os.ReadDir(filepath.Join(d, "w")); len(l) != 0 {
		t.Fatalf("a failed hand-off left %v", l)
	}
	out, err := c.Unpack(ctx, pack, filepath.Join(d, "w"), h)
	if err != nil || filepath.Dir(out.Top) != filepath.Join(d, "w") {
		t.Fatalf("%+v %v", out, err)
	}

	write(t, src, map[string]string{"k/server.pem": "key"})
	git(t, src, "add", "-A")
	git(t, src, "commit", "-q", "-m", "key")
	if _, err := Take(ctx, src, SnapshotOptions{Exclude: Excluder{"*.pem"}}); code(err) != CodeExcluded || !strings.Contains(err.Error(), "k/server.pem") {
		t.Fatalf("a committed key: %v", err)
	}
}

func TestFetch(t *testing.T) {
	d := isolate(t)
	ctx := context.Background()
	src := newRepo(t, filepath.Join(d, "app"))
	c := &Cache{Dir: filepath.Join(d, "cache")}
	out, _, _ := handoff(t, c, src, filepath.Join(d, "work"), SnapshotOptions{})
	fetch := func(branch string) (Fetched, error) {
		t.Helper()
		top, have, err := FetchHave(ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		s, err := Take(ctx, out.Cwd, SnapshotOptions{Untracked: true, Message: "WIP", Exclude: Excluder{".env"}})
		if err != nil {
			t.Fatal(err)
		}
		pack := filepath.Join(d, "f")
		ref, related, err := s.Pack(ctx, pack, have, big)
		if err != nil || !related {
			t.Fatalf("related %v: %v", related, err)
		}
		if ref == "" {
			pack = ""
		}
		return Import(ctx, top, pack, ref, s.Tip, branch)
	}
	write(t, out.Top, map[string]string{"a.txt": "done\n"})
	git(t, out.Top, "commit", "-q", "-am", "work")
	write(t, out.Top, map[string]string{"wip.txt": "w\n", ".env": "S\n"})
	write(t, src, map[string]string{"mine.txt": "m\n"})
	before := git(t, src, "status", "--porcelain", "--branch") + git(t, src, "rev-parse", "HEAD")

	got, err := fetch("rsap/x")
	if err != nil || !got.Changed || got.Commits != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	if git(t, src, "show", "rsap/x~1:a.txt") != "done" || git(t, src, "show", "rsap/x:wip.txt") != "w" || git(t, src, "log", "-1", "--format=%s", "rsap/x") != "WIP" {
		t.Fatal("the work did not arrive")
	}
	if files := git(t, src, "ls-tree", "--name-only", "rsap/x"); strings.Contains(files, ".env") {
		t.Fatal(".env arrived")
	}
	if after := git(t, src, "status", "--porcelain", "--branch") + git(t, src, "rev-parse", "HEAD"); after != before {
		t.Fatalf("fetch changed the checkout:\n%s\n%s", before, after)
	}
	if got, err = fetch("rsap/x"); err != nil || got.Changed {
		t.Fatalf("again: %+v %v", got, err)
	}
	git(t, out.Top, "add", "wip.txt") // the WIP commit is replaced by a real one: not a fast-forward
	git(t, out.Top, "commit", "-q", "-m", "more")
	if got, err = fetch("rsap/x"); err != nil || !got.Changed {
		t.Fatalf("after a WIP commit: %+v %v", got, err)
	}

	git(t, src, "checkout", "-q", "rsap/x")
	write(t, out.Top, map[string]string{"wip.txt": "w2\n"})
	if _, err = fetch("rsap/x"); code(err) != CodeConflict {
		t.Fatalf("a branch that is checked out: %v", err)
	}
	write(t, src, map[string]string{"own.txt": "o\n"})
	git(t, src, "add", "own.txt")
	git(t, src, "commit", "-q", "-m", "own")
	own := git(t, src, "rev-parse", "HEAD")
	git(t, src, "checkout", "-q", "main")
	if _, err = fetch("rsap/x"); code(err) != CodeConflict || git(t, src, "rev-parse", "rsap/x") != own {
		t.Fatalf("a branch with work of its own: %v", err)
	}
	if got, err = fetch("other"); err != nil || !got.Changed {
		t.Fatalf("--branch: %+v %v", got, err)
	}
}

func TestFiles(t *testing.T) {
	d := t.TempDir()
	src, dst := filepath.Join(d, "src"), filepath.Join(d, "dst")
	write(t, src, map[string]string{"dir/a": "A", "dir/sub/b": "B", "dir/.env": "S", "one.pem": "P"})
	write(t, d, map[string]string{"secret": "outside"})
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	link := func(to, p string) {
		t.Helper()
		if err := os.Symlink(to, filepath.Join(src, p)); err != nil {
			t.Fatal(err)
		}
	}
	link("sub/b", "dir/in")
	link("../../secret", "dir/out")
	link("../secret", "leak")
	link("..", "up")
	x := Excluder{".env", "*.pem"}

	copyOver := func(name, as string) (Packed, Packed, error) {
		var b bytes.Buffer
		p, err := PackFiles(src, name, "x", x, big, &b)
		if err != nil {
			return p, Packed{}, err
		}
		u, err := UnpackFiles(&b, dst, as, big)
		return p, u, err
	}
	p, u, err := copyOver("dir", "got")
	if err != nil || u.Files != 2 || !slices.Equal(p.Excluded, []string{".env"}) || !slices.Equal(p.Skipped, []string{"out"}) {
		t.Fatalf("%+v %+v %v", p, u, err)
	}
	if read(t, filepath.Join(dst, "got/in")) != "B" || read(t, filepath.Join(dst, "got/a")) != "A" {
		t.Fatal("contents")
	}
	if _, _, err := copyOver("one.pem", "one.pem"); err != nil { // named itself
		t.Fatal(err)
	}
	for _, n := range []string{"leak", "up/secret", "../secret", "nothing"} {
		if _, _, err := copyOver(n, "y"); code(err) != CodeBadPath {
			t.Errorf("%s: %v", n, err)
		}
	}
	for _, n := range []string{"../x", "/etc/passwd", "a/../../b"} {
		if _, err := LocalPath(n); code(err) != CodeBadPath {
			t.Errorf("%s: %v", n, err)
		}
	}
	if _, err := PackFiles(src, "dir", "x", nil, 1, &bytes.Buffer{}); code(err) != CodeTooLarge {
		t.Fatalf("too large: %v", err)
	}

	// A link in the destination does not lead the copy out.
	if err := os.Symlink(d, filepath.Join(dst, "esc")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := copyOver("one.pem", "esc/secret"); code(err) != CodeBadPath || read(t, filepath.Join(d, "secret")) != "outside" {
		t.Fatalf("through a link: %v", err)
	}
	if err := os.Symlink("../secret", filepath.Join(dst, "file")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := copyOver("one.pem", "file"); err != nil || read(t, filepath.Join(d, "secret")) != "outside" || read(t, filepath.Join(dst, "file")) != "P" {
		t.Fatalf("over a link: %v", err)
	}

	for to, want := range map[string]string{"got": "got/b", "new": "new", "got/new": "got/new", ".": "b"} {
		if as, err := Destination(dst, to, "b"); err != nil || as != want {
			t.Errorf("destination %s: %s %v", to, as, err)
		}
	}
	for _, to := range []string{"none/x", "none/", "esc/x"} {
		if _, err := Destination(dst, to, "b"); code(err) != CodeBadPath {
			t.Errorf("destination %s: %v", to, err)
		}
	}
}

func TestTransfers(t *testing.T) {
	d := t.TempDir()
	a, b := &Transfers{Dir: filepath.Join(d, "a")}, &Transfers{Dir: filepath.Join(d, "b")}
	data := make([]byte, 2*Chunk+77)
	rand.New(rand.NewSource(2)).Read(data)
	id, file, err := a.New()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	size, sum, err := a.Offer(id)
	if err != nil || size != int64(len(data)) {
		t.Fatal(size, err)
	}
	if code(b.Open(id, size, sum, size-1)) != CodeTooLarge || code(b.Open("../../x", size, sum, big)) != CodeBadRequest {
		t.Fatal("opened")
	}
	if err := b.Open(id, size, sum, big); err != nil {
		t.Fatal(err)
	}
	for off := int64(0); off < size; off += Chunk {
		c, err := a.Get(id, off)
		if err != nil {
			t.Fatal(err)
		}
		if off == Chunk {
			if _, err := b.Complete(id); code(err) != CodeTransfer {
				t.Fatalf("complete too early: %v", err)
			}
			if err := b.Open(id, size, sum, big); err != nil { // asked again after a lost answer
				t.Fatal(err)
			}
		}
		for range 2 {
			if err := b.Put(id, off, c); err != nil {
				t.Fatal(err)
			}
		}
	}
	got, err := b.Complete(id)
	if err != nil || read(t, got) != string(data) {
		t.Fatal("not the same", err)
	}
	if code(b.Put(id, size, []byte("x"))) != CodeBadRequest {
		t.Fatal("wrote past the end")
	}
	b.Drop(id)
	if _, err := b.Get(id, 0); code(err) != CodeTransfer {
		t.Fatal("still there")
	}
}
