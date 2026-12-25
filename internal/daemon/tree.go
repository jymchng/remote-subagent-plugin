package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/workspace"
)

// Nested spawning (PRD-29): a session that RSAP started may start others only when its own start allowed it, and a tree
// can grow only so far. The machine of the caller checks, and the machine that runs the new session checks again with
// its own copy of the registry.

// TreeLimits bound a spawn tree. Live and Total count the sessions that spawned sessions started: what a foreground
// session starts itself is as unlimited as before.
type TreeLimits struct {
	Depth int // of the deepest session; default 3
	Live  int // running at once, default 16
	Total int // over the tree's life, default 64
}

func (l TreeLimits) orDefaults() TreeLimits {
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&l.Depth, 3)
	def(&l.Live, 16)
	def(&l.Total, 64)
	return l
}

type treeState struct {
	mu      sync.Mutex
	pending map[*pendingSpawn]bool
	started map[entity.ID]int  // sessions each session of this machine has started; Entity.Started is the copy others see
	closing map[entity.ID]bool // `stop --tree` is at work below these
}

type pendingSpawn struct {
	root  entity.ID
	alias string
}

const (
	codeTreeBudget = "tree_budget"
	callerWait     = 3 * time.Second // for the registry to bring a caller that is new itself
)

// admit places a new session under parent ("" for the operator) or refuses it. own: parent is a session of this machine
// and this is the caller's check. nested: the caller's machine says that parent was started by RSAP. done ends the
// reservation.
func (d *Daemon) admit(ctx context.Context, parent entity.ID, alias string, allow int, nested, own bool) (t entity.Tree, done func(bool), err error) {
	t, all, err := d.admitAll(ctx, parent, []string{alias}, allow, nested, own)
	if err != nil {
		return t, nil, err
	}
	return t, all[0], nil
}

// admitAll is admit for several sessions: all of them get their place, or none does. done has one function for each.
func (d *Daemon) admitAll(ctx context.Context, parent entity.ID, aliases []string, allow int, nested, own bool) (t entity.Tree, done []func(bool), err error) {
	refuse := func(code, format string, a ...any) (entity.Tree, []func(bool), error) {
		return entity.Tree{}, nil, &codedErr{code, fmt.Sprintf(format, a...)}
	}
	lim := d.cfg.Tree.orDefaults()
	if allow < 0 {
		return refuse("bad_request", "--allow-spawn must be 0 or more")
	}
	if allow > 0 && d.cfg.Guest != nil {
		return refuse("bad_request", "%s is reached over SSH and has no RSAP plugin, so a session there cannot start others: leave out --allow-spawn", d.cfg.Machine)
	}
	t = entity.Tree{Depth: 1, Grant: allow}
	var p *entity.Entity
	if parent != "" {
		var ok bool
		for end := time.Now().Add(callerWait); ; time.Sleep(50 * time.Millisecond) {
			if p, ok = d.Registry.Snapshot().Follow(parent); ok || !nested || ctx.Err() != nil || time.Now().After(end) {
				break
			}
		}
		switch {
		case !ok && nested:
			return refuse(hook.CodeCallerUnknown, "%s does not know the calling session %s yet; try again in a few seconds", d.cfg.Machine, parent)
		case !ok:
			t.Root, p = parent, nil // a foreground session that is newer than our copy of the registry
		default:
			t.Root, t.Depth = d.nowID(p.TreeRoot()), p.TreeDepth()+1
		}
	}
	if p != nil && p.Spawned() {
		if p.Grant <= 0 {
			return refuse(hook.CodeDepth, "%s was itself started by RSAP, without the right to start others (--allow-spawn)", p.ID)
		}
		if allow >= p.Grant {
			return refuse(hook.CodeDepth, "%s may start %d level(s) of sessions, so it can pass on --allow-spawn %d at most", p.ID, p.Grant, p.Grant-1)
		}
	}
	if t.Depth+allow > lim.Depth {
		return refuse(hook.CodeDepth, "sessions can be at most %d levels deep on %s (spawn.max_depth), and this one would be at level %d with %d below it", lim.Depth, d.cfg.Machine, t.Depth, allow)
	}
	if t.Depth < 2 {
		for range aliases {
			done = append(done, func(bool) {})
		}
		return t, done, nil
	}

	s := &d.tree
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending, s.started, s.closing = map[*pendingSpawn]bool{}, map[entity.ID]int{}, map[entity.ID]bool{}
	}
	if s.closing[t.Root] || s.closing[parent] {
		return refuse("tree_stopping", "this tree of sessions is being stopped")
	}
	// One snapshot for all of it: a spawn that registers meanwhile must be seen as pending or as registered, not as neither.
	live, known, total := 0, 0, 0
	registered := map[string]bool{}
	for _, e := range d.Registry.Snapshot().All() {
		registered[e.Alias] = true
		if !e.Spawned() || d.nowID(e.TreeRoot()) != t.Root {
			continue
		}
		total += max(e.Started, s.started[e.ID])
		if e.TreeDepth() < 2 {
			continue
		}
		known++
		if e.Status != entity.StatusStopped && e.Status != entity.StatusOrphaned {
			live++
		}
	}
	for ps := range s.pending {
		if ps.root != t.Root {
			continue
		}
		total++
		if !registered[ps.alias] { // else it is counted already
			live++
			known++
		}
	}
	if n := len(aliases); n > 1 && (live+n > lim.Live || max(total, known)+n > lim.Total) {
		return refuse(codeTreeBudget, "%d more sessions are too many for this tree: %d run of at most %d (spawn.max_tree), and it has started %d of at most %d (spawn.max_tree_total)",
			n, live, lim.Live, max(total, known), lim.Total)
	}
	if live >= lim.Live {
		return refuse(codeTreeBudget, "this tree already has %d running sessions, the limit (spawn.max_tree): wait for some to finish and stop them, or do the rest here", live)
	}
	if n := max(total, known); n >= lim.Total {
		return refuse(codeTreeBudget, "this tree has started %d sessions, the limit over its life (spawn.max_tree_total): do the rest here", n)
	}
	for _, alias := range aliases {
		ps := &pendingSpawn{t.Root, alias}
		s.pending[ps] = true
		done = append(done, d.admitted(ps, parent, own))
	}
	return t, done, nil
}

