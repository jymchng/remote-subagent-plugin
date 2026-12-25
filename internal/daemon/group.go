package daemon

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// Groups (PRD-30): `rsap group`, and what result, wait and stop do with @group:<name>. What a group is, is in
// registry/groups.go.

const groupPrefix = "@group:"

// isPath tells the path of a socket from the other forms of an address.
func isPath(addr string) bool { return strings.HasPrefix(addr, "/") || strings.HasPrefix(addr, "~/") }

// IsGroup reports whether addr is the address of a group.
func IsGroup(addr string) bool { _, ok := groupOf(addr); return ok }

// groupOf is the name in the address of a group: @group:x, group:x or its socket.
func groupOf(addr string) (name string, ok bool) {
	addr = strings.TrimPrefix(addr, "uds:")
	if isPath(addr) {
		addr = strings.TrimSuffix(filepath.Base(addr), ".sock")
	}
	return strings.CutPrefix(strings.TrimPrefix(addr, "@"), "group:")
}

// GroupMember is a session of a group.
type GroupMember struct {
	ID     string `json:"id"`
	Alias  string `json:"alias,omitempty"`
	Role   string `json:"role"`
	Status string `json:"status"`
}

// GroupInfo describes a group.
type GroupInfo struct {
	Name     string        `json:"name"`
	Address  string        `json:"address"`
	Members  []GroupMember `json:"members"`
	Starting []string      `json:"starting,omitempty"` // aliases of sessions that were asked for and are not known to run
}

// GroupReply answers the "group" op.
type GroupReply struct {
	OpError
	Groups []GroupInfo `json:"groups"`
}

func (d *Daemon) groupInfo(v registry.GroupView) GroupInfo {
	d.Peers.Ensure(entity.Entity{}) // the answer names the socket of the group, which may be new
	g := GroupInfo{Name: v.Name, Address: "uds:" + d.Peers.GroupSocket(v.Name), Members: []GroupMember{}, Starting: v.Starting}
	for _, e := range byAlias(v.Members) {
		g.Members = append(g.Members, GroupMember{ID: string(e.ID), Alias: e.Alias, Role: string(e.Role), Status: string(e.Status)})
	}
	return g
}

// byAlias puts x-2 before x-10.
func byAlias(l []*entity.Entity) []*entity.Entity {
	return slices.SortedFunc(slices.Values(l), func(a, b *entity.Entity) int {
		return cmp.Or(cmp.Compare(len(a.Alias), len(b.Alias)), cmp.Compare(a.Alias, b.Alias), cmp.Compare(a.ID, b.ID))
	})
}

func noGroup(name string) OpError {
	return opErr("not_found", "no group %s (see `rsap group ls`)", name)
}

func (d *Daemon) groupOp(sub, group string, addrs []string) (r GroupReply) {
	name := group
	if n, ok := groupOf(group); ok {
		name = n
	}
	snap := d.Registry.Snapshot()
	v, ok := snap.Group(name)
	switch sub {
	case "ls":
		if group == "" {
			for _, v := range snap.Groups() {
				r.Groups = append(r.Groups, d.groupInfo(v))
			}
			return r
		}
	case "add":
		if err := entity.ValidAlias(name); err != nil {
			r.OpError = opErr("bad_request", "%q cannot be the name of a group: use 1-32 lowercase letters, digits, '-' or '_', starting with a letter or digit, and not rsap or all", name)
			return r
		}
		ok = true
	case "rm":
	default:
		r.OpError = opErr("bad_request", "unknown group command %q: use ls, add or rm", sub)
		return r
	}
	if !ok {
		r.OpError = noGroup(name)
		return r
	}
	var keys []string
	for _, a := range addrs {
		dest, found := d.resolve(a)
		e, known := d.Registry.Get(entity.ID(dest))
		switch {
		case found && known && e.Role != entity.RoleExt:
			keys = append(keys, dest)
		case sub == "rm" && slices.Contains(v.Starting, strings.TrimPrefix(a, "@")):
			keys = append(keys, strings.TrimPrefix(a, "@"))
		default:
			r.OpError = opErr("not_found", "no session matches %q (see `rsap ls`): nothing was changed", a)
			return r
		}
	}
	var err error
	switch {
	case len(keys) == 0:
	case sub == "add":
		err = d.Registry.GroupAdd(name, keys...)
	default:
		err = d.Registry.GroupRemove(name, keys...)
	}
	if err != nil {
		r.OpError = opErr("internal", "%v", err)
		return r
	}
	if v, ok = d.Registry.Snapshot().Group(name); ok {
		r.Groups = append(r.Groups, d.groupInfo(v))
	}
	return r
}

