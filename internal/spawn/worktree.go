package spawn

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
)

// A session with a worktree works on its own branch in its own checkout, so several can change one repository at the
// same time (PRD-36). The worktree outlives the session: what it holds is the result.

var baseRe = lazyre.New(`^[A-Za-z0-9@][A-Za-z0-9._/@{}^~+-]{0,199}$`)

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// addWorktree makes branch rsap/<alias> from base and checks it out under the repository's .claude/worktrees. dir is
// the directory in it that corresponds to cwd. undo removes both again.
func addWorktree(ctx context.Context, cwd, base, alias string) (dir, branch string, undo func(), err error) {
	fail := func(format string, a ...any) (string, string, func(), error) {
		return "", "", nil, newErr(CodeBadRequest, format, a...)
	}
	if !baseRe.MatchString(base) {
		return fail("--worktree %q is not a branch or commit, such as main or HEAD", base)
	}
	top, err := git(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return fail("--worktree needs a Git repository, and %s is not in one: %s", cwd, firstLine(top))
	}
	root := top
	if common, err := git(ctx, cwd, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil && filepath.Base(common) == ".git" {
		root = filepath.Dir(common) // cwd may itself be in a worktree: put the new one beside it, not inside
	}
	commit, err := git(ctx, cwd, "rev-parse", "--verify", "--quiet", "--end-of-options", base+"^{commit}")
	if err != nil || commit == "" {
		return fail("--worktree: %s has no branch or commit %q", root, base)
	}
	parent := filepath.Join(root, worktreeDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", "", nil, wrapErr(CodeSpawnFailed, err, "--worktree: %v", err)
	}
	if ig := filepath.Join(parent, ".gitignore"); !exists(ig) {
		_ = os.WriteFile(ig, []byte("*\n"), 0o644) // keeps the worktrees out of the repository's own status
	}
	name := alias
	if _, err := git(ctx, root, "show-ref", "--verify", "--quiet", "refs/heads/rsap/"+name); err == nil || exists(filepath.Join(parent, name)) {
		name += "-" + randHex(2) // an earlier session of this name left its work
	}
	path := filepath.Join(parent, name)
	branch = "rsap/" + name
	if out, err := git(ctx, root, "worktree", "add", "--quiet", "-b", branch, path, commit); err != nil {
		return "", "", nil, newErr(CodeSpawnFailed, "git worktree add: %s", firstLine(out))
	}
	undo = func() {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = git(c, root, "worktree", "remove", "--force", path)
		_, _ = git(c, root, "branch", "-D", branch)
	}
	dir = path
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		if rel, err := filepath.Rel(top, real); err == nil && !strings.HasPrefix(rel, "..") {
			if st, err := os.Stat(filepath.Join(path, rel)); err == nil && st.IsDir() {
				dir = filepath.Join(path, rel)
			}
		}
	}
	return dir, branch, undo, nil
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }
