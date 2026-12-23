// Package workspace carries files between the machines of a mesh for sessions (PRD-25): a Git repository as it stands,
// uncommitted changes included, and single files or directories. It works on local paths and packs; the daemon moves
// the packs. Git is run with an argument list, never through a shell, and without the hooks of the repository.
package workspace

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Stable error codes.
const (
	CodeBadRequest = "bad_request"
	CodeBadPath    = "bad_path"             // a path outside the session's directory
	CodeGitMissing = "git_missing"          // no git on that machine
	CodeNoRepo     = "no_repository"        // not a repository, or one that cannot be sent
	CodeTooLarge   = "workspace_too_large"  // over workspace.max_bytes
	CodeExcluded   = "workspace_excluded"   // files that must not leave are part of the commit
	CodeConflict   = "fetch_conflict"       // the local branch has work of its own
	CodeUnrelated  = "unrelated_repository" // the two repositories share no commit
	CodeTransfer   = "transfer_failed"      // a pack that is unknown, incomplete or damaged
	CodeFailed     = "workspace_failed"     // anything else, such as a full disk
)

// Error is a failure with a stable code.
type Error struct{ Code, Msg string }

func (e *Error) Error() string     { return e.Msg }
func (e *Error) ErrorCode() string { return e.Code }

// Errorf makes an *Error.
func Errorf(code, format string, a ...any) error { return &Error{code, fmt.Sprintf(format, a...)} }

// Nonce returns 32 hex characters.
func Nonce() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// repo runs git in one directory.
type repo struct {
	dir string
	env []string
}

func (r repo) cmd(ctx context.Context, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "gc.auto=0"}, args...)...)
	c.Dir = r.dir
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") { // a daemon started from a Git hook would work on that repository
			c.Env = append(c.Env, kv)
		}
	}
	c.Env = append(c.Env, "GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1", "LC_ALL=C")
	c.Env = append(c.Env, r.env...)
	return c
}