// awaited is one session of a wait.
type awaited struct {
	addr, group string // group: it is a member of it
}

// expand puts the background sessions of a group in the place of its address. Each session is listed once.
func (d *Daemon) expand(addrs []string) (out []awaited) {
	seen := map[string]bool{}
	for _, a := range addrs {
		if _, ok := groupOf(a); !ok {
			if id, ok := d.resolve(a); ok {
				seen[id] = true
			}
		}
	}
	for _, a := range addrs {
		name, ok := groupOf(a)
		if !ok {
			out = append(out, awaited{addr: a})
			continue
		}
		v, _ := d.Registry.Snapshot().Group(name)
		var ids []string
		for _, e := range byAlias(v.Members) {
			if e.Role == entity.RoleBG {
				ids = append(ids, string(e.ID))
			}
		}
		for _, s := range v.Starting {
			if d.fan.isStarting(name, s) {
				ids = append(ids, s)
			}
		}
		if len(ids) == 0 {
			out = append(out, awaited{a, name})
		}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out = append(out, awaited{id, name})
			}
		}
	}
	return out
}

// member is resultOp for a member of a group, which may be a session that is only being started.
func (d *Daemon) memberResult(ctx context.Context, w awaited, wait time.Duration) ResultReply {
	if _, ok := groupOf(w.addr); ok {
		if _, ok := d.Registry.Snapshot().Group(w.group); !ok {
			return ResultReply{OpError: noGroup(w.group)}
		}
		return ResultReply{OpError: opErr("not_found", "the group %s has no background sessions", w.group)}
	}
	end := time.Now().Add(wait)
	for !strings.Contains(w.addr, "/") && d.fan.isStarting(w.group, w.addr) {
		if _, ok := d.Registry.ByAlias(w.addr); ok {
			break
		}
		if time.Now().After(end) || sleep(ctx, 200*time.Millisecond) != nil {
			return ResultReply{Alias: w.addr, OpError: opErr("starting", "%s is still being started", w.addr)}
		}
	}
	return d.resultOp(ctx, w.addr, 0, 0, max(time.Until(end), 0))
}

// stopOp is the "stop" op.
func (d *Daemon) stopOp(ctx context.Context, req adminRequest) StopReply {
	if name, ok := groupOf(req.To); ok {
		if req.Tree || req.Keep {
			return StopReply{Code: "bad_request", Error: "a group is stopped without --tree and --keep-workdir: name one session for these"}
		}
		return d.stopGroup(ctx, name, stopper{session: req.CallerID != "", id: entity.ID(req.CallerID), force: req.Force}, req.DryRun)
	}
	if req.Keep && !req.DryRun { // first: a clean-up may come right after the stop
		if r := d.policyOp(ctx, req.To, &policyOrder{Keep: true}); r.Code != "" {
			return StopReply{Code: r.Code, Error: r.Error}
		}
	}
	if req.Tree {
		return d.stopTree(ctx, req.To, req.DryRun)
	}
	return d.stop(ctx, req.To, req.DryRun)
}

// stopper is who stops a group: a person at a shell, who is asked first, or a session.
type stopper struct {
	session bool
	id      entity.ID // of the session, "" when it is not known
	force   bool      // its user wants the sessions stopped that others started, too
}