// admitted returns the function that ends a reservation.
func (d *Daemon) admitted(ps *pendingSpawn, parent entity.ID, own bool) func(started bool) {
	s := &d.tree
	var once sync.Once
	return func(started bool) {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.pending, ps)
			if !started || !own {
				return
			}
			cur, ok := d.Registry.Get(parent)
			if !ok {
				return
			}
			n := max(cur.Started, s.started[parent]) + 1
			s.started[parent] = n
			_ = d.Registry.Update(parent, func(e *entity.Entity) { e.Started = n })
		})
	}
}

// admitRemote is the second check, on the machine that is to run the session.
func (d *Daemon) admitRemote(ctx context.Context, req meshproto.SpawnRequest) (entity.Tree, func(bool), error) {
	return d.admit(ctx, req.Parent, entity.StripLabel(req.Alias), req.AllowSpawn, req.Nested, false)
}

func treeRoot(t entity.Tree, self entity.ID) string {
	switch {
	case treeDepth(t) == 0:
		return ""
	case t.Root == "":
		return string(self)
	}
	return string(t.Root)
}

// treeDepth is 0 for a plain spawn, which the records leave out.
func treeDepth(t entity.Tree) int {
	if t.Depth > 1 || t.Grant > 0 {
		return t.Depth
	}
	return 0
}

