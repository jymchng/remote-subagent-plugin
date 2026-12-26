package workspace

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// What clean-up (PRD-26) asks before it deletes a directory that was made for a session: is this the only copy of
// something? Whatever cannot be answered counts as yes.

// savedRef holds the commits of a repository that are known to be in another one: what it was made from, and what was
// fetched from it.
const savedRef = "refs/rsap/saved/"

// MarkSaved records in the repository at dir that commit is in another repository too.
func MarkSaved(ctx context.Context, dir, commit string) error {
	if !ValidCommit(commit) {
		return Errorf(CodeBadRequest, "%q is not a commit", commit)
	}
	return repo{dir: dir}.run(ctx, nil, nil, "update-ref", savedRef+commit, commit)
}

// CopyTop reports whether top itself is a repository that Unpack made.
func CopyTop(top string) bool {
	st, err := os.Lstat(filepath.Join(top, ".git", marker))
	return err == nil && st.Mode().IsRegular() && isDir(filepath.Join(top, ".git"))
}

// Unsaved says what would be lost with the directory dir, "" for nothing: files that are in no repository, changes that
// are not committed, and commits that no other repository is known to have. Files that Git ignores are not looked at:
// see Ignored.
func Unsaved(ctx context.Context, dir string) string {
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
		return unsavedRepo(ctx, dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "it cannot be read: " + err.Error()
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if _, err := os.Lstat(filepath.Join(p, ".git")); err == nil && e.IsDir() {
			if why := unsavedRepo(ctx, p); why != "" {
				return why + ", in " + e.Name()
			}
			continue
		}
		found := ""
		err := filepath.WalkDir(p, func(f string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !e.IsDir() {
				found, _ = filepath.Rel(dir, f)
				return filepath.SkipAll
			}
			return nil
		})
		if err != nil {
			return "it cannot be read: " + err.Error()
		}
		if found != "" {
			return "it has files that are in no repository, such as " + found
		}
	}
	return ""
}

