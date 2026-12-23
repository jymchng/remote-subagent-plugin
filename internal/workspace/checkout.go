package workspace

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
)

// Cache keeps the history of the repositories that were handed to this machine, one bare repository per first commit,
// so the next hand-off sends only what is new (P25-R2).
type Cache struct {
	Dir string // <RSAP_HOME>/workspaces

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func (c *Cache) lock(root string) func() {
	c.mu.Lock()
	if c.locks == nil {
		c.locks = map[string]*sync.Mutex{}
	}
	l := c.locks[root]
	if l == nil {
		l = &sync.Mutex{}
		c.locks[root] = l
	}
	c.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (c *Cache) path(root string) string { return filepath.Join(c.Dir, root+".git") }

const maxHave = 256

// Have are the commits the cache holds of the repository that starts with root.
func (c *Cache) Have(ctx context.Context, root string) []string {
	if !ValidCommit(root) {
		return nil
	}
	if _, err := os.Stat(c.path(root)); err != nil {
		return nil
	}
	return tips(ctx, repo{dir: c.path(root)}, "refs/rsap/keep")
}

func tips(ctx context.Context, r repo, under ...string) []string {
	out, _ := r.out(ctx, append([]string{"for-each-ref", "--sort=-committerdate", "--count=" + strconv.Itoa(maxHave), "--format=%(objectname)"}, under...)...)
	return strings.Fields(out)
}

// Handoff says what a pack holds and where it goes.
type Handoff struct {
	Root   string `json:"root"`
	Head   string `json:"head"`
	Tip    string `json:"tip"`
	Ref    string `json:"ref"`
	Name   string `json:"name"`   // of the new directory
	Sub    string `json:"sub"`    // the directory in it to work in
	Branch string `json:"branch"` // to check out; "": a detached HEAD
	User   string `json:"user,omitempty"`
	Email  string `json:"email,omitempty"`
	Caller string `json:"caller,omitempty"`
}

// Checkout is a repository that was made from a pack.
type Checkout struct {
	Top string `json:"top"`
	Cwd string `json:"cwd"`
}

const marker = "rsap-workspace" // in .git of every repository made here

var nameRe = lazyre.New(`[^A-Za-z0-9._-]+`)

func cleanName(s string) string {
	s = strings.TrimLeft(nameRe.ReplaceAllString(s, "-"), ".-")
	if len(s) > 64 {
		s = s[:64]
	}
	if s == "" {
		return "workspace"
	}
	return s
}

// NewDir makes a directory name under parent, or one like it when that exists.
func NewDir(parent, name string) (string, error) {
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", Errorf(CodeFailed, "%v", err)
	}
	name = cleanName(name)
	for n := name; ; n = name + "-" + Nonce()[:4] {
		dir := filepath.Join(parent, n)
		err := os.Mkdir(dir, 0o755)
		if err == nil {
			return dir, nil
		}
		if !os.IsExist(err) {
			return "", Errorf(CodeFailed, "%v", err)
		}
	}
}

// Unpack makes a repository under parent from pack: h.Head checked out, with the changes up to h.Tip uncommitted.
func (c *Cache) Unpack(ctx context.Context, pack, parent string, h Handoff) (out Checkout, err error) {
	if err := HaveGit(); err != nil {
		return out, err
	}
	if !ValidCommit(h.Root) || !ValidCommit(h.Head) || !ValidCommit(h.Tip) || !strings.HasPrefix(h.Ref, outRef) || strings.ContainsAny(h.Ref, ":*? ") {
		return out, Errorf(CodeBadRequest, "malformed hand-off")
	}
	if h.Sub == "" {
		h.Sub = "."
	}
	if !filepath.IsLocal(h.Sub) {
		return out, Errorf(CodeBadPath, "%q is not a directory of the repository", h.Sub)
	}
	defer c.lock(h.Root)()
	bare := repo{dir: c.path(h.Root)}
	format := "--object-format=sha1"
	if len(h.Tip) == 64 {
		format = "--object-format=sha256"
	}
	if _, err := os.Stat(filepath.Join(bare.dir, "HEAD")); err != nil {
		if err := os.MkdirAll(bare.dir, 0o700); err != nil {
			return out, Errorf(CodeFailed, "%v", err)
		}
		if err := bare.run(ctx, nil, nil, "init", "--quiet", "--bare", format, "."); err != nil {
			return out, err
		}
	}
	in := "refs/rsap/in/" + Nonce()
	if err := bare.run(ctx, nil, nil, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", pack, h.Ref+":"+in); err != nil {
		return out, err
	}
	defer func() { _ = bare.run(context.WithoutCancel(ctx), nil, nil, "update-ref", "-d", in) }()
	if got, err := bare.out(ctx, "rev-parse", in); err != nil || got != h.Tip {
		return out, Errorf(CodeTransfer, "the pack holds %s, not %s", got, h.Tip)
	}
	if h.Tip != h.Head {
		if got, err := bare.out(ctx, "rev-parse", in+"^"); err != nil || got != h.Head {
			return out, Errorf(CodeTransfer, "the pack does not build on %s", h.Head)
		}
	}
	if err := bare.run(ctx, nil, nil, "update-ref", "refs/rsap/keep/"+h.Head, h.Head); err != nil {
		return out, err
	}
	now := time.Now()
	_ = os.Chtimes(bare.dir, now, now) // for Trim

	top, err := NewDir(parent, h.Name)
	if err != nil {
		return out, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(top)
		}
	}()
	w := repo{dir: top}
	steps := [][]string{
		{"init", "--quiet", format, "."},
		{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", bare.dir, in + ":refs/rsap/snapshot"},
	}
	if h.Branch != "" {
		if w.run(ctx, nil, nil, "check-ref-format", "--branch", h.Branch) != nil {
			return out, Errorf(CodeBadRequest, "%q is not a branch name", h.Branch)
		}
		steps = append(steps, []string{"update-ref", "refs/heads/" + h.Branch, h.Head}, []string{"symbolic-ref", "HEAD", "refs/heads/" + h.Branch})
	} else {
		steps = append(steps, []string{"update-ref", "--no-deref", "HEAD", h.Head})
	}
	steps = append(steps,
		[]string{"read-tree", "--reset", "-u", "refs/rsap/snapshot"},
		[]string{"reset", "--quiet", "--mixed", "HEAD"},
		[]string{"update-ref", "-d", "refs/rsap/snapshot"})
	for _, s := range steps {
		if err := w.run(ctx, nil, nil, s...); err != nil {
			return out, err
		}
	}
	if e, _ := w.out(ctx, "config", "user.email"); e == "" && h.Email != "" { // so that the session can commit
		_ = w.run(ctx, nil, nil, "config", "user.email", h.Email)
		_ = w.run(ctx, nil, nil, "config", "user.name", firstOf(h.User, h.Email))
	}
	b, _ := json.Marshal(h)
	if err := os.WriteFile(filepath.Join(top, ".git", marker), b, 0o600); err != nil {
		return out, Errorf(CodeFailed, "%v", err)
	}
	out = Checkout{Top: top, Cwd: top}
	if h.Sub != "." {
		if cwd := filepath.Join(top, h.Sub); isDir(cwd) { // it may hold only files that were not sent
			out.Cwd = cwd
		}
	}
	return out, nil
}

func firstOf(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func isDir(p string) bool { st, err := os.Lstat(p); return err == nil && st.IsDir() }

// Discard removes a repository that Unpack made under parent, after the session for it could not start.
func Discard(parent, top string) error {
	rel, err := filepath.Rel(parent, top)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return Errorf(CodeBadPath, "%s is not a hand-off", top)
	}
	if _, err := os.Lstat(filepath.Join(top, ".git", marker)); err != nil {
		return Errorf(CodeBadPath, "%s is not a hand-off", top)
	}
	if err := os.RemoveAll(top); err != nil {
		return Errorf(CodeFailed, "%v", err)
	}
	_ = os.Remove(filepath.Dir(top)) // the session's directory, when nothing else is in it
	return nil
}

// IsCopy reports whether dir is in a repository that Unpack made: one that is there for a single session.
func IsCopy(dir string) bool {
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			_, err := os.Lstat(filepath.Join(dir, ".git", marker))
			return err == nil
		}
		up := filepath.Dir(dir)
		if up == dir {
			return false
		}
		dir = up
	}
}

