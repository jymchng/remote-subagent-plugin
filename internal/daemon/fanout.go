package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// Fan-out (PRD-30): one call that starts several sessions. Everything that can refuse the call as a whole comes before the
// first session: how many there may be, the caller's rights and budgets, and a place for each. Then every session goes the
// way a single one goes, and stands or falls alone.

const (
	fanFloor = 512 << 20 // free RAM and disk that the spawner's guard wants to see before it starts a session (P11-R12)
	fanRAM   = 256 << 20 // free RAM a session is expected to take, for those that are planned together

	maxItemsFile = 256 << 10
)

// fanState are the fan-outs of this machine that are under way.
type fanState struct {
	mu       sync.Mutex
	starting map[string]map[string]entity.ID // group -> aliases whose spawn has not been answered -> who starts them
	ram      uint64                          // fanRAM; tests set less
	repos    chan struct{}                   // hand-offs at once
}

func newFanState() fanState {
	return fanState{starting: map[string]map[string]entity.ID{}, ram: fanRAM, repos: make(chan struct{}, 2)}
}

func (f *fanState) begin(group, alias string, by entity.ID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.starting[group] == nil {
		f.starting[group] = map[string]entity.ID{}
	}
	f.starting[group][alias] = by
}

func (f *fanState) end(group, alias string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if delete(f.starting[group], alias); len(f.starting[group]) == 0 {
		delete(f.starting, group)
	}
}

func (f *fanState) isStarting(group, alias string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.starting[group][alias]
	return ok
}

// of returns the aliases of the group that are being started, and who starts them.
func (f *fanState) of(group string) map[string]entity.ID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.starting[group])
}

// readItems reads the file of --each-file: one item per line, blank lines left out.
func readItems(path string) ([]string, error) {
	fail := func(format string, a ...any) ([]string, error) {
		return nil, &codedErr{"bad_request", "--each-file: " + fmt.Sprintf(format, a...)}
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) // a pipe must not hold the daemon
	if err != nil {
		return fail("%v", err)
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return fail("%s is not a file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxItemsFile+1))
	switch {
	case err != nil:
		return fail("%v", err)
	case len(b) > maxItemsFile:
		return fail("%s is larger than %d KiB", path, maxItemsFile>>10)
	case !utf8.Valid(b) || slices.Contains(b, 0):
		return fail("%s is not a text file", path)
	}
	var items []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			items = append(items, l)
		}
	}
	if len(items) == 0 {
		return fail("%s has no items: write one per line", path)
	}
	return items, nil
}

