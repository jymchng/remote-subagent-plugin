package daemon

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/mesh"
)

// GuestMode makes the daemon an SSH guest (PRD-35 P35-R8, R9). It runs sessions, spools their messages and samples
// the machine like any other, but has one link, to its sponsor, over a unix socket.
type GuestMode struct {
	MeshID   string
	Sponsor  string
	Socket   string
	NoAuto   bool          // `--machine auto` never chooses it
	IdleExit time.Duration // 0: never
	OnIdle   func()        // called once when IdleExit has passed
}

func (d *Daemon) guestMesh(cfg *mesh.Config) error {
	g := d.cfg.Guest
	if err := probeAdmin(d.cfg.AdminSocket()); err != nil { // before the socket of a running guest is replaced
		return err
	}
	if err := os.Remove(g.Socket); err != nil && !os.IsNotExist(err) {
		return err
	}
	old := umask(0o177)
	ln, err := net.Listen("unix", g.Socket)
	umask(old)
	if err != nil {
		return err
	}
	cfg.Peers, cfg.ListenAddr, cfg.Listener = nil, "", ln
	cfg.NoListen, cfg.NoGossipDial, cfg.ReachEvery = true, true, 0
	cfg.JoinRPC, cfg.SignRenewal = nil, nil
	cfg.ServerTLS = d.Identity.GuestServerTLS(func() string { return g.Sponsor })
	return nil
}

// guestIdle ends a guest that nobody uses (P35-R19).
func (d *Daemon) guestIdle(ctx context.Context) {
	g := d.cfg.Guest
	if g.IdleExit <= 0 || g.OnIdle == nil {
		return
	}
	t := time.NewTicker(max(g.IdleExit/10, 50*time.Millisecond))
	defer t.Stop()
	used := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if d.Mesh.Linked(g.Sponsor) || d.runningHere() > 0 {
			used = time.Now()
		} else if time.Since(used) >= g.IdleExit {
			d.log.Info("no sessions and no sponsor: the guest ends", "idle", g.IdleExit)
			g.OnIdle()
			return
		}
	}
}

// runningHere counts this machine's background sessions that run.
func (d *Daemon) runningHere() (n int) {
	for _, e := range d.Registry.Snapshot().All() {
		if e.Machine == d.cfg.Machine && e.Role == entity.RoleBG && (e.Status == entity.StatusBusy || e.Status == entity.StatusIdle) {
			n++
		}
	}
	return n
}

// expandHome replaces a leading ~/ .
func expandHome(p string) string {
	if len(p) > 1 && p[:2] == "~/" {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}