// grantSettings writes the settings file of a session that may start `grant` further levels: the operator's own, plus
// RSAP_SPAWN_DEPTH. --settings is the one way to a session's hooks that Claude Code keeps through a resume; the
// environment of `claude --bg` is that of its background service.
// In a repository that was copied for it (--repo, or a move), a session works in place: Claude Code would otherwise have it
// make a worktree of its own before the first edit, as every background session in a repository.
func (d *Daemon) grantSettings(grant int, cwd string) string {
	base := map[string]any{}
	if d.cfg.SettingsFile != "" {
		b, err := os.ReadFile(d.cfg.SettingsFile)
		if err != nil || json.Unmarshal(b, &base) != nil {
			return ""
		}
	}
	env, _ := base["env"].(map[string]any)
	if env == nil {
		env = map[string]any{}
	}
	env[hook.SpawnDepthEnv] = strconv.Itoa(grant)
	base["env"] = env
	name := fmt.Sprintf("claude-settings.spawn-%d.json", grant)
	if workspace.IsCopy(cwd) {
		wt, _ := base["worktree"].(map[string]any)
		if wt == nil {
			wt = map[string]any{}
		}
		wt["bgIsolation"] = "none"
		base["worktree"] = wt
		name = fmt.Sprintf("claude-settings.spawn-%d-copy.json", grant)
	}
	b, err := json.Marshal(base)
	if err != nil {
		return ""
	}
	path := filepath.Join(d.cfg.Home, name)
	d.tree.mu.Lock()
	defer d.tree.mu.Unlock()
	if old, err := os.ReadFile(path); err == nil && string(old) == string(b) {
		return path
	}
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		d.log.Warn("cannot write session settings", "err", err)
		return ""
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		d.log.Warn("cannot write session settings", "err", err)
		return ""
	}
	return path
}

// nowID is the ID a session has now, for one that may have moved to another machine since id was written down.
func (d *Daemon) nowID(id entity.ID) entity.ID {
	if e, ok := d.Registry.Snapshot().Follow(id); ok {
		return e.ID
	}
	return id
}

// below lists the running sessions under top, the deepest first.
func (d *Daemon) below(top entity.ID) []entity.Entity {
	all := d.Registry.Snapshot().All()
	in := map[entity.ID]bool{top: true}
	for grown := true; grown; {
		grown = false
		for _, e := range all {
			// The parent of a session may be gone; the root's ID is still in it.
			if !in[e.ID] && e.Spawned() && (in[d.nowID(e.Parent)] || d.nowID(e.TreeRoot()) == top) {
				in[e.ID], grown = true, true
			}
		}
	}
	var out []entity.Entity
	for _, e := range all {
		if in[e.ID] && e.ID != top && e.Role == entity.RoleBG && e.Status != entity.StatusStopped && e.Status != entity.StatusOrphaned {
			out = append(out, *e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := out[i].TreeDepth(), out[j].TreeDepth(); a != b {
			return a > b
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// stopTree stops a session and every session below it, leaves first (P29-R5). A foreground session itself is left alone.
func (d *Daemon) stopTree(ctx context.Context, addr string, dry bool) StopReply {
	r := d.stop(ctx, addr, true)
	switch r.Code {
	case "":
	case "foreground_session":
		r.Code, r.Error = "", ""
	default:
		return r
	}
	top := entity.ID(r.ID)
	self := r.Role == string(entity.RoleBG) && r.Result == "would_stop"
	if dry {
		for _, e := range d.below(top) {
			r.Tree = append(r.Tree, d.stop(ctx, string(e.ID), true))
		}
		if self {
			r.Tree = append(r.Tree, StopReply{Result: r.Result, ID: r.ID, Alias: r.Alias, Role: r.Role, Label: r.Label, Status: r.Status})
		}
		return r
	}
	s := &d.tree
	s.mu.Lock()
	if s.pending == nil {
		s.pending, s.started, s.closing = map[*pendingSpawn]bool{}, map[entity.ID]int{}, map[entity.ID]bool{}
	}
	s.closing[top] = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.closing, top); s.mu.Unlock() }()

	failed := map[string]bool{}
	stopAll := func(list []entity.Entity) int {
		r.Tree = append(r.Tree, d.stopAll(ctx, list, failed)...)
		return len(list)
	}
	// A session that was just starting others, here or on another machine, may have added some meanwhile: look again
	// until a pass finds nothing.
	for round := range 5 {
		n := stopAll(d.below(top))
		if round == 0 && self {
			if e, ok := d.Registry.Get(top); ok {
				n += stopAll([]entity.Entity{*e})
			}
		}
		if n == 0 {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(300 * time.Millisecond):
		}
	}
	if len(failed) > 0 {
		r.Code, r.Error = "tree_partly_stopped", fmt.Sprintf("%d session(s) could not be stopped", len(failed))
		return r
	}
	r.Result = "stopped"
	return r
}
