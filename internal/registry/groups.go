package registry

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// Groups (PRD-30). A group is what the machines of the mesh say about it, put together. Each machine keeps one record per
// group with its own statements, "this session is in" or "this session is out", each with a stamp of the hybrid clock; for
// every session the latest statement of all machines counts. A machine writes only its own record, so nothing has to be
// agreed on, and two machines that make or change a group at the same time, or while they cannot reach each other, come
// to the same members in whatever order the records arrive. The records travel as registry entities (entity.GroupRecord).

const groupHead = "group:"

// statement is one line of a record: "<key> <stamp, base 36> <+|->". Key is an entity ID, or the alias of a session that is
// being started and has no ID yet.
type statement struct {
	key   string
	stamp int64
	out   bool
}

// GroupView is a group as this registry sees it.
type GroupView struct {
	Name string
	// Members are the sessions in the group that the registry knows, stopped ones included, in the order they were added.
	// One that moved away counts once, as the entity it is now; while that has not arrived here, as what it left behind.
	Members []*entity.Entity
	// Starting are the aliases of members that have no session yet.
	Starting []string
}

// parseGroup reads a record. An unreadable statement, from a later version perhaps, is left out.
func parseGroup(e *entity.Entity) (name string, sts []statement, ok bool) {
	body, ok := e.GroupBody()
	if !ok {
		return "", nil, false
	}
	lines := strings.Split(body, "\n")
	name, ok = strings.CutPrefix(lines[0], groupHead)
	if !ok || entity.ValidAlias(name) != nil {
		return "", nil, false
	}
	for _, l := range lines[1:] {
		f := strings.Fields(l)
		if len(f) != 3 || f[2] != "+" && f[2] != "-" {
			continue
		}
		at, err := strconv.ParseInt(f[1], 36, 64)
		if err != nil {
			continue
		}
		sts = append(sts, statement{f[0], at, f[2] == "-"})
	}
	return name, sts, true
}

func groupBody(name string, sts []statement) string {
	var b strings.Builder
	b.WriteString(groupHead + name)
	for _, s := range sts {
		sign := " +"
		if s.out {
			sign = " -"
		}
		b.WriteString("\n" + s.key + " " + strconv.FormatInt(s.stamp, 36) + sign)
	}
	return b.String()
}

// member finds what a key stands for now: the same id for every name of one session, and the entity to address it by, nil
// when the registry has none.
func (s *Snapshot) member(key string) (id string, e *entity.Entity) {
	if !strings.Contains(key, "/") {
		e, ok := s.ByAlias(key)
		if !ok || !e.Spawned() {
			return key, nil
		}
		key = string(e.ID)
	}
	for range 16 { // as in Follow
		next, ok := s.Get(entity.ID(key))
		if !ok {
			break // e: what the session left behind, or nothing
		}
		e = next
		if e.MovedTo() == "" {
			break
		}
		key = string(e.MovedTo())
	}
	if e != nil {
		if _, group := e.GroupBody(); group || e.Role == entity.RoleExt {
			return key, nil
		}
	}
	return key, e
}

// eachGroup calls f for every group record, of all groups or of the one named.
func (s *Snapshot) eachGroup(only string, f func(e *entity.Entity, name string, sts []statement)) {
	for _, sh := range s.ids {
		if sh == nil {
			continue
		}
		for _, e := range sh.m {
			if name, sts, ok := parseGroup(e); ok && (only == "" || name == only) {
				f(e, name, sts)
			}
		}
	}
}

func (s *Snapshot) view(name string, sts []statement) GroupView {
	v := GroupView{Name: name}
	last := map[string]statement{}
	for _, st := range sts {
		id, _ := s.member(st.key)
		if old, ok := last[id]; !ok || st.stamp > old.stamp || st.stamp == old.stamp && old.out && !st.out { // a tie: in
			last[id] = st
		}
	}
	in := make([]statement, 0, len(last))
	for _, st := range last {
		if !st.out {
			in = append(in, st)
		}
	}
	slices.SortFunc(in, func(a, b statement) int { return cmp.Or(cmp.Compare(a.stamp, b.stamp), cmp.Compare(a.key, b.key)) })
	for _, st := range in {
		if _, e := s.member(st.key); e != nil {
			v.Members = append(v.Members, e)
		} else if !strings.Contains(st.key, "/") {
			v.Starting = append(v.Starting, st.key)
		}
	}
	return v
}

// Group returns a group; ok is false when no machine says anything about it.
func (s *Snapshot) Group(name string) (v GroupView, ok bool) {
	var all []statement
	s.eachGroup(name, func(_ *entity.Entity, _ string, sts []statement) { all, ok = append(all, sts...), true })
	return s.view(name, all), ok && name != ""
}

