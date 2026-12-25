package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/inventory"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// Admin ops behind the PRD-16 commands machines, resolve, alias, resume, tail and spool. Every reply
// carries a stable Code and an Error on failure, like StopReply; the CLI maps Code to an exit code.

// OpError is the failure part shared by these replies.
type OpError struct {
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}

func opErr(code, format string, a ...any) OpError {
	return OpError{Code: code, Error: fmt.Sprintf(format, a...)}
}

// --- machines -------------------------------------------------------------------------------

// MachineRow is one machine of `rsap machines`. The fields after Tags are --detail.
type MachineRow struct {
	Name      string   `json:"name"`
	Self      bool     `json:"self,omitempty"`
	Known     bool     `json:"known"` // false: a member whose inventory has not arrived yet
	FreeRAM   int64    `json:"ram_free_bytes"`
	TotalRAM  int64    `json:"ram_total_bytes"`
	FreeDisk  int64    `json:"disk_free_bytes"`
	TotalDisk int64    `json:"disk_total_bytes"`
	Load1     float64  `json:"load1"`
	Tags      []string `json:"tags,omitempty"`
	SSH       string   `json:"ssh,omitempty"` // an SSH host (PRD-35): warm, or cold when no guest runs there
	Via       string   `json:"via,omitempty"` // the machine whose SSH host it is, when that is another one

	Agents []inventory.Agent `json:"agents,omitempty"` // coding agents other than Claude Code that it can run

	CPUs          float64                 `json:"cpus,omitempty"`
	CPUUtilPct    float64                 `json:"cpu_util_pct,omitempty"`
	Load5         float64                 `json:"load5,omitempty"`
	Load15        float64                 `json:"load15,omitempty"`
	OS            string                  `json:"os,omitempty"`
	Arch          string                  `json:"arch,omitempty"`
	ClaudeVersion string                  `json:"claude_version,omitempty"`
	Sessions      inventory.SessionCounts `json:"sessions"`
	RTTMs         float64                 `json:"rtt_ms,omitempty"`
	SampleAgeSec  float64                 `json:"sample_age_sec,omitempty"`
	UptimeSec     int64                   `json:"uptime_sec,omitempty"`
}

// MachinesReply answers "machines".
type MachinesReply struct {
	Machines []MachineRow `json:"machines"`
	InMesh   bool         `json:"in_mesh"`
}

func (d *Daemon) machines() MachinesReply {
	r := MachinesReply{InMesh: d.Mesh != nil}
	now := time.Now()
	for _, m := range d.machineTable() {
		row := MachineRow{Name: m.Name, Self: m.Name == d.cfg.Machine, FreeRAM: m.FreeRAM, TotalRAM: m.TotalRAM,
			FreeDisk: m.FreeDisk, TotalDisk: m.TotalDisk, Load1: m.Load, Tags: m.Tags, SSH: m.SSH, Via: m.Via}
		var rec inventory.Record
		ok := false
		if row.Self {
			rec, ok = d.Inventory.Current(), true
		} else if e, have := d.invFor(m.Name); have {
			rec, ok = e.Rec, true
		}
		if ok {
			row.Known = true
			row.CPUs, row.CPUUtilPct, row.Load5, row.Load15 = rec.EffectiveCPUs(), rec.CPUUtilPct, rec.Load5, rec.Load15
			row.OS, row.Arch, row.ClaudeVersion, row.UptimeSec = rec.OS, rec.Arch, rec.ClaudeVersion, rec.UptimeSec
			row.Agents = rec.Agents
			row.RTTMs = float64(rec.RTTUs) / 1000
			if rec.SampledAt > 0 {
				row.SampleAgeSec = now.Sub(time.UnixMilli(rec.SampledAt)).Seconds()
			}
		}
		// Session counts come from the registry, which every machine shares, so they agree with `rsap ls`.
		for _, e := range d.Registry.Snapshot().All() {
			if e.Machine != m.Name || e.Role == entity.RoleExt {
				continue
			}
			switch e.Status {
			case entity.StatusBusy:
				row.Sessions.Busy++
			case entity.StatusIdle:
				row.Sessions.Idle++
			default:
				row.Sessions.Other++
			}
		}
		r.Machines = append(r.Machines, row)
	}
	return r
}

// --- resolve --------------------------------------------------------------------------------

