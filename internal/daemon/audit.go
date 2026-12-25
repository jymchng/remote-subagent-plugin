package daemon

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/wheel"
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
	t := wheel.NewTicker(auditPruneEvery)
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

// SecureHome makes RSAP_HOME private (0700) and returns what it changed. The spool, the dedup
// store and the registry are written by pebble and os.CreateTemp with modes the umask decides
// (0644 under the usual 022), and they hold message lines; the audit trail names every machine. All
// of that is private only because the home is. `mkdir -p` (the installer, a user) creates the home
// 0755, and daemon.New's MkdirAll does not tighten an existing directory (threat review S-3).
// A home that is a symlink is followed: the user chose where it lives.
func SecureHome(home string) (changed bool, err error) {
	st, err := os.Stat(home)
	if err != nil {
		return false, err
	}
	if !st.IsDir() {
		return false, fmt.Errorf("RSAP_HOME %s is not a directory", home)
	}
	if st.Mode().Perm() == 0o700 {
		return false, nil
	}
	if err := os.Chmod(home, 0o700); err != nil {
		return false, fmt.Errorf("RSAP_HOME %s has mode %04o and cannot be made private: %w", home, st.Mode().Perm(), err)
	}
	return true, nil
}