// Groups returns every group, by name.
func (s *Snapshot) Groups() []GroupView {
	all := map[string][]statement{}
	s.eachGroup("", func(_ *entity.Entity, name string, sts []statement) { all[name] = append(all[name], sts...) })
	out := make([]GroupView, 0, len(all))
	for name, sts := range all {
		out = append(out, s.view(name, sts))
	}
	slices.SortFunc(out, func(a, b GroupView) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// GroupName is the group that e is a record of, "" when it is none.
func GroupName(e *entity.Entity) string {
	name, _, _ := parseGroup(e)
	return name
}

// editGroup changes this machine's record of a group; a record without statements is removed.
func (r *Registry) editGroup(name string, edit func(s *Snapshot, sts []statement) []statement) error {
	if err := entity.ValidAlias(name); err != nil {
		return err
	}
	r.groupMu.Lock()
	defer r.groupMu.Unlock()
	snap := r.Snapshot()
	var cur *entity.Entity
	var sts []statement
	snap.eachGroup(name, func(e *entity.Entity, _ string, s []statement) {
		if e.Machine == r.machine {
			cur, sts = e, s
		}
	})
	sts = edit(snap, slices.Clone(sts))
	switch {
	case len(sts) == 0 && cur == nil:
		return nil
	case len(sts) == 0:
		return r.Remove(cur.ID)
	case cur != nil:
		if body := groupBody(name, sts); body != cur.Cwd {
			return r.Put(entity.GroupRecord(cur.ID, r.machine, body))
		}
		return nil
	}
	for salt := 0; ; salt++ {
		h := uint32(2166136261)
		for _, c := range []byte(fmt.Sprintf("%s%s/%d", groupHead, name, salt)) {
			h = (h ^ uint32(c)) * 16777619
		}
		id, err := entity.MakeID(r.machine, fmt.Sprintf("%08x", h))
		if err != nil {
			return err
		}
		if _, taken := snap.Get(id); !taken {
			return r.Put(entity.GroupRecord(id, r.machine, groupBody(name, sts)))
		}
	}
}

// say puts new statements about keys in place of the ones this machine made about the same sessions.
func (r *Registry) say(name string, out bool, keys []string) error {
	return r.editGroup(name, func(s *Snapshot, sts []statement) []statement {
		for _, k := range keys {
			id, _ := s.member(k)
			sts = slices.DeleteFunc(sts, func(st statement) bool { old, _ := s.member(st.key); return old == id })
			sts = append(sts, statement{k, r.stamp(), out})
		}
		return sts
	})
}

// GroupAdd puts sessions in a group, and makes the group if there is none. A key is an entity ID, or the alias of a
// session that is about to be started: whatever happens to the call that starts it, the session is in the group from the
// moment it is in the registry.
func (r *Registry) GroupAdd(name string, keys ...string) error { return r.say(name, false, keys) }

// GroupRemove takes sessions out of a group, whichever machine put them in.
func (r *Registry) GroupRemove(name string, keys ...string) error { return r.say(name, true, keys) }

// GroupStarted puts the ID of a session that has started in place of its alias. What was said about it since stands.
func (r *Registry) GroupStarted(name, alias string, id entity.ID) error {
	return r.editGroup(name, func(_ *Snapshot, sts []statement) []statement {
		for i := range sts {
			if sts[i].key == alias {
				sts[i].key = string(id)
			}
		}
		return sts
	})
}

// GroupWithdraw forgets the alias of a session that did not start.
func (r *Registry) GroupWithdraw(name, alias string) error {
	return r.editGroup(name, func(_ *Snapshot, sts []statement) []statement {
		return slices.DeleteFunc(sts, func(st statement) bool { return st.key == alias })
	})
}

// SweepGroups tidies this machine's records and removes those that say nothing any more (P30-R7). It drops a statement that
// a later one has overtaken; that a session is out, once nobody says that it is in and after has passed, so that a machine
// that was cut off for less does not bring it back; and one about a session that has been unknown here for as long as
// after, by the times that gone keeps for the caller between calls. after 0: only what is overtaken.
func (r *Registry) SweepGroups(after time.Duration, gone map[string]time.Time) {
	now := r.now()
	snap := r.Snapshot()
	all := map[string][]statement{}
	var mine []string
	snap.eachGroup("", func(e *entity.Entity, name string, sts []statement) {
		all[name] = append(all[name], sts...)
		if e.Machine == r.machine {
			mine = append(mine, name)
		}
	})
	seen := map[string]bool{}
	for _, name := range mine {
		_ = r.editGroup(name, func(s *Snapshot, sts []statement) []statement {
			return slices.DeleteFunc(sts, func(st statement) bool {
				id, e := s.member(st.key)
				in := false
				for _, o := range all[name] {
					if other, _ := s.member(o.key); other == id {
						if o.stamp > st.stamp {
							return true
						}
						in = in || !o.out
					}
				}
				if after <= 0 {
					return false
				}
				if st.out {
					return !in && now.Sub(time.UnixMilli(st.stamp>>hlcShift)) >= after
				}
				if e != nil {
					return false
				}
				k := name + " " + st.key
				seen[k] = true
				if gone[k].IsZero() {
					gone[k] = now
				}
				return now.Sub(gone[k]) >= after
			})
		})
	}
	for k := range gone {
		if !seen[k] {
			delete(gone, k)
		}
	}
}