// ResolveReply answers "resolve": where an address leads.
type ResolveReply struct {
	OpError
	Input   string `json:"input"`
	Kind    string `json:"kind,omitempty"` // session, broadcast, machine, group
	ID      string `json:"id,omitempty"`
	Alias   string `json:"alias,omitempty"`
	Machine string `json:"machine,omitempty"`
	Label   string `json:"label,omitempty"`
	Role    string `json:"role,omitempty"`
	Status  string `json:"status,omitempty"`
	Address string `json:"address,omitempty"` // the uds: address a session on this machine writes to
	Local   bool   `json:"local,omitempty"`   // the session runs on this machine
	Cwd     string `json:"cwd,omitempty"`
	With    string `json:"with,omitempty"` // the coding agent, when it is not Claude Code
}

func (d *Daemon) resolveOp(addr string) ResolveReply {
	r := ResolveReply{Input: addr}
	dest, ok := d.resolve(addr)
	if !ok {
		r.OpError = opErr("not_found", "no session matches %q (see `rsap ls`)", addr)
		return r
	}
	switch {
	case dest == "@all":
		r.Kind = "broadcast"
		return r
	case strings.HasPrefix(dest, "@machine:"):
		r.Kind, r.Machine = "machine", strings.TrimPrefix(dest, "@machine:")
		return r
	case strings.HasPrefix(dest, groupPrefix):
		r.Kind, r.Address = "group", "uds:"+d.Peers.GroupSocket(strings.TrimPrefix(dest, groupPrefix))
		return r
	}
	e, ok := d.Registry.Get(entity.ID(dest))
	if !ok {
		r.OpError = opErr("not_found", "no session matches %q (see `rsap ls`)", addr)
		return r
	}
	r.Kind, r.ID, r.Alias, r.Machine = "session", string(e.ID), e.Alias, e.Machine
	r.Label, r.Role, r.Status = string(e.Label), string(e.Role), string(e.Status)
	r.Address, r.Local = "uds:"+d.Peers.SocketFor(*e), e.Machine == "" || e.Machine == d.cfg.Machine
	r.Cwd, r.With = e.Cwd, e.With()
	return r
}

// --- alias ----------------------------------------------------------------------------------

// AliasRow is one alias of `rsap alias ls`.
type AliasRow struct {
	Alias   string `json:"alias"`
	ID      string `json:"id"`
	Machine string `json:"machine"`
	Status  string `json:"status"`
}

// AliasReply answers "alias".
type AliasReply struct {
	OpError
	Aliases  []AliasRow `json:"aliases,omitempty"`
	ID       string     `json:"id,omitempty"`
	Alias    string     `json:"alias,omitempty"`
	OldAlias string     `json:"old_alias,omitempty"`
}

func (d *Daemon) aliasOp(ctx context.Context, req adminRequest) AliasReply {
	switch req.Sub {
	case "ls":
		var r AliasReply
		for _, e := range d.Registry.Snapshot().All() {
			if e.Alias != "" && e.Role != entity.RoleExt {
				r.Aliases = append(r.Aliases, AliasRow{Alias: e.Alias, ID: string(e.ID), Machine: e.Machine, Status: string(e.Status)})
			}
		}
		sort.Slice(r.Aliases, func(i, j int) bool { return r.Aliases[i].Alias < r.Aliases[j].Alias })
		return r
	case "set", "rm":
	default:
		return AliasReply{OpError: opErr("bad_request", "unknown alias subcommand %q (want set, rm or ls)", req.Sub)}
	}
	dest, ok := d.resolve(req.To)
	e, found := d.Registry.Get(entity.ID(dest))
	if !ok || !found {
		return AliasReply{OpError: opErr("not_found", "no session matches %q (see `rsap ls`)", req.To)}
	}
	r := AliasReply{ID: string(e.ID), OldAlias: e.Alias}
	if e.Role == entity.RoleExt {
		r.OpError = opErr("bad_request", "%s is not a session", e.ID)
		return r
	}
	// Only the owner writes an entity (PRD-07): another machine's session is renamed there.
	if e.Machine != "" && e.Machine != d.cfg.Machine {
		r.OpError = opErr("not_owner", "%s runs on %s: run `rsap alias %s` on that machine", e.ID, e.Machine, req.Sub)
		return r
	}
	alias := ""
	if req.Sub == "set" {
		alias = strings.TrimPrefix(entity.StripLabel(req.Alias), "@")
		if err := entity.ValidAlias(alias); err != nil {
			r.OpError = opErr("bad_alias", "%q cannot be an alias: use 1-32 lowercase letters, digits, '-' or '_', starting with a letter or digit, and not rsap or all", req.Alias)
			return r
		}
		if alias == e.Alias {
			r.Alias = alias
			return r
		}
		if holder, held := d.Registry.AliasHeld(alias); held && holder != e.ID {
			r.OpError = opErr("alias_taken", "alias %q is already in use by %s", alias, holder)
			return r
		}
		// The same mesh-wide reservation as a spawn (PRD-07 P07-R4).
		if err := d.aliasQuorum(ctx, alias, e.ID); err != nil {
			r.OpError = opErr("alias_taken", "%v", err)
			return r
		}
	} else if e.Alias == "" {
		return r // nothing to remove
	}
	err := d.Registry.Update(e.ID, func(x *entity.Entity) { x.Alias = alias })
	if errors.Is(err, registry.ErrAliasTaken) {
		r.OpError = opErr("alias_taken", "alias %q is already in use", alias)
		return r
	} else if err != nil {
		r.OpError = opErr("internal", "%v", err)
		return r
	}
	r.Alias = alias
	_ = d.Audit().Record(audit.Event{Op: audit.OpAliasSet, ActorMachine: d.cfg.Machine, ActorEntity: "rsap-cli",
		Target: string(e.ID), Alias: alias, OldAlias: r.OldAlias, Result: audit.ResultOK})
	return r
}

