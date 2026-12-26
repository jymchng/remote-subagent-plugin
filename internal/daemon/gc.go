package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/workspace"
)

// Clean-up of what stopped sessions leave behind (PRD-26 P26-R5): the registry entry with its alias, Claude Code's job,
// and the directory, if RSAP made it. This file deletes directories, so all of these must hold for one:
//
//   - RSAP made it for this session, and wrote that down when it did (lifeRec.Dir, life.made). Nobody has named it with
//     --cwd since. A directory of a session from before 2.15 is therefore left alone.
//   - It is below the work root, and no step of the way there is a symbolic link.
//   - No other session works in it.
//   - It holds nothing that is not in another repository (workspace.Unsaved). Otherwise the session stays as it is, and
//     is named, so that `rsap fetch` and `rsap cp` can still get the work.
//   - It holds nothing that Git ignores (workspace.Ignored), such as a .env or a database: that is in no commit, and
//     `rsap fetch` does not bring it. Only `rsap gc --ignored` accepts the loss, and only of such files; the daily
//     clean-up never does.
//
// Transcripts are Claude Code's and are never touched.

// madeDir is told of a directory that RSAP has just made. fresh: for the next session that starts in it.
func (l *life) madeDir(dir string, fresh bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if fresh {
		l.fresh[dir] = true
		return
	}
	l.made[dir] = true
	l.save()
}

func (l *life) discarded(dir string) {
	l.mu.Lock()
	delete(l.fresh, dir)
	l.mu.Unlock()
}

func within(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && filepath.IsLocal(rel)
}

// claim finds the directory that RSAP made for a session in cwd, "" when somebody has named cwd. l.mu is held.
func (l *life) claim(cwd string, own bool) string {
	if cwd == "" {
		return ""
	}
	for dir := range l.fresh {
		if within(dir, cwd) {
			delete(l.fresh, dir)
			l.made[dir] = true
			return dir
		}
	}
	if own && l.made[cwd] {
		return cwd
	}
	for dir := range l.made {
		if within(dir, cwd) { // it is somebody's now
			delete(l.made, dir)
		}
	}
	return ""
}

// workDir is the directory to delete with the session, "" for none.
func (l *life) workDir(id entity.ID) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.recs[id]
	if r == nil || r.Keep || r.Dir == "" || !l.made[r.Dir] {
		return ""
	}
	return r.Dir
}

// ownPath opens the work root and gives the path of dir in it, if dir is a real directory below it.
func ownPath(work, dir string) (root *os.Root, rel string, err error) {
	rel, err = filepath.Rel(work, dir)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return nil, "", fmt.Errorf("%s is not below the work root %s", dir, work)
	}
	if root, err = os.OpenRoot(work); err != nil {
		return nil, "", err
	}
	at := ""
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		at = filepath.Join(at, part)
		st, err := root.Lstat(at)
		if err == nil && !st.IsDir() {
			err = fmt.Errorf("%s is not a directory", filepath.Join(work, at))
		}
		if err != nil {
			root.Close()
			return nil, "", err
		}
	}
	return root, rel, nil
}

// GCItem is one session that clean-up looked at.
type GCItem struct {
	ID        string    `json:"id"`
	Alias     string    `json:"alias,omitempty"`
	StoppedAt time.Time `json:"stopped_at"`
	Dir       string    `json:"dir,omitempty"`     // removed with it; of one that is kept, where the work is
	Why       string    `json:"why,omitempty"`     // it is kept
	Ignored   string    `json:"ignored,omitempty"` // removed: a file or directory that Git ignored, lost with it
}

// GCReply answers "gc". With DryRun, Removed is what would be removed.
type GCReply struct {
	OpError
	DryRun  bool     `json:"dry_run,omitempty"`
	Removed []GCItem `json:"removed"`
	Kept    []GCItem `json:"kept"`
}