func (r repo) run(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	c := r.cmd(ctx, args...)
	var errb bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, &errb
	err := c.Run()
	if err == nil {
		return nil
	}
	if errors.Is(err, exec.ErrNotFound) {
		return Errorf(CodeGitMissing, "git is not installed on this machine")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	msg := strings.TrimSpace(errb.String())
	if msg == "" {
		msg = err.Error()
	}
	return Errorf(CodeFailed, "git %s: %s", args[0], msg)
}

// out is the trimmed standard output.
func (r repo) out(ctx context.Context, args ...string) (string, error) {
	var b bytes.Buffer
	err := r.run(ctx, nil, &b, args...)
	return strings.TrimSpace(b.String()), err
}

// list is output in -z form.
func (r repo) list(ctx context.Context, args ...string) ([]string, error) {
	var b bytes.Buffer
	if err := r.run(ctx, nil, &b, args...); err != nil {
		return nil, err
	}
	s := strings.TrimSuffix(b.String(), "\x00")
	if s == "" {
		return nil, nil
	}
	return strings.Split(s, "\x00"), nil
}

// HaveGit fails with CodeGitMissing when there is no git.
func HaveGit() error {
	if _, err := exec.LookPath("git"); err != nil {
		return Errorf(CodeGitMissing, "git is not installed on this machine")
	}
	return nil
}

// Excluder says which files never leave: patterns as in path.Match, against the base name and the whole path.
type Excluder []string

func (x Excluder) Match(name string) bool {
	name = filepath.ToSlash(name)
	for _, p := range x {
		if ok, _ := path.Match(p, path.Base(name)); ok {
			return true
		}
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

func (x Excluder) filter(names []string) []string {
	var out []string
	for _, n := range names {
		if x.Match(n) {
			out = append(out, n)
		}
	}
	return out
}

// Snapshot is a repository's state as one commit.
type Snapshot struct {
	Top      string   // the working tree
	Sub      string   // the directory asked for, relative to Top; "." for Top itself
	Root     string   // the repository's first commit: the same in every clone
	Head     string   // the commit checked out
	Tip      string   // Head, or a commit on top of it with the uncommitted changes
	Branch   string   // "" when HEAD is detached
	Excluded []string // changed files left out because of their name
	Skipped  int      // untracked files that were not asked for
	User     string
	Email    string
	r        repo
}

// Dirty: there are uncommitted changes.
func (s *Snapshot) Dirty() bool { return s.Tip != s.Head }

// SnapshotOptions chooses what goes into a snapshot.
type SnapshotOptions struct {
	Untracked bool
	Exclude   Excluder
	Message   string // of the commit that holds the uncommitted changes
	Always    bool   // make that commit even when nothing changed, so there is always something to send
}

// Take records the state of the repository that dir is in. It changes no file, branch or index of it.
func Take(ctx context.Context, dir string, o SnapshotOptions) (*Snapshot, error) {
	if err := HaveGit(); err != nil {
		return nil, err
	}
	top, err := repo{dir: dir}.out(ctx, "rev-parse", "--show-toplevel")
	if err != nil || top == "" {
		return nil, Errorf(CodeNoRepo, "%s is not in the working tree of a Git repository", dir)
	}
	r := repo{dir: top}
	s := &Snapshot{Top: top, Sub: ".", r: r}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		if rel, err := filepath.Rel(top, real); err == nil && filepath.IsLocal(rel) {
			s.Sub = rel
		}
	}
	if s.Head, err = r.out(ctx, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil {
		return nil, Errorf(CodeNoRepo, "%s has no commit yet", top)
	}
	if shallow, _ := r.out(ctx, "rev-parse", "--is-shallow-repository"); shallow == "true" {
		return nil, Errorf(CodeNoRepo, "%s is a shallow clone, which cannot be sent: run `git fetch --unshallow` first", top)
	}
	if s.Root, err = rootCommit(ctx, r); err != nil {
		return nil, err
	}
	s.Branch, _ = r.out(ctx, "symbolic-ref", "--short", "--quiet", "HEAD")
	s.User, _ = r.out(ctx, "config", "user.name")
	s.Email, _ = r.out(ctx, "config", "user.email")
	tracked, err := r.list(ctx, "ls-tree", "-r", "-z", "--name-only", "HEAD")
	if err != nil {
		return nil, err
	}
	if bad := o.Exclude.filter(tracked); len(bad) > 0 {
		return nil, Errorf(CodeExcluded, "%s has committed files that workspace.exclude keeps on this machine: %s. A commit is sent whole, so nothing was sent; "+
			"if they may leave, change workspace.exclude in config.toml", top, some(bad))
	}

	tmp, err := os.MkdirTemp("", "rsap-index-")
	if err != nil {
		return nil, Errorf(CodeFailed, "%v", err)
	}
	defer os.RemoveAll(tmp)
	index := filepath.Join(tmp, "index")
	ir := repo{dir: top, env: []string{"GIT_INDEX_FILE=" + index}}
	if real, err := r.out(ctx, "rev-parse", "--path-format=absolute", "--git-path", "index"); err != nil || copyFile(real, index) != nil {
		if err := ir.run(ctx, nil, nil, "read-tree", "HEAD"); err != nil {
			return nil, err
		}
	}
	others, err := r.list(ctx, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	how := "-u"
	if o.Untracked {
		how = "-A"
	} else {
		s.Skipped = len(others)
	}
	if err := ir.run(ctx, nil, nil, "add", how, "--", "."); err != nil {
		return nil, err
	}
	changed, err := ir.list(ctx, "diff", "--cached", "--name-only", "--no-renames", "-z", "HEAD")
	if err != nil {
		return nil, err
	}
	if s.Excluded = o.Exclude.filter(changed); len(s.Excluded) > 0 {
		if err := ir.run(ctx, strings.NewReader(strings.Join(s.Excluded, "\x00")+"\x00"), nil, "update-index", "-z", "--force-remove", "--stdin"); err != nil {
			return nil, err
		}
	}
	s.Tip = s.Head
	if len(changed) > len(s.Excluded) || o.Always {
		tree, err := ir.out(ctx, "write-tree")
		if err != nil {
			return nil, err
		}
		// The same changes give the same commit: fetching twice does not make two.
		date, err := r.out(ctx, "show", "-s", "--format=%ct +0000", "HEAD")
		if err != nil {
			return nil, err
		}
		cr := repo{dir: top, env: []string{"GIT_AUTHOR_NAME=rsap", "GIT_AUTHOR_EMAIL=rsap@localhost", "GIT_COMMITTER_NAME=rsap",
			"GIT_COMMITTER_EMAIL=rsap@localhost", "GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}}
		if s.Tip, err = cr.out(ctx, "commit-tree", tree, "-p", s.Head, "-m", o.Message); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func rootCommit(ctx context.Context, r repo) (string, error) {
	roots, err := r.out(ctx, "rev-list", "--max-parents=0", "HEAD")
	if err != nil {
		return "", err
	}
	l := strings.Fields(roots)
	if len(l) == 0 {
		return "", Errorf(CodeNoRepo, "%s has no commit yet", r.dir)
	}
	return slices.Min(l), nil // any one, but always the same
}

// some shows the first few names of a list.
func some(names []string) string {
	if len(names) > 5 {
		return strings.Join(names[:5], ", ") + fmt.Sprintf(" and %d more", len(names)-5)
	}
	return strings.Join(names, ", ")
}

// Known returns those of commits that r has.
func known(ctx context.Context, r repo, commits []string) []string {
	var in strings.Builder
	for _, c := range commits {
		if ValidCommit(c) {
			in.WriteString(c + "^{commit}\n")
		}
	}
	if in.Len() == 0 {
		return nil
	}
	var b bytes.Buffer
	if r.run(ctx, strings.NewReader(in.String()), &b, "cat-file", "--batch-check=%(objectname)") != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(b.String(), "\n") {
		if ValidCommit(l) {
			out = append(out, l)
		}
	}
	return out
}

// ValidCommit reports whether s is a full object name.
func ValidCommit(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

const outRef = "refs/rsap/out/"

// Pack writes s.Tip and its history to file, without what comes with the commits in have. It returns the name of the
// ref in the pack, "" when there is nothing to send because have includes the tip. related: have and the repository
// share a commit.
func (s *Snapshot) Pack(ctx context.Context, file string, have []string, maxBytes int64) (ref string, related bool, err error) {
	have = known(ctx, s.r, have)
	args := append([]string{"rev-list", "-n", "1", s.Tip, "--not"}, have...)
	if left, err := s.r.out(ctx, args...); err != nil {
		return "", false, err
	} else if left == "" {
		return "", true, nil
	}
	name := outRef + Nonce()
	if err := s.r.run(ctx, nil, nil, "update-ref", name, s.Tip); err != nil {
		return "", false, err
	}
	defer func() { _ = s.r.run(context.WithoutCancel(ctx), nil, nil, "update-ref", "-d", name) }()
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", false, Errorf(CodeFailed, "%v", err)
	}
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lw := &limitWriter{w: f, left: maxBytes, over: cancel}
	args = append([]string{"bundle", "create", "--quiet", "-", name}, "--not")
	err = s.r.run(pctx, nil, lw, append(args, have...)...)
	if cerr := f.Close(); err == nil && cerr != nil {
		err = Errorf(CodeFailed, "%v", cerr)
	}
	if lw.hit {
		err = s.tooLarge(ctx, maxBytes)
	}
	if err != nil {
		_ = os.Remove(file)
		return "", false, err
	}
	return name, len(have) > 0, nil
}

func (s *Snapshot) tooLarge(ctx context.Context, maxBytes int64) error {
	type entry struct {
		name string
		size int64
	}
	var files []entry
	var total int64
	l, _ := s.r.list(ctx, "ls-tree", "-r", "-l", "-z", s.Tip)
	for _, e := range l {
		meta, name, ok := strings.Cut(e, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 {
			continue
		}
		n, _ := strconv.ParseInt(f[3], 10, 64)
		files = append(files, entry{name, n})
		total += n
	}
	sort.Slice(files, func(i, j int) bool { return files[i].size > files[j].size })
	var big []string
	for _, f := range files[:min(5, len(files))] {
		big = append(big, fmt.Sprintf("%s (%s)", f.name, Size(f.size)))
	}
	return Errorf(CodeTooLarge, "%s does not fit in workspace.max_bytes (%s): what has to be sent, history included, is larger. Its files take %s, the largest are %s",
		s.Top, Size(maxBytes), Size(total), strings.Join(big, ", "))
}

// Size prints a number of bytes.
func Size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

type limitWriter struct {
	w    io.Writer
	left int64
	hit  bool
	over func()
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		l.hit = true
		if l.over != nil {
			l.over()
		}
		return 0, errors.New("too large")
	}
	n, err := l.w.Write(p)
	l.left -= int64(n)
	return n, err
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o600)
}
