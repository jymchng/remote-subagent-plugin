package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/inventory"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/router"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// invCache holds the last inventory record fetched from each peer (PRD-15), refreshed over the
// RPC stream. W2 polls; W3 gossips a summary instead.
type invCache struct {
	mu  sync.RWMutex
	rec map[string]invEntry
}

type invEntry struct {
	Rec inventory.Record
	At  time.Time
}

func (c *invCache) put(machine string, r inventory.Record, at time.Time) {
	c.mu.Lock()
	if c.rec == nil {
		c.rec = map[string]invEntry{}
	}
	c.rec[machine] = invEntry{r, at}
	c.mu.Unlock()
}

func (c *invCache) get(machine string) (invEntry, bool) {
	c.mu.RLock()
	e, ok := c.rec[machine]
	c.mu.RUnlock()
	return e, ok
}

// invFor returns the freshest inventory we hold for a machine: the record it gossiped (PRD-15),
// or the last one fetched over RPC, whichever arrived later.
func (d *Daemon) invFor(machine string) (invEntry, bool) {
	best, ok := d.inv.get(machine)
	if d.Mesh != nil {
		if pi, have := d.Mesh.PeerInventory(machine); have {
			var rec inventory.Record
			if json.Unmarshal(pi.JSON, &rec) == nil && (!ok || pi.At.After(best.At)) {
				best, ok = invEntry{rec, pi.At}, true
			}
		}
	}
	return best, ok
}

// refreshInventory fetches every live peer's inventory once, concurrently.
func (d *Daemon) refreshInventory(ctx context.Context) {
	if d.Mesh == nil {
		return
	}
	var wg sync.WaitGroup
	for _, m := range d.Mesh.Reach() {
		m := m
		if e, ok := d.invFor(m); ok && time.Since(e.At) < rpc.StaleAfter/2 {
			continue // its gossip keeps this fresh: no RPC (PRD-15)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			ir, err := d.RPCClient.Inventory(cctx, m)
			if err != nil {
				return
			}
			var rec inventory.Record
			if json.Unmarshal(ir.JSON, &rec) != nil {
				return
			}
			d.inv.put(m, rec, time.Now())
		}()
	}
	wg.Wait()
}

func (d *Daemon) inventoryLoop(ctx context.Context) {
	d.refreshInventory(ctx)
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.refreshInventory(ctx)
		}
	}
}

// candidates are every machine we could place a session on, seen from here.
func (d *Daemon) candidates() []rpc.Candidate {
	self := d.Inventory.Current()
	out := []rpc.Candidate{candidateFrom(d.cfg.Machine, self, time.Now(), true)}
	if d.Mesh == nil {
		return out
	}
	live := map[string]bool{}
	for _, m := range d.Mesh.Reach() {
		live[m] = true
	}
	for _, mi := range d.Mesh.Machines() {
		if mi.Self {
			continue
		}
		e, have := d.invFor(mi.Name)
		c := rpc.Candidate{Machine: mi.Name, Alive: live[mi.Name]}
		if have {
			c = candidateFrom(mi.Name, e.Rec, e.At, live[mi.Name])
		} else {
			c.Stale = true
		}
		out = append(out, c)
	}
	return out
}

// autoCandidates are candidates without, for `--machine auto`, those that asked not to be chosen.
func (d *Daemon) autoCandidates(prefer string, allowSpawn int) []rpc.Candidate {
	all := d.candidates()
	if prefer != "" {
		return all
	}
	return slices.DeleteFunc(all, func(c rpc.Candidate) bool {
		e, ok := d.invFor(c.Machine)
		return ok && e.Rec.NoAuto || allowSpawn > 0 && d.Mesh != nil && d.Mesh.SponsorOf(c.Machine) != "" // no plugin on SSH hosts
	})
}

func candidateFrom(name string, r inventory.Record, at time.Time, alive bool) rpc.Candidate {
	return rpc.Candidate{
		Machine: name, Alive: alive, HasClaude: r.ClaudeInstalled, Agents: r.AgentNames(), AnyAgent: r.AnyAgent,
		FreeRAM: r.RAMAvail, FreeDisk: r.DiskFree, Load1: r.Load1, Sessions: r.Sessions.Total(),
		Tags: r.Tags, InventoryAt: at,
	}
}