// Trim deletes the repositories used longest ago until the cache fits in limit bytes.
func (c *Cache) Trim(limit int64) {
	type item struct {
		root string
		size int64
		at   time.Time
	}
	var all []item
	var total int64
	dirs, _ := filepath.Glob(filepath.Join(c.Dir, "*.git"))
	for _, d := range dirs {
		st, err := os.Stat(d)
		if err != nil {
			continue
		}
		it := item{root: strings.TrimSuffix(filepath.Base(d), ".git"), at: st.ModTime(), size: diskUse(d)}
		all, total = append(all, it), total+it.size
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for _, it := range all {
		if total <= limit {
			return
		}
		unlock := c.lock(it.root)
		if os.RemoveAll(c.path(it.root)) == nil {
			total -= it.size
		}
		unlock()
	}
}

func diskUse(dir string) (n int64) {
	_ = filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if fi, err := e.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// --- bringing work back --------------------------------------------------------------------------

// FetchHave are the commits of the repository at dir, for the other side to leave out.
func FetchHave(ctx context.Context, dir string) (top string, have []string, err error) {
	if err := HaveGit(); err != nil {
		return "", nil, err
	}
	top, err = repo{dir: dir}.out(ctx, "rev-parse", "--show-toplevel")
	if err != nil || top == "" {
		return "", nil, Errorf(CodeNoRepo, "%s is not in the working tree of a Git repository", dir)
	}
	r := repo{dir: top}
	if head, err := r.out(ctx, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		have = append(have, head)
	}
	return top, append(have, tips(ctx, r, "refs/heads", "refs/remotes", "refs/tags", "refs/rsap/fetched")...), nil
}

// Fetched is what Import did.
type Fetched struct {
	Branch  string `json:"branch"`
	Commit  string `json:"commit"`
	Commits int    `json:"commits"` // that are not on the branch checked out here
	Changed bool   `json:"changed"` // the branch was made or moved
}

// Import makes branch point at tip, taken from pack ("": the repository has it already). Only that branch changes. It
// refuses when the branch has commits that did not come from an earlier Import, or is checked out.
func Import(ctx context.Context, top, pack, ref, tip, branch string) (out Fetched, err error) {
	r := repo{dir: top}
	if !ValidCommit(tip) || pack != "" && (!strings.HasPrefix(ref, outRef) || strings.ContainsAny(ref, ":*? ")) {
		return out, Errorf(CodeBadRequest, "malformed answer")
	}
	if strings.HasPrefix(branch, "-") || r.run(ctx, nil, nil, "check-ref-format", "--branch", branch) != nil {
		return out, Errorf(CodeBadRequest, "%q is not a branch name", branch)
	}
	full, last := "refs/heads/"+branch, "refs/rsap/fetched/"+branch
	if pack != "" {
		in := "refs/rsap/in/" + Nonce()
		if err := r.run(ctx, nil, nil, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", pack, ref+":"+in); err != nil {
			return out, err
		}
		defer func() { _ = r.run(context.WithoutCancel(ctx), nil, nil, "update-ref", "-d", in) }()
		if got, err := r.out(ctx, "rev-parse", in); err != nil || got != tip {
			return out, Errorf(CodeTransfer, "the pack holds %s, not %s", got, tip)
		}
	}
	out = Fetched{Branch: branch, Commit: tip}
	old, _ := r.out(ctx, "rev-parse", "--verify", "--quiet", full)
	if old != tip {
		if where := checkedOut(ctx, r, full); where != "" {
			return out, Errorf(CodeConflict, "branch %s is checked out in %s, which is left alone: use --branch NAME to put the work on another branch", branch, where)
		}
		if old != "" {
			prev, _ := r.out(ctx, "rev-parse", "--verify", "--quiet", last)
			if old != prev && r.run(ctx, nil, nil, "merge-base", "--is-ancestor", old, tip) != nil {
				return out, Errorf(CodeConflict, "branch %s here has commits that the session does not have: use --branch NAME to put the work on another branch", branch)
			}
		}
		if err := r.run(ctx, nil, nil, "update-ref", "-m", "rsap fetch", full, tip, firstOf(old, strings.Repeat("0", len(tip)))); err != nil {
			return out, err
		}
		out.Changed = true
	}
	if err := r.run(ctx, nil, nil, "update-ref", last, tip); err != nil {
		return out, err
	}
	if n, err := r.out(ctx, "rev-list", "--count", tip, "--not", "HEAD"); err == nil {
		for _, c := range n {
			out.Commits = out.Commits*10 + int(c-'0')
		}
	}
	return out, nil
}

func checkedOut(ctx context.Context, r repo, ref string) string {
	l, _ := r.out(ctx, "worktree", "list", "--porcelain")
	where := ""
	for _, line := range strings.Split(l, "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			where = p
		}
		if line == "branch "+ref {
			return where
		}
	}
	return ""
}