// stopGroup stops the background sessions of a group, those that are just being started from here included. What they
// started themselves goes on: that is what stop --tree is for.
//
// A session may stop only a group in which it started every session that would be stopped. Without force, no others are
// stopped than those that were checked: anybody can add a session to the group meanwhile.
func (d *Daemon) stopGroup(ctx context.Context, name string, by stopper, dry bool) StopReply {
	r := StopReply{Group: name}
	begun := d.fan.of(name) // before the group is read: a session that has started since is in it by its ID
	v, ok := d.Registry.Snapshot().Group(name)
	if !ok {
		e := noGroup(name)
		r.Code, r.Error = e.Code, e.Error
		return r
	}
	me := d.nowID(by.id)
	running := func() (l []entity.Entity) {
		for _, e := range byAlias(v.Members) {
			if e.Role == entity.RoleBG && e.Status != entity.StatusStopped && e.MovedTo() == "" {
				l = append(l, *e)
			}
		}
		// the deepest first, as for a tree: a session is not told that those it started are done
		slices.SortStableFunc(l, func(a, b entity.Entity) int { return cmp.Compare(b.TreeDepth(), a.TreeDepth()) })
		return l
	}
	ids, names := map[entity.ID]bool{}, map[string]bool{} // what was checked: sessions, and aliases that are being started
	if by.session {
		if by.id == "" {
			r.Code, r.Error = "caller_unknown", "RSAP has no record of this session yet, and cannot tell what it started: nothing was stopped"
			return r
		}
		var foreign []string
		for _, e := range running() {
			if e.ID == me {
				r.Code, r.Error = "bad_request", fmt.Sprintf("this session is in the group %s itself: nothing was stopped. Stop the others one by one", name)
				return r
			}
			if ids[e.ID] = true; d.nowID(e.Parent) != me {
				foreign = append(foreign, firstNonEmpty(e.Alias, string(e.ID)))
			}
		}
		for _, a := range v.Starting {
			if p, ok := begun[a]; ok {
				if names[a] = true; d.nowID(p) != me {
					foreign = append(foreign, a)
				}
			}
		}
		if len(foreign) > 0 && !by.force {
			r.Code, r.Error = "not_yours", fmt.Sprintf("this session did not start %s: nothing was stopped. The user can run `rsap stop @group:%s`, and this session can stop its own one by one", strings.Join(foreign, ", "), name)
			return r
		}
	}
	mine := func(e entity.Entity) bool {
		switch {
		case !by.session:
			return true
		case by.force:
			return e.ID != me
		case ids[e.ID] || names[e.Alias] && d.nowID(e.Parent) == me:
			return true
		}
		for id := range ids { // it has moved meanwhile
			if d.nowID(id) == e.ID {
				return true
			}
		}
		return false
	}
	if dry {
		for _, e := range running() {
			r.Tree = append(r.Tree, d.stop(ctx, string(e.ID), true))
		}
		if r.Result = "would_stop"; len(r.Tree) == 0 {
			r.Result = "already_stopped"
		}
		return r
	}
	failed := map[string]bool{}
	for {
		begun = d.fan.of(name)
		v, _ = d.Registry.Snapshot().Group(name)
		l := slices.DeleteFunc(running(), func(e entity.Entity) bool { return failed[string(e.ID)] || !mine(e) })
		r.Tree = append(r.Tree, d.stopAll(ctx, l, failed)...)
		coming := slices.ContainsFunc(v.Starting, func(a string) bool {
			_, ok := begun[a]
			return ok && (!by.session || by.force || names[a])
		})
		if len(l) == 0 && !coming {
			break
		}
		if sleep(ctx, 300*time.Millisecond) != nil {
			r.Code, r.Error = "group_partly_stopped", fmt.Sprintf("sessions of the group %s are still being started", name)
			return r
		}
	}
	if len(failed) > 0 {
		r.Code, r.Error = "group_partly_stopped", fmt.Sprintf("%d session(s) could not be stopped", len(failed))
		return r
	}
	if r.Result = "stopped"; len(r.Tree) == 0 {
		r.Result = "already_stopped"
	}
	return r
}