// fanOut starts the sessions of r.Fan. An error means that nothing was started. When ctx ends, the sessions that are being
// started go on, and the caller, if it is a session, is told what became of them.
func (d *Daemon) fanOut(ctx context.Context, r hook.SpawnRequest) (hook.FanResult, error) {
	f := r.Fan
	r.Fan = hook.Fan{}
	if err := f.Check(r.Kind, r.Machine, r.Task); err != nil {
		return hook.FanResult{}, err
	}
	limit := int(d.wsInt("spawn.max_count"))
	if f.EachFile != "" {
		items, err := readItems(f.EachFile)
		if err != nil {
			return hook.FanResult{}, err
		}
		f.Each = items
	}
	n := max(f.Count, len(f.Each), 1)
	if n > limit {
		return hook.FanResult{}, &codedErr{hook.CodeFanLimit, fmt.Sprintf("%d sessions are more than one call may start here, which is %d (spawn.max_count)", n, limit)}
	}
	if r.Alias == "" {
		r.Alias = hook.DefaultAlias(d.cfg.Machine, r.Kind)
	}
	res := hook.FanResult{Group: firstNonEmpty(f.Group, r.Alias), Items: make([]hook.FanItem, n)}
	res.Peer = d.Peers.GroupSocket(res.Group)
	aliases := []string{r.Alias}
	if f.Many() {
		aliases = make([]string, n)
		for i := range aliases {
			aliases[i] = fmt.Sprintf("%s-%d", r.Alias, i+1)
		}
		if long := aliases[n-1]; entity.ValidAlias(long) != nil {
			return hook.FanResult{}, &codedErr{hook.CodeBadAlias, fmt.Sprintf("the name %q leaves no room for the numbers: %q cannot be an alias (at most 32 characters)", r.Alias, long)}
		}
	}

	tree, admitted, err := d.admitAll(ctx, r.Parent, aliases, r.AllowSpawn, false, true)
	if err != nil {
		return hook.FanResult{}, err
	}
	plan, err := d.planFan(ctx, &r, f, n)
	if err != nil {
		for _, done := range admitted {
			done(false)
		}
		return hook.FanResult{}, err
	}

	// In the group from now on, by alias: a session that starts and whose starter then hears nothing of it is still found.
	// One whose alias somebody else has is not: it cannot start.
	var named []string
	for i, a := range aliases {
		it := &res.Items[i]
		it.Alias, it.Machine = a, plan.on[i]
		if _, taken := d.Registry.AliasHeld(a); taken {
			it.Err = &codedErr{"alias_taken", fmt.Sprintf("alias %q is already in use", a)}
		} else {
			named = append(named, a)
			d.fan.begin(res.Group, a, r.Parent)
		}
	}
	if err := d.Registry.GroupAdd(res.Group, named...); err != nil {
		d.log.Warn("cannot record a group", "group", res.Group, "err", err)
	}

	work, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := func() bool { return true }
	if d.ctx != nil {
		stop = context.AfterFunc(d.ctx, cancel)
	}
	var wg sync.WaitGroup
	for i := range res.Items {
		it := &res.Items[i]
		if len(f.Each) > 0 {
			it.Item = f.Each[i]
		}
		if it.Err != nil {
			admitted[i](false)
			plan.failed(i)
			continue
		}
		q := r
		q.Alias = it.Alias
		if len(f.Each) > 0 {
			q.Task = hook.Fill(r.Task, it.Item, i+1)
		}
		t := tree
		q.Tree = &t
		wg.Add(1)
		d.goRun(func() {
			defer wg.Done()
			it.Res, it.Err = plan.start(work, i, q)
			it.Machine = plan.on[i]
			admitted[i](it.Err == nil)
			d.fanned(res.Group, it)
		})
	}
	all := make(chan struct{})
	finish := func() { wg.Wait(); stop(); cancel(); close(all) }
	if d.ctx != nil {
		d.goRun(finish)
	} else {
		go finish()
	}
	select {
	case <-all:
	case <-ctx.Done():
		d.goRun(func() {
			<-all
			if r.Parent != "" && r.Notify != hook.NotifyOff && (d.ctx == nil || d.ctx.Err() == nil) {
				d.tellSession(r.Parent, "[RSAP] The call in which you started several sessions ended before it could be answered. "+hook.FanBody(res), nil)
			}
		})
		return hook.FanResult{}, ctx.Err()
	}
	if res.Started() > 0 { // the reply names the sockets: they must exist before the model reads it
		if e, ok := d.Registry.Get(res.Items[slices.IndexFunc(res.Items, func(i hook.FanItem) bool { return i.Err == nil })].Res.ID); ok {
			d.Peers.Ensure(*e)
		}
	}
	return res, nil
}

// fanned records what became of one session in its group.
func (d *Daemon) fanned(group string, it *hook.FanItem) {
	defer d.fan.end(group, it.Alias)
	var err error
	switch code := errCode(it.Err); {
	case it.Err == nil:
		it.Res.Group, it.Res.GroupPeer = group, d.Peers.GroupSocket(group)
		err = d.Registry.GroupStarted(group, it.Alias, it.Res.ID)
	case errors.Is(it.Err, context.Canceled) || code == "spawn_ambiguous" || code == "internal":
		// it may run: its alias stays in the group, and leads to it if it does
	default:
		err = d.Registry.GroupWithdraw(group, it.Alias)
	}
	if err != nil {
		d.log.Warn("cannot record a session in its group", "group", group, "alias", it.Alias, "err", err)
	}
}

// fanPlan says where the sessions of a fan-out run.
type fanPlan struct {
	d     *Daemon
	mu    sync.Mutex
	batch *rpc.Batch // nil: the machine is given
	on    []string
	why   []string
}