// --- resume ---------------------------------------------------------------------------------

// DefaultResumeText is the prompt `rsap resume` sends when none is given: a resume always carries
// one (`claude --bg --resume <uuid> "<msg>"`).
const DefaultResumeText = "[RSAP] This session was resumed by `rsap resume`. Continue where you left off; if nothing is unfinished, wait for messages."

// ResumeReply answers "resume".
type ResumeReply struct {
	OpError
	ID     string `json:"id,omitempty"`
	Alias  string `json:"alias,omitempty"`
	Result string `json:"result,omitempty"` // resumed, not_stopped, or the delivery result
}

// resumeOp wakes a stopped session by sending it a message: the router's waker stops nothing,
// waits for nothing and runs `claude --bg --resume` (PRD-11 P11-R7), on whichever machine owns it.
func (d *Daemon) resumeOp(ctx context.Context, addr, text string) ResumeReply {
	dest, ok := d.resolve(addr)
	e, found := d.Registry.Get(entity.ID(dest))
	if !ok || !found {
		return ResumeReply{OpError: opErr("not_found", "no session matches %q (see `rsap ls`)", addr)}
	}
	r := ResumeReply{ID: string(e.ID), Alias: e.Alias}
	switch {
	case e.Role == entity.RoleFG:
		r.OpError = opErr("foreground_session", "%s is a foreground session: resume it in its terminal", e.ID)
		return r
	case e.Role == entity.RoleExt:
		r.OpError = opErr("bad_request", "%s is not a session", e.ID)
		return r
	case e.Status != entity.StatusStopped:
		r.Result = "not_stopped"
		return r
	}
	code, why := "", ""
	if e.Machine == d.cfg.Machine {
		if err := d.life.refuse(e.ID); err != nil {
			code, why = errCode(err), err.Error()
		}
	} else if d.Mesh != nil {
		code, why = d.refusedThere(ctx, *e)
	}
	if code != "" {
		r.OpError = OpError{Code: code, Error: why}
		return r
	}
	if text == "" {
		text = DefaultResumeText
	}
	s := d.send(ctx, string(e.ID), text)
	switch s.Result {
	case "delivered", "queued", "woken", "ok":
		r.Result = "resumed"
	default:
		r.Result = s.Result
		r.OpError = opErr("resume_failed", "%s could not be resumed: %s %s", e.ID, s.Result, strings.TrimSpace(s.Error+" "+s.Detail))
	}
	return r
}

// --- tail -----------------------------------------------------------------------------------

// tailOp streams span events (NDJSON, one obs.Event per line) until the client closes the
// connection. With To set, only events for that session are sent. It owns c.
func (d *Daemon) tailOp(ctx context.Context, c net.Conn, to string) {
	defer c.Close()
	want := ""
	if to != "" {
		dest, ok := d.resolve(to)
		if !ok || strings.HasPrefix(dest, "@") {
			b, _ := json.Marshal(opErr("not_found", "no session matches %q (see `rsap ls`)", to))
			c.Write(append(b, '\n'))
			return
		}
		want = dest
	}
	if !obs.Enabled() {
		b, _ := json.Marshal(opErr("tracing_off", "tracing is off on this daemon (RSAP_OBS_OFF): nothing to tail"))
		c.Write(append(b, '\n'))
		return
	}
	events, cancel := d.tracer.Subscribe(1024)
	defer cancel()
	// A first line says the watch is in place, so a caller (or a test) knows that every event
	// from here on is seen.
	if _, err := c.Write([]byte(`{"event":"tail_started"}` + "\n")); err != nil {
		return
	}
	gone := make(chan struct{})
	go func() { // the client hangs up: stop
		_, _ = bufio.NewReader(c).ReadByte()
		close(gone)
	}()
	w := bufio.NewWriter(c)
	for {
		select {
		case <-ctx.Done():
			return
		case <-gone:
			return
		case ev := <-events:
			if want != "" && ev.Entity != want {
				continue
			}
			b, _ := json.Marshal(ev)
			w.Write(append(b, '\n'))
			// flush when nothing else is waiting, so a burst goes out in one write
			if len(events) == 0 {
				if err := w.Flush(); err != nil {
					return
				}
			}
		}
	}
}

