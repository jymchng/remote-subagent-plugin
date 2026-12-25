package daemon

import (
	"context"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/wheel"
)

// Certificate renewal (PRD-04 P04-R5): machine certificates last 90 days and the daemon replaces its
// own once 60 have passed. The founder signs for itself; every other machine asks the founder over
// the mesh and keeps trying, so the founder may be away for up to a month.

// signRenewal is the mesh's renewal handler: nil on every machine but the founder.
func (d *Daemon) signRenewal() func([]byte) ([]byte, error) {
	if d.signer == nil {
		return nil
	}
	return d.signer.HandleRenew
}

// renewFounder renews the founder's own certificate if it is due.
func (d *Daemon) renewFounder() {
	if d.signer != nil && d.Identity.RenewalDue() {
		d.noteRenewal(d.signer.RenewSelf())
	}
}

func (d *Daemon) renewLoop(ctx context.Context) {
	every := d.cfg.RenewEvery
	if every <= 0 {
		every = time.Minute
	}
	t := wheel.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !d.Identity.RenewalDue() {
			continue
		}
		if d.signer != nil {
			d.renewFounder()
		} else {
			err := d.renewOverMesh(ctx)
			if ctx.Err() != nil {
				return
			}
			d.noteRenewal(err)
		}
		if !d.Identity.RenewalDue() {
			d.Mesh.AnnounceRegistry()
		}
	}
}

func (d *Daemon) renewOverMesh(ctx context.Context) error {
	req, err := d.Identity.RenewRequest()
	if err != nil {
		return err
	}
	resp, err := d.Mesh.RenewCert(ctx, req)
	if err != nil {
		return err
	}
	return d.Identity.InstallRenewed(resp)
}

// noteRenewal records the outcome for `rsap status` and logs it, a repeated failure only once.
func (d *Daemon) noteRenewal(err error) {
	if err == nil {
		d.certErr.Store(nil)
		d.log.Info("certificate renewed", "expires", d.Identity.NotAfter())
		return
	}
	msg := err.Error()
	if old := d.certErr.Swap(&msg); old == nil || *old != msg {
		d.log.Warn("certificate renewal failed; will keep trying", "expires", d.Identity.NotAfter(), "err", err)
	}
}

// certStatus is the expiry of this machine's certificate and the last renewal failure, if any.
func (d *Daemon) certStatus() (expires, failure string) {
	if d.Identity == nil {
		return "", ""
	}
	if p := d.certErr.Load(); p != nil {
		failure = *p
	}
	return d.Identity.NotAfter().UTC().Format(time.RFC3339), failure
}