// stopAll stops the sessions, those of one depth together and a few at once. It returns what there was to stop.
func (d *Daemon) stopAll(ctx context.Context, list []entity.Entity, failed map[string]bool) (out []StopReply) {
	for len(list) > 0 {
		depth := list[0].TreeDepth()
		end := slices.IndexFunc(list, func(e entity.Entity) bool { return e.TreeDepth() != depth })
		if end < 0 {
			end = len(list)
		}
		res := make([]StopReply, end)
		var wg sync.WaitGroup
		slots := make(chan struct{}, 4)
		for i, e := range list[:end] {
			wg.Add(1)
			go func() {
				defer wg.Done()
				slots <- struct{}{}
				defer func() { <-slots }()
				res[i] = d.stop(ctx, string(e.ID), false)
			}()
		}
		wg.Wait()
		for _, x := range res {
			if x.Code != "" {
				failed[x.ID] = true
			} else {
				delete(failed, x.ID)
			}
			if x.Result != "already_stopped" {
				out = append(out, x)
			}
		}
		list = list[end:]
	}
	return out
}

// stopGroupText answers `@group:x /kill`.
func stopGroupText(r StopReply) string {
	var b strings.Builder
	if r.Code != "" {
		fmt.Fprintf(&b, "Could not stop the group %s: %s (%s).", r.Group, r.Error, r.Code)
	} else {
		fmt.Fprintf(&b, "Group %s: %d session(s) stopped.", r.Group, len(r.Tree))
	}
	for _, s := range r.Tree {
		fmt.Fprintf(&b, "\n- %s: %s", firstNonEmpty(s.Alias, s.ID), firstNonEmpty(s.Result, s.Code+": "+s.Error))
	}
	return b.String()
}

// spawnReply is the answer to a spawn over the admin socket.
func spawnReply(res hook.SpawnResult, mode string) SpawnReply {
	out := SpawnReply{
		OK: true, Alias: res.Alias, ID: string(res.ID), Label: string(res.Label), Machine: res.Machine,
		Model: res.Model, Agent: res.Agent, Mode: mode, Status: string(res.Status),
		AliasAddress: "@" + res.Alias, FirstReply: res.FirstReply, Note: res.Note, Placement: res.Placement,
		Cwd: res.Cwd, Branch: res.Branch, Copy: res.Copy, With: res.With, Group: res.Group,
	}
	if res.Peer != "" {
		out.Address = "uds:" + res.Peer
	}
	if res.GroupPeer != "" {
		out.GroupAddress = "uds:" + res.GroupPeer
	}
	return out
}

// fanReply is spawnReply for a fan-out. OK is false unless every session started; Sessions says which did.
func fanReply(res hook.FanResult, mode string) SpawnReply {
	out := SpawnReply{Group: res.Group, GroupAddress: "uds:" + res.Peer, Mode: mode}
	for _, it := range res.Items {
		s := SpawnReply{Alias: it.Alias, Machine: it.Machine}
		if it.Err == nil {
			s = spawnReply(it.Res, mode)
		} else {
			s.Code, s.Error = hook.ErrText(it.Err)
		}
		s.Group, s.GroupAddress, s.Item = "", "", it.Item
		out.Sessions = append(out.Sessions, s)
	}
	switch n := res.Started(); n {
	case len(res.Items):
		out.OK = true
	case 0:
		out.Code, out.Error = hook.CodeNone, fmt.Sprintf("none of the %d sessions started", len(res.Items))
	default:
		out.Code, out.Error = hook.CodePartly, fmt.Sprintf("%d of %d sessions started; the others failed", n, len(res.Items))
	}
	return out
}

// sweepGroups removes groups whose members are gone (P30-R7).
func (d *Daemon) sweepGroups(ctx context.Context) {
	select {
	case <-d.settled: // the sessions of this machine are known only now
	case <-ctx.Done():
		return
	}
	gone := map[string]time.Time{}
	for {
		after := d.settingSpan("group.gc_after")
		d.Registry.SweepGroups(after, gone)
		every := 10 * time.Minute
		if after > 0 {
			every = min(max(after/4, time.Second), every)
		}
		if sleep(ctx, every) != nil {
			return
		}
	}
}