func (l *life) gc(ctx context.Context, older time.Duration, dry, ignored bool) GCReply {
	out := GCReply{DryRun: dry, Removed: []GCItem{}, Kept: []GCItem{}}
	cut := l.now() - older.Milliseconds()
	gone := map[entity.ID]bool{}
	var old []entity.Entity
	for _, e := range l.d.Registry.Snapshot().All() {
		if stoppedSince(e, l.d.cfg.Machine, cut) {
			old = append(old, *e)
		}
	}
	slices.SortFunc(old, func(a, b entity.Entity) int { return strings.Compare(string(a.ID), string(b.ID)) })
	for _, e := range old {
		if ctx.Err() != nil {
			out.OpError = opErr("canceled", "%v", ctx.Err())
			return out
		}
		it := GCItem{ID: string(e.ID), Alias: e.Alias, StoppedAt: time.UnixMilli(e.UpdatedAt).UTC()}
		dir, lost, err := l.clean(ctx, e, cut, dry, ignored, gone)
		var k *keptErr
		switch {
		case errors.Is(err, errRunsAgain):
			continue
		case errors.As(err, &k):
			it.Dir, it.Why = k.dir, k.why
			out.Kept = append(out.Kept, it)
		case err != nil:
			it.Why = err.Error()
			out.Kept = append(out.Kept, it)
		default:
			it.Dir, it.Ignored = dir, lost
			gone[e.ID] = true
			out.Removed = append(out.Removed, it)
		}
		if !dry {
			ev := audit.Event{Op: audit.OpGC, ActorMachine: l.d.cfg.Machine, Target: it.ID, Alias: it.Alias, Detail: "removed " + firstNonEmpty(dir, "its entry only")}
			if lost != "" {
				ev.Detail += ", with files that Git ignored, such as " + lost
			}
			if err != nil {
				ev.Result, ev.Detail = audit.ResultRefused, "kept: "+it.Why
			}
			_ = l.d.Audit().Record(ev)
		}
	}
	return out
}

func stoppedSince(e *entity.Entity, machine string, cut int64) bool {
	return e.Machine == machine && e.Role == entity.RoleBG && e.Spawned() && e.MovedTo() == "" && e.UpdatedAt <= cut &&
		(e.Status == entity.StatusStopped || e.Status == entity.StatusOrphaned)
}

type keptErr struct{ dir, why string }

func (k *keptErr) Error() string { return k.why }

var errRunsAgain = errors.New("the session runs again")