func unsavedRepo(ctx context.Context, top string) string {
	r := repo{dir: top}
	unknown := func(err error) string { return "it is not known whether its work is saved: " + err.Error() }
	var trees []string // working trees whose content is saved
	if CopyTop(top) {
		var h Handoff
		if b, err := os.ReadFile(filepath.Join(top, ".git", marker)); err == nil && json.Unmarshal(b, &h) == nil {
			for _, c := range known(ctx, r, []string{h.Head, h.Tip}) {
				if err := MarkSaved(ctx, top, c); err != nil {
					return unknown(err)
				}
			}
		}
	}
	saved, err := r.out(ctx, "for-each-ref", "--format=%(tree)", savedRef)
	if err != nil {
		return unknown(err)
	}
	trees = strings.Fields(saved)

	where, err := worktrees(ctx, r)
	if err != nil {
		return unknown(err)
	}
	args := []string{"rev-list", "--count", "--branches", "--tags"}
	for _, w := range where {
		wr := repo{dir: w}
		head, err := wr.out(ctx, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
		if err != nil {
			files, err := wr.list(ctx, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
			if err != nil {
				return unknown(err)
			}
			if len(files) > 0 {
				return "it has files that are not committed, such as " + files[0]
			}
			continue
		}
		args = append(args, head)
		if why := dirty(ctx, wr, w, where, trees); why != "" {
			return why
		}
	}
	if stash, err := r.out(ctx, "rev-parse", "--verify", "--quiet", "refs/stash"); err == nil && stash != "" {
		args = append(args, stash)
	}
	n, err := r.out(ctx, append(args, "--not", "--remotes", "--glob="+savedRef+"*")...)
	if err != nil {
		return unknown(err)
	}
	if n != "0" {
		return "it has " + n + " commit(s) that no other repository is known to have"
	}
	return ""
}

// Ignored names a file or directory below dir that Git ignores, "" when there is none. Such files are in no commit and
// `rsap fetch` does not bring them, so the one in dir may be the only copy. A directory that is ignored as a whole is
// not walked.
func Ignored(ctx context.Context, dir string) (string, error) {
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
		return ignoredRepo(ctx, dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if _, err := os.Lstat(filepath.Join(p, ".git")); err != nil || !e.IsDir() {
			continue // Unsaved has looked at all of it
		}
		if name, err := ignoredRepo(ctx, p); name != "" || err != nil {
			return filepath.Join(e.Name(), name), err
		}
	}
	return "", nil
}

func ignoredRepo(ctx context.Context, top string) (string, error) {
	where, err := worktrees(ctx, repo{dir: top})
	if err != nil {
		return "", err
	}
	for _, w := range where {
		if name, err := ignoredIn(ctx, w, where); name != "" || err != nil {
			if rel, rerr := filepath.Rel(top, w); rerr == nil && filepath.IsLocal(rel) {
				name = filepath.Join(rel, name)
			}
			return name, err
		}
	}
	return "", nil
}

// IgnoredWorktree is Ignored for one worktree of a repository that stays.
func IgnoredWorktree(ctx context.Context, dir string) (string, error) {
	return ignoredIn(ctx, dir, nil)
}

func ignoredIn(ctx context.Context, dir string, nested []string) (string, error) {
	list, err := repo{dir: dir}.list(ctx, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory", "--no-empty-directory")
	if err != nil {
		return "", err
	}
	for _, name := range list {
		p := filepath.Join(dir, name)
		inside := false // a worktree, which is looked at by itself, lies in this ignored directory, or is it
		for _, n := range nested {
			if rel, err := filepath.Rel(p, n); err == nil && filepath.IsLocal(rel) {
				inside = true
			}
		}
		if !inside {
			return strings.TrimSuffix(name, "/"), nil
		}
		found := ""
		err := filepath.WalkDir(p, func(f string, e fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case e.IsDir() && slices.Contains(nested, f):
				return filepath.SkipDir
			case !e.IsDir():
				found, _ = filepath.Rel(dir, f)
				return filepath.SkipAll
			}
			return nil
		})
		if found != "" || err != nil {
			return found, err
		}
	}
	return "", nil
}

// worktrees are the working trees of a repository that exist, the main one included.
func worktrees(ctx context.Context, r repo) (where []string, err error) {
	list, err := r.list(ctx, "worktree", "list", "--porcelain", "-z")
	for _, l := range list {
		if p, ok := strings.CutPrefix(l, "worktree "); ok && isDir(p) {
			where = append(where, p)
		}
	}
	return where, err
}

// UnsavedWorktree is Unsaved for one worktree of a repository that stays: its commits are safe when another branch has
// them too.
func UnsavedWorktree(ctx context.Context, dir string) string {
	r := repo{dir: dir}
	saved, err := r.out(ctx, "for-each-ref", "--format=%(tree)", savedRef)
	if err != nil {
		return "it is not known whether its work is saved: " + err.Error()
	}
	if why := dirty(ctx, r, dir, nil, strings.Fields(saved)); why != "" {
		return why
	}
	args := []string{"rev-list", "--count", "HEAD", "--not"}
	if b, err := r.out(ctx, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		args = append(args, "--exclude="+b)
	}
	n, err := r.out(ctx, append(args, "--branches", "--remotes", "--glob="+savedRef+"*")...)
	if err != nil {
		return "it is not known whether its work is saved: " + err.Error()
	}
	if n != "0" {
		return "it has " + n + " commit(s) that are on no other branch"
	}
	return ""
}

// dirty says whether the working tree at dir has content that is neither committed nor one of the trees. nested are
// other worktrees, which may lie inside dir.
func dirty(ctx context.Context, r repo, dir string, nested, trees []string) string {
	modules, err := r.list(ctx, "ls-files", "-z", "--stage")
	if err != nil {
		return "it cannot be read: " + err.Error()
	}
	for _, l := range modules {
		if meta, name, _ := strings.Cut(l, "\t"); strings.HasPrefix(meta, "160000 ") && isDir(filepath.Join(dir, name, ".git")) ||
			strings.HasPrefix(meta, "160000 ") && isFile(filepath.Join(dir, name, ".git")) {
			return "it has a submodule, " + name + ", which is not looked into"
		}
	}
	var skip Excluder
	mine := map[string]bool{}
	for _, n := range nested {
		if rel, err := filepath.Rel(dir, n); err == nil && rel != "." && filepath.IsLocal(rel) {
			skip = append(skip, escapePattern(filepath.ToSlash(rel)))
			mine[filepath.ToSlash(rel)] = true
		}
	}
	s, err := Take(ctx, dir, SnapshotOptions{Untracked: true, Exclude: skip, Message: "rsap clean-up"})
	if err != nil {
		return "it is not known whether its work is saved: " + err.Error()
	}
	for _, x := range s.Excluded {
		if !mine[strings.TrimSuffix(x, "/")] { // a file that only has the name of a worktree
			return "it has changes that are not committed"
		}
	}
	if !s.Dirty() {
		return ""
	}
	tree, err := r.out(ctx, "rev-parse", s.Tip+"^{tree}")
	if err == nil {
		for _, t := range trees {
			if t == tree {
				return ""
			}
		}
	}
	return "it has changes that are not committed"
}

func isFile(p string) bool { st, err := os.Lstat(p); return err == nil && st.Mode().IsRegular() }

var patternEscape = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

func escapePattern(s string) string { return patternEscape.Replace(s) }