// --- spool ----------------------------------------------------------------------------------

// SpoolRow is one destination with queued messages.
type SpoolRow struct {
	Dest         string  `json:"dest"`
	Alias        string  `json:"alias,omitempty"`
	Depth        int     `json:"depth"`
	Bytes        int64   `json:"bytes"`
	OldestAgeSec float64 `json:"oldest_age_sec"`
}

// SpoolReply answers "spool" (ls, stats, purge).
type SpoolReply struct {
	OpError
	Dests      []SpoolRow `json:"dests,omitempty"`
	TotalDepth int        `json:"total_depth"`
	TotalBytes int64      `json:"total_bytes"`
	Appends    uint64     `json:"appends,omitempty"`
	Acks       uint64     `json:"acks,omitempty"`
	Expired    uint64     `json:"expired,omitempty"`
	Rejected   uint64     `json:"rejected,omitempty"`
	Replayed   int        `json:"replayed,omitempty"`
	Purged     int        `json:"purged,omitempty"`
	DryRun     bool       `json:"dry_run,omitempty"`
}

func (d *Daemon) spoolOp(req adminRequest) SpoolReply {
	if d.Spool == nil {
		return SpoolReply{OpError: opErr("not_in_mesh", "this machine is not in a mesh: it has no spool (messages to its own sessions are never queued)")}
	}
	st := d.Spool.Stats()
	r := SpoolReply{TotalDepth: st.TotalDepth, TotalBytes: st.TotalBytes, Appends: st.Appends, Acks: st.Acks,
		Expired: st.Expired, Rejected: st.Rejected, Replayed: st.Replayed}
	for dest, ds := range st.Dests {
		row := SpoolRow{Dest: string(dest), Depth: ds.Depth, Bytes: ds.Bytes, OldestAgeSec: ds.OldestAge.Seconds()}
		if e, ok := d.Registry.Get(dest); ok {
			row.Alias = e.Alias
		}
		r.Dests = append(r.Dests, row)
	}
	sort.Slice(r.Dests, func(i, j int) bool { return r.Dests[i].Dest < r.Dests[j].Dest })
	switch req.Sub {
	case "ls", "stats":
		return r
	case "purge":
	default:
		r.OpError = opErr("bad_request", "unknown spool subcommand %q (want ls, stats or purge)", req.Sub)
		return r
	}
	var targets []entity.ID
	if req.All {
		for _, row := range r.Dests {
			targets = append(targets, entity.ID(row.Dest))
		}
	} else {
		dest, ok := d.resolve(req.To)
		if !ok || strings.HasPrefix(dest, "@") {
			dest = strings.TrimPrefix(req.To, "uds:") // a session that is gone may still have a queue
		}
		if _, queued := st.Dests[entity.ID(dest)]; !queued {
			r.OpError = opErr("not_found", "nothing is queued for %q (see `rsap spool ls`)", req.To)
			return r
		}
		targets = []entity.ID{entity.ID(dest)}
	}
	keep := r.Dests[:0]
	for _, row := range r.Dests {
		for _, t := range targets {
			if row.Dest == string(t) {
				keep = append(keep, row)
				r.Purged += row.Depth
			}
		}
	}
	r.Dests, r.DryRun = keep, req.DryRun
	if req.DryRun {
		return r
	}
	r.Purged = 0
	for _, t := range targets {
		d.receipts.drop(t, "purged")
		n, err := d.Spool.Purge(t)
		r.Purged += n
		res, detail := audit.ResultOK, fmt.Sprintf("%d messages", n)
		if err != nil {
			res, detail = audit.ResultError, err.Error()
			r.OpError = opErr("internal", "purge %s: %v", t, err)
		}
		_ = d.Audit().Record(audit.Event{Op: audit.OpSpoolPurge, ActorMachine: d.cfg.Machine, ActorEntity: "rsap-cli",
			Target: string(t), Result: res, Detail: detail})
	}
	return r
}
