package daemon

import (
	"context"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// Audit trail wiring (PRD-22 P22-R3). The records themselves are written where the operations
// happen: the spawner (spawn, stop), pki (init, token, join, renew, revoke, unrevoke, replace,
// revocation lists received), mesh (alias grants and cancellations). This file gives the daemon the
// shared Log for its home, records alias renames, and prunes old files on a timer.

// AuditFor is the audit trail of an RSAP home, attributed to machine. Every package that records
// into that home gets the same Log (audit.For), so records from one process never interleave
// within a line.
func AuditFor(home, machine string) *audit.Log {
	l := audit.For(home)
	l.SetMachine(machine)
	return l
}

// Audit is this daemon's audit trail.
func (d *Daemon) Audit() *audit.Log { return AuditFor(d.cfg.Home, d.cfg.Machine) }

// auditAliasRenamed records that the deterministic rule renamed one of this machine's sessions
// after a clash (PRD-07 P07-R4). The actor is the machine: nobody asked for it.
func (d *Daemon) auditAliasRenamed(e entity.Entity, old string) {
	_ = d.Audit().Record(audit.Event{Op: audit.OpAliasRename, ActorMachine: d.cfg.Machine, Target: string(e.ID),
		Alias: e.Alias, OldAlias: old, Detail: "alias clash settled by the claim order"})
}

// auditPruneEvery is how often old audit files are deleted when nothing is being recorded.
const auditPruneEvery = 6 * time.Hour

// auditLoop deletes audit files older than 90 days, also on a daemon that records nothing for weeks.
func (d *Daemon) auditLoop(ctx context.Context) {
	l := d.Audit()
	l.Prune()
	t := time.NewTicker(auditPruneEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.Prune()
		}
	}
}