// machineTable feeds SessionStart.
func (d *Daemon) machineTable() []hook.MachineInfo {
	var out []hook.MachineInfo
	add := func(name string, r inventory.Record) {
		out = append(out, hook.MachineInfo{
			Name: name, FreeRAM: int64(r.RAMAvail), TotalRAM: int64(r.RAMTotal),
			FreeDisk: int64(r.DiskFree), TotalDisk: int64(r.DiskTotal), Load: r.Load1, Tags: r.Tags, Agents: r.AgentNames(),
		})
	}
	add(d.cfg.Machine, d.Inventory.Current())
	if d.Mesh != nil {
		for _, m := range d.Mesh.Reach() {
			if e, ok := d.invFor(m); ok {
				add(m, e.Rec)
			} else {
				out = append(out, hook.MachineInfo{Name: m})
			}
		}
	}
	if d.guests != nil {
		cold := map[string]string{}
		for host, sponsor := range d.Mesh.HostsOf() {
			cold[host] = sponsor
		}
		for _, h := range d.guests.table.All() {
			cold[h.Name] = ""
		}
		for i := range out {
			if s := d.Mesh.SponsorOf(out[i].Name); s != "" {
				out[i].SSH = HostWarm
				if s != d.cfg.Machine {
					out[i].Via = s
				}
			}
			delete(cold, out[i].Name)
		}
		for name, sponsor := range cold {
			out = append(out, hook.MachineInfo{Name: name, SSH: HostCold, Via: sponsor})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (d *Daemon) knownMachine(name string) bool {
	if name == d.cfg.Machine {
		return true
	}
	if d.guests != nil && d.Mesh.HostSponsor(name) != "" {
		return true
	}
	if d.guests != nil {
		if _, ok := d.guests.table.Get(name); ok {
			return true
		}
	}
	for _, c := range d.candidates() {
		if c.Machine == name {
			return true
		}
	}
	return false
}

// spawnRemote starts a session on another machine. With automatic placement, one that is full (machine_full) is left out
// and the next is asked.
func (d *Daemon) spawnRemote(ctx context.Context, r hook.SpawnRequest) (hook.SpawnResult, error) {
	var full error
	for {
		res, machine, err := d.spawnOn(ctx, r)
		if errCode(err) != string(spawn.CodeMachineFull) || r.Machine != "" && r.Machine != "auto" {
			if full != nil && machine == "" && err != nil { // there is no other
				err = full
			}
			return res, err
		}
		full = err
		r.Exclude = append(slices.Clone(r.Exclude), machine)
	}
}

// spawnOn is one attempt. machine: the one that was chosen.
func (d *Daemon) spawnOn(ctx context.Context, r hook.SpawnRequest) (_ hook.SpawnResult, on string, _ error) {
	if d.Mesh == nil {
		return hook.SpawnResult{}, "", &codedErr{"not_in_mesh", "this machine is not in a mesh: run `rsap mesh init` or `rsap mesh join` first"}
	}
	machine, via, err := d.sshTarget(ctx, r.Machine, r.AgentSock, r.FromCLI)
	if err != nil {
		return hook.SpawnResult{}, "", err
	}
	prefer := machine
	if prefer == "auto" {
		prefer = ""
	}
	// Never place on a machine whose inventory we have not seen (or have not seen lately): fetch it
	// now. This is what makes a spawn right after a link comes up work.
	d.ensureInventory(ctx, prefer)
	req := rpc.PlaceRequest{MinRAM: uint64(r.MinRAM), MinDisk: uint64(r.MinDisk), Tags: r.Tags, Exclude: r.Exclude, Prefer: prefer, With: r.With}
	chosen, reason, err := rpc.Place(d.autoCandidates(prefer, r.AllowSpawn), req)
	if err != nil && prefer == "" && r.AllowSpawn == 0 {
		if name, how := d.coldAuto(ctx, r.AgentSock, r.Exclude); name != "" {
			d.ensureInventory(ctx, name)
			var again error
			cands := d.autoCandidates(prefer, r.AllowSpawn)
			for i, c := range cands { // it has just started, and has not looked for its agents yet
				if c.Machine == name && c.AnyAgent && r.With != "" {
					cands[i].Agents = append(cands[i].Agents, r.With)
				}
			}
			if chosen, reason, again = rpc.Place(cands, req); again == nil {
				err, via = nil, how
			}
		}
	}
	if err != nil {
		return hook.SpawnResult{}, "", err
	}
	withVia := func(res hook.SpawnResult) hook.SpawnResult {
		if via != "" {
			res.Placement = strings.TrimPrefix(res.Placement+"; "+via, "; ")
		}
		return res
	}
	// P13-R6: placed on the caller's own machine = an ordinary local session
	if chosen.Machine == d.cfg.Machine {
		lr := r
		lr.Kind, lr.Machine = hook.KindLocal, ""
		res, err := spawnerAdapter{d}.Spawn(ctx, lr)
		if err == nil {
			res.Placement = string(reason) + " (this machine, so it is a [LOCAL] session)"
		}
		return res, chosen.Machine, err
	}
	// alias: refuse early if any entity we know of already holds it (the owner checks too)
	if r.Alias != "" {
		if _, taken := d.Registry.ByAlias(r.Alias); taken {
			return hook.SpawnResult{}, chosen.Machine, &codedErr{"alias_taken", fmt.Sprintf("alias %q is already in use", r.Alias)}
		}
	}
	// P07-R4: the alias round runs on the machine that starts the session (its spawner asks every
	// other member, this one included, before it execs claude), so a refusal comes back here as an
	// alias_taken reply. Running a second round from this side would make this machine refuse the
	// owner's own claim.
	if r.Worktree != "" { // an older rsap would ignore it and work in the repository itself
		_, err := d.RPCClient.Result(ctx, chosen.Machine, meshproto.ResultRequest{})
		if tooOld(err) {
			return hook.SpawnResult{}, chosen.Machine, &codedErr{"unsupported", "rsap on " + chosen.Machine + " is too old for --worktree: upgrade it to 2.9.0 or later"}
		}
	}
	var policy *entity.Policy
	if r.Policy != (entity.Policy{}) {
		if err := d.needPolicies(ctx, chosen.Machine); err != nil { // an older rsap would ignore it
			return hook.SpawnResult{}, chosen.Machine, err
		}
		policy = &r.Policy
	}
	cwd := r.Cwd // only an absolute path that exists ON THE REMOTE is accepted there; a local-only cwd is dropped
	if cwd != "" && !strings.HasPrefix(cwd, "/") {
		cwd = ""
	}
	var repo *handed
	if r.Repo != "" {
		if repo, err = d.handoff(ctx, chosen.Machine, r.Repo, r.Alias, r.Untracked); err != nil {
			return hook.SpawnResult{}, chosen.Machine, handoffErr(err)
		}
		cwd = repo.Cwd
	}
	// PRD-18: the spawn's trace ID travels with the request, so `rsap trace` shows both machines.
	trace := obs.NewTraceID()
	d.tracer.Emit(obs.Event{Name: obs.SpanSpawnStart, TraceID: trace, Peer: chosen.Machine, Bytes: len(r.Task)})
	resp, err := d.RPCClient.Spawn(obs.WithTrace(ctx, trace), chosen.Machine, meshproto.SpawnRequest{
		Alias: r.Alias, Prompt: r.Task, Model: r.Model, Mode: r.Mode, Agent: r.Agent, With: r.With, Cwd: cwd,
		WaitMS: r.Wait.Milliseconds(), Parent: r.Parent, Caller: d.cfg.Machine,
		AllowSpawn: r.AllowSpawn, Nested: r.Tree != nil && r.Tree.Depth > 1,
		Notify: r.Notify, Worktree: r.Worktree, Policy: policy,
	})
	done := obs.Event{Name: obs.SpanSpawnDone, TraceID: trace, Peer: chosen.Machine, Result: "ok", Entity: string(resp.Entity.ID)}
	if r.Tree != nil {
		done.Root, done.Depth = treeRoot(*r.Tree, resp.Entity.ID), treeDepth(*r.Tree)
	}
	if err != nil {
		done.Result = "error"
		var ce interface{ ErrorCode() string }
		if errors.As(err, &ce) && ce.ErrorCode() != "" {
			done.Result = ce.ErrorCode()
		}
	}
	d.tracer.Emit(done)
	if err != nil {
		d.log.Warn("remote spawn failed", "machine", chosen.Machine, "alias", r.Alias, "err", err)
		if errors.Is(err, rpc.ErrAmbiguous) {
			// the session may exist: give the registry a moment to catch up before saying so
			time.Sleep(1500 * time.Millisecond)
			if e, ok := d.Registry.ByAlias(r.Alias); ok && e.Machine == chosen.Machine {
				res := withVia(d.remoteResult(chosen.Machine, reason, meshproto.SpawnResponse{Entity: *e}, "the connection dropped during the call, but the session did start"))
				repo.describe(&res)
				return res, chosen.Machine, nil
			}
			return hook.SpawnResult{}, chosen.Machine, &codedErr{"spawn_ambiguous", fmt.Sprintf(
				"the connection to %s dropped during the call; the session %q may or may not exist. Check `rsap ls` before starting another one", chosen.Machine, r.Alias)}
		}
		if repo != nil {
			repo.discard()
		}
		return hook.SpawnResult{}, chosen.Machine, err
	}
	// register at once so the caller can message it before the next registry broadcast
	if err := d.Registry.Put(resp.Entity); err != nil && !errors.Is(err, registry.ErrAliasTaken) {
		d.log.Warn("registering remote session", "err", err)
	}
	note := ""
	if r.AllowSpawn > 0 && resp.Entity.Grant == 0 {
		note = "the session cannot start others: rsap on " + chosen.Machine + " is too old for --allow-spawn"
	}
	res := withVia(d.remoteResult(chosen.Machine, reason, resp, note))
	repo.describe(&res)
	return res, chosen.Machine, nil
}

func (d *Daemon) remoteResult(machine string, reason rpc.Reason, resp meshproto.SpawnResponse, note string) hook.SpawnResult {
	out := hook.SpawnResult{
		Label: entity.LabelRemote, Machine: machine, Alias: resp.Entity.Alias, ID: resp.Entity.ID,
		Model: resp.Model, Agent: resp.Agent, FirstReply: resp.FirstReply, Status: resp.Entity.Status,
		Placement: string(reason), Note: note, WillTell: resp.WillTell, Branch: resp.Branch, With: resp.Entity.With(),
	}
	if resp.Branch != "" {
		out.Cwd = resp.Entity.Cwd
	}
	if e, ok := d.Registry.Get(resp.Entity.ID); ok {
		out.Peer, out.AliasPeer = d.Peers.SocketFor(*e), d.Peers.AliasSocket(e.Alias)
	}
	if resp.ReplyError && out.Note == "" {
		out.Note = "the session's first turn ended with an API error, not an answer"
	}
	return out
}

// ensureInventory refreshes the inventory of the named machine (or of every live peer when
// machine is "") if it is missing or older than rpc.StaleAfter/2.
func (d *Daemon) ensureInventory(ctx context.Context, machine string) {
	if d.Mesh == nil {
		return
	}
	var want []string
	for _, m := range d.Mesh.Reach() {
		if machine != "" && m != machine {
			continue
		}
		if e, ok := d.invFor(m); !ok || time.Since(e.At) > rpc.StaleAfter/2 {
			want = append(want, m)
		}
	}
	var wg sync.WaitGroup
	for _, m := range want {
		m := m
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			ir, err := d.RPCClient.Inventory(cctx, m)
			if err != nil {
				return
			}
			var rec inventory.Record
			if json.Unmarshal(ir.JSON, &rec) == nil {
				d.inv.put(m, rec, time.Now())
			}
		}()
	}
	wg.Wait()
}

// aliasQuorum is the synchronous alias reservation round (PRD-07 P07-R4, D18). It returns an
// alias_taken error when a majority of the alive members refused; unreachable members never refuse,
// so a partition falls back to the local reservation and the deterministic rule settles it later.
func (d *Daemon) aliasQuorum(ctx context.Context, alias string, id entity.ID) error {
	if d.Mesh == nil || alias == "" {
		return nil
	}
	asked, granted, err := d.Mesh.ReserveAliasQuorum(ctx, alias, id)
	if err != nil {
		return &codedErr{"alias_taken", fmt.Sprintf("alias %q is already in use (refused by %d of %d members)", alias, asked-granted, asked)}
	}
	return nil
}

// aliasRenamed tells the session that lost an alias race what happened (PRD-07 P07-R4): a short
// cross-session message from @rsap, through the router like any other line.
func (d *Daemon) aliasRenamed(e entity.Entity, old string) {
	d.auditAliasRenamed(e, old)
	text := fmt.Sprintf("Your alias %q was also claimed by a session on another machine that claimed it first. "+
		"This session is now %q; use that name to address it. Nothing else changed.", old, e.Alias)
	d.tellSession(e.ID, text, func(res string) {
		d.log.Info("told a session its alias was renamed", "id", e.ID, "old", old, "new", e.Alias, "result", res)
	})
}

// controlSocket is the peer socket of @rsap, by the name that a session can answer to.
func (d *Daemon) controlSocket() string { return filepath.Join(d.cfg.PeersDir(), "rsap.sock") }

// messageLine is a cross-session message as Claude Code writes it. msgID may be "".
func messageLine(msgID, from, name, text string) []byte {
	m := map[string]any{
		"msgV": 1, "type": "user", "priority": "next", "from": from,
		"message": map[string]any{"role": "user", "content": fmt.Sprintf(
			`<cross-session-message from="%s" from-name="%s">%s</cross-session-message>`, escapeAttr(from), escapeAttr(name), escapeBody(text))},
	}
	if msgID != "" {
		m["msg_id"] = msgID
	}
	b, _ := json.Marshal(m)
	return b
}

// tellSession sends a session a message from @rsap, in the background. done (may be nil) gets the router's answer.
func (d *Daemon) tellSession(id entity.ID, text string, done func(res string)) {
	body := messageLine("", "uds:"+d.controlSocket(), "rsap", text)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		res := d.Router.HandleEnv(ctx, string(id), body, router.Envelope{Control: true})
		if done != nil {
			done(string(res))
		}
	}()
}