// planFan finds a place for all n sessions, or refuses. It may change r.Machine to the name of the machine meant.
func (d *Daemon) planFan(ctx context.Context, r *hook.SpawnRequest, f hook.Fan, n int) (*fanPlan, error) {
	p := &fanPlan{d: d, on: make([]string, n), why: make([]string, n)}
	b := &rpc.Batch{Spread: f.Spread == hook.SpreadMachine, Cost: max(d.fan.ram, uint64(r.MinRAM)),
		Req: rpc.PlaceRequest{MinRAM: uint64(r.MinRAM), MinDisk: uint64(r.MinDisk), Tags: r.Tags, Exclude: r.Exclude, With: r.With}}
	if d.fan.ram > 0 {
		b.Req.MinRAM, b.Req.MinDisk = max(b.Req.MinRAM, fanFloor), max(b.Req.MinDisk, fanFloor)
	}
	name := d.cfg.Machine
	if r.Kind == hook.KindRemote {
		if d.Mesh == nil {
			return nil, &codedErr{"not_in_mesh", "this machine is not in a mesh: run `rsap mesh init` or `rsap mesh join` first"}
		}
		m, _, err := d.sshTarget(ctx, r.Machine, r.AgentSock, r.FromCLI) // once: it may start a guest
		if err != nil {
			return nil, err
		}
		r.Machine = m
		if name = m; name == "auto" {
			name = ""
		}
		d.ensureInventory(ctx, name)
	}
	b.Cands = d.autoCandidates(name, r.AllowSpawn)
	for i := range b.Cands {
		c := &b.Cands[i]
		if c.Machine == d.cfg.Machine {
			c.Room = d.life.free()
		} else if e, ok := d.invFor(c.Machine); ok {
			c.Room = e.Rec.Room
		}
	}
	if name != "" {
		for i := range p.on {
			p.on[i] = name
		}
		if r.Kind == hook.KindRemote {
			c, _, err := rpc.Place(b.Cands, rpc.PlaceRequest{Prefer: name, With: r.With})
			if err != nil {
				return nil, err
			}
			if c.InventoryAt.IsZero() { // no figures: that machine decides
				return p, nil
			}
		}
		b.Req.MinRAM, b.Req.MinDisk = max(d.floor(), 0), d.floor() // --min-ram and --min-disk choose a machine
		b.Cost = d.fan.ram
		i := slices.IndexFunc(b.Cands, func(c rpc.Candidate) bool { return c.Machine == name })
		if i < 0 {
			return p, nil
		}
		return p, b.Fits(b.Cands[i], n)
	}
	p.batch = b
	for i := range p.on {
		c, why, err := b.Next()
		if err != nil {
			if i > 0 {
				err = &rpc.PlaceError{Code: rpc.CodeNoMachineFits, Message: fmt.Sprintf("the machines have room for %d of the %d sessions: %s", i, n, strings.TrimPrefix(err.Error(), rpc.CodeNoMachineFits+": "))}
			}
			return nil, err
		}
		p.on[i], p.why[i] = c.Machine, string(why)
	}
	return p, nil
}

func (d *Daemon) floor() uint64 {
	if d.fan.ram == 0 {
		return 0
	}
	return fanFloor
}

// failed gives back the place of session i.
func (p *fanPlan) failed(i int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.batch != nil {
		p.batch.Drop(p.on[i])
	}
}

// start starts session i where it was placed. A machine that turns out to be full is left out and the next one asked, as
// for a single session with --machine auto.
func (p *fanPlan) start(ctx context.Context, i int, r hook.SpawnRequest) (hook.SpawnResult, error) {
	if p.batch == nil {
		return spawnerAdapter{p.d}.Spawn(ctx, r)
	}
	var full []string
	var first error
	for {
		r.Machine = p.on[i]
		res, err := spawnerAdapter{p.d}.Spawn(ctx, r)
		if err == nil {
			res.Placement = p.why[i]
			if res.Label == entity.LabelLocal {
				res.Placement += " (this machine, so it is a [LOCAL] session)"
			}
			return res, nil
		}
		if errCode(err) != string(spawn.CodeMachineFull) {
			return res, err
		}
		if first == nil {
			first = err
		}
		full = append(full, p.on[i])
		p.mu.Lock()
		p.batch.Drop(p.on[i])
		c, why, perr := p.batch.Next(slices.Clone(full)...)
		if perr == nil {
			p.on[i], p.why[i] = c.Machine, string(why)
		}
		p.mu.Unlock()
		if perr != nil {
			return res, first
		}
	}
}