// clean removes one session. gone are those that were (or, in a dry run, would be) removed before it. ignored: files
// that Git ignores may be lost, and lost names one.
func (l *life) clean(ctx context.Context, e entity.Entity, cut int64, dry, ignored bool, gone map[entity.ID]bool) (dir, lost string, err error) {
	sp := l.d.Spawner
	if !dry { // a message that comes now waits, and then finds the session or does not
		hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		release, err := sp.Hold(hctx, e.ID)
		cancel()
		if err != nil {
			return "", "", errRunsAgain
		}
		defer release()
	}
	if cur, ok := l.d.Registry.Get(e.ID); !ok || !stoppedSince(cur, l.d.cfg.Machine, cut) || sp.Alive(e.ID) {
		return "", "", errRunsAgain
	}
	if dir = l.workDir(e.ID); dir != "" {
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			dir = ""
		} else if l.shared(dir, e.ID, gone) {
			dir = "" // the last session in it takes it along
		}
	}
	if dir != "" {
		root, _, err := ownPath(l.d.cfg.WorkDir, dir)
		if err != nil {
			return "", "", &keptErr{dir, err.Error()}
		}
		root.Close()
		if why := workspace.Unsaved(ctx, dir); why != "" {
			return "", "", &keptErr{dir, why}
		}
	}
	// `claude rm` deletes the worktree that Claude Code made for the session. In a repository of the user that is no
	// directory of ours, but it may be the only place of some commits.
	wt := ""
	if d := sp.Dir(e); e.With() == "" && d != e.Cwd && (dir == "" || !within(dir, d)) {
		if wt = d; workspaceExists(d) {
			if why := workspace.UnsavedWorktree(ctx, d); why != "" {
				return "", "", &keptErr{d, "in its worktree: " + why}
			}
		}
	}
	for _, x := range []struct {
		dir string
		in  func(context.Context, string) (string, error)
	}{{dir, workspace.Ignored}, {wt, workspace.IgnoredWorktree}} {
		if x.dir == "" || x.dir == wt && !workspaceExists(wt) {
			continue
		}
		name, err := x.in(ctx, x.dir)
		switch {
		case err != nil:
			return "", "", &keptErr{x.dir, "it is not known which files Git ignores: " + err.Error()}
		case name != "" && !ignored:
			return "", "", &keptErr{x.dir, "it has files that Git ignores and no other place has, such as " + name + " (rsap gc --ignored deletes them)"}
		case name != "":
			lost = firstNonEmpty(lost, name)
		}
	}
	if dry {
		return dir, lost, nil
	}
	left := ""
	if e.With() == "" {
		left = sp.Forget(ctx, e.ID)
	}
	if left != "" && (dir == "" || !within(dir, left)) {
		return "", "", &keptErr{firstNonEmpty(wt, left), "Claude Code keeps its worktree, because of changes that are not committed"}
	}
	if dir != "" {
		root, rel, err := ownPath(l.d.cfg.WorkDir, dir)
		if err != nil {
			return "", "", &keptErr{dir, err.Error()}
		}
		defer root.Close()
		if err := root.RemoveAll(rel); err != nil {
			return "", "", &keptErr{dir, "it cannot be deleted: " + err.Error()}
		}
		if up := filepath.Dir(rel); up != "." && !l.shared(filepath.Join(l.d.cfg.WorkDir, up), e.ID, gone) {
			_ = root.Remove(up) // the directory of the alias, when nothing else is in it
		}
		l.mu.Lock()
		delete(l.made, dir)
		l.mu.Unlock()
		if left != "" { // its worktree was in there and is gone
			_ = sp.Forget(ctx, e.ID)
		}
	}
	if err := sp.Drop(e.ID); err != nil {
		return "", "", err
	}
	l.d.notify.stopped(e.ID)
	l.forget(e.ID)
	return dir, lost, nil
}

func workspaceExists(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

// shared: another session works in dir.
func (l *life) shared(dir string, but entity.ID, gone map[entity.ID]bool) bool {
	for _, e := range l.d.Registry.Snapshot().All() {
		if e.ID != but && !gone[e.ID] && e.Machine == l.d.cfg.Machine && e.Cwd != "" && within(dir, e.Cwd) {
			return true
		}
	}
	return false
}

const gcDefault = 7 * 24 * time.Hour

func (d *Daemon) gcOp(ctx context.Context, older string, dry, ignored bool) GCReply {
	t := gcDefault
	if older != "" {
		var err error
		if t, err = entity.ParseSpan(older); err != nil {
			return GCReply{OpError: opErr("bad_request", "--older-than: %v", err)}
		}
	}
	return d.life.gc(ctx, t, dry, ignored)
}

const gcEvery = 24 * time.Hour

// dailyGC starts the clean-up that session.gc_after asks for.
func (l *life) dailyGC() {
	after := l.d.settingSpan("session.gc_after")
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if after <= 0 || now-l.lastGC < gcEvery.Milliseconds() {
		return
	}
	l.lastGC = now
	l.save()
	l.d.goRun(func() {
		r := l.gc(l.d.ctx, after, false, false)
		if len(r.Removed)+len(r.Kept) > 0 {
			l.d.log.Info("clean-up of stopped sessions", "removed", len(r.Removed), "kept", len(r.Kept))
		}
		for _, k := range r.Kept {
			l.d.log.Warn("a stopped session is kept: its work is nowhere else", "id", k.ID, "alias", k.Alias, "dir", k.Dir, "why", k.Why)
		}
	})
}
