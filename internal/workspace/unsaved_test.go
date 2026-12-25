package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnsavedWorkInACopy(t *testing.T) {
	root := isolate(t)
	ctx := context.Background()
	repo := newRepo(t, filepath.Join(root, "repo"))
	write(t, repo, map[string]string{"changed-by-the-caller": "x"})
	c := &Cache{Dir: filepath.Join(root, "cache")}
	copyOf := func(name string) string {
		out, _, _ := handoff(t, c, repo, filepath.Join(root, name), SnapshotOptions{Untracked: true, Always: true, Message: "m"})
		return out.Top
	}
	want := func(dir, why string) {
		t.Helper()
		got := Unsaved(ctx, dir)
		if why == "" && got != "" || why != "" && !strings.Contains(got, why) {
			t.Fatalf("Unsaved = %q, want %q", got, why)
		}
	}
	a := copyOf("a")
	if !CopyTop(a) || CopyTop(repo) || CopyTop(filepath.Dir(a)) {
		t.Fatal("CopyTop")
	}
	want(a, "") // untouched: what is uncommitted in it came from the caller
	write(t, a, map[string]string{"new": "work"})
	want(a, "not committed")
	git(t, a, "add", ".")
	want(a, "not committed")

	// Fetched as it is, it is saved, until it changes again.
	s, err := Take(ctx, a, SnapshotOptions{Untracked: true, Message: "WIP"})
	if err != nil {
		t.Fatal(err)
	}
	if err := MarkSaved(ctx, a, s.Tip); err != nil {
		t.Fatal(err)
	}
	want(a, "")
	git(t, a, "commit", "-q", "-m", "c")
	want(a, "1 commit(s)")
	if err := MarkSaved(ctx, a, git(t, a, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	want(a, "")
	if MarkSaved(ctx, a, "HEAD") == nil {
		t.Fatal("not a commit")
	}

	// Work on another branch, in a stash, and in a worktree inside the copy counts too.
	b := copyOf("b")
	git(t, b, "add", ".")
	git(t, b, "stash", "-q")
	want(b, "commit(s)")
	git(t, b, "stash", "drop", "-q")
	want(b, "")
	git(t, b, "worktree", "add", "-q", "-b", "side", ".claude/worktrees/w")
	want(b, "") // the worktree itself is not a change of the copy
	wt := filepath.Join(b, ".claude/worktrees/w")
	write(t, wt, map[string]string{"f2": "x"})
	want(b, "not committed")
	git(t, wt, "add", ".")
	git(t, wt, "commit", "-q", "-m", "side")
	want(b, "1 commit(s)")
	if why := UnsavedWorktree(ctx, wt); !strings.Contains(why, "no other branch") {
		t.Fatal(why)
	}
	git(t, b, "branch", "keep", "side")
	if why := UnsavedWorktree(ctx, wt); why != "" {
		t.Fatal(why)
	}
	write(t, wt, map[string]string{"f3": "x"})
	if why := UnsavedWorktree(ctx, wt); !strings.Contains(why, "not committed") {
		t.Fatal(why)
	}
	if why := UnsavedWorktree(ctx, root); why == "" {
		t.Fatal("a directory without a repository cannot be judged as a worktree")
	}
	if err := os.WriteFile(filepath.Join(a, ".git", "HEAD"), []byte("rubbish"), 0o600); err != nil {
		t.Fatal(err)
	}
	if Unsaved(ctx, a) == "" {
		t.Fatal("a repository that Git cannot read counts as saved")
	}
}

// A worktree directly under the copy has a name of one part. A file elsewhere with that name must not be overlooked.
func TestUnsavedFileNamedLikeAWorktree(t *testing.T) {
	root := isolate(t)
	repo := newRepo(t, filepath.Join(root, "repo"))
	c := &Cache{Dir: filepath.Join(root, "cache")}
	out, _, _ := handoff(t, c, repo, filepath.Join(root, "a"), SnapshotOptions{Always: true, Message: "m"})
	git(t, out.Top, "worktree", "add", "-q", "-b", "side", "wt")
	if why := Unsaved(context.Background(), out.Top); why != "" {
		t.Fatal(why)
	}
	write(t, out.Top, map[string]string{"sub/wt": "work"})
	if why := Unsaved(context.Background(), out.Top); why == "" {
		t.Fatal("the file is overlooked")
	}
}

func TestUnsavedWorkInAPlainDirectory(t *testing.T) {
	root := isolate(t)
	ctx := context.Background()
	dir := filepath.Join(root, "work")
	if err := os.MkdirAll(filepath.Join(dir, "empty", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if why := Unsaved(ctx, dir); why != "" {
		t.Fatal(why)
	}
	// A clone whose commits are all in the repository it came from.
	from := newRepo(t, filepath.Join(root, "from"))
	git(t, root, "clone", "-q", from, filepath.Join(dir, "clone"))
	if why := Unsaved(ctx, dir); why != "" {
		t.Fatal(why)
	}
	write(t, filepath.Join(dir, "clone"), map[string]string{"n": "1"})
	if why := Unsaved(ctx, dir); !strings.Contains(why, "not committed") || !strings.Contains(why, "clone") {
		t.Fatal(why)
	}
	if err := os.RemoveAll(filepath.Join(dir, "clone")); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "fresh")
	if why := Unsaved(ctx, dir); why != "" {
		t.Fatal(why)
	}
	write(t, filepath.Join(dir, "fresh"), map[string]string{"n": "1"})
	if why := Unsaved(ctx, dir); !strings.Contains(why, "not committed") {
		t.Fatal(why)
	}
	if err := os.RemoveAll(filepath.Join(dir, "fresh")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nowhere", filepath.Join(dir, "empty", "link")); err != nil {
		t.Fatal(err)
	}
	if why := Unsaved(ctx, dir); !strings.Contains(why, "empty/link") {
		t.Fatal(why)
	}
	if Unsaved(ctx, filepath.Join(root, "gone")) == "" {
		t.Fatal("a directory that cannot be read counts as saved")
	}
}

func TestUnsavedSubmodule(t *testing.T) {
	root := isolate(t)
	sub := newRepo(t, filepath.Join(root, "sub"))
	from := newRepo(t, filepath.Join(root, "from"))
	git(t, from, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", sub, "m")
	git(t, from, "commit", "-q", "-m", "sub")
	dir := filepath.Join(root, "clone")
	git(t, root, "-c", "protocol.file.allow=always", "clone", "-q", "--recurse-submodules", from, dir)
	if why := Unsaved(context.Background(), dir); !strings.Contains(why, "submodule") {
		t.Fatal(why)
	}
}
