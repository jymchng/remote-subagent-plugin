package daemon

import (
	"strings"

	"github.com/jymchng/remote-subagent-plugin/internal/config"
	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/router"
)

// ReloadReport is the answer to SIGHUP and `rsap config reload` (PRD-16 P16-R4).
type ReloadReport struct {
	File    string          `json:"file"`
	Applied []config.Change `json:"applied"`           // hot settings now in force
	Restart []config.Change `json:"restart,omitempty"` // changed settings that take a restart
	Error   string          `json:"error,omitempty"`   // the file or environment is invalid: nothing applied
	Code    string          `json:"code,omitempty"`    // "bad_config" with Error
}

// Reload reads config.toml again and applies the settings that are safe to change in a running
// daemon: limits.max_entities, spool.min_free, delivery.*, link.weight_*, log.level and log.payloads. A setting is applied
// only when its value differs from the last load, so a reload does not undo `rsap log-level`
// unless log.level itself changed. Other changed settings are listed as needing a restart and
// keep their running value. An invalid file applies nothing.
func (d *Daemon) Reload() ReloadReport {
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()
	r := ReloadReport{File: config.File(d.cfg.Home), Applied: []config.Change{}}
	next, err := config.Load(d.cfg.Home)
	if err != nil {
		r.Error, r.Code = strings.ReplaceAll(err.Error(), "\n", "; "), "bad_config"
		d.log.Error("config reload refused: nothing changed", "component", "daemon", "err", r.Error)
		return r
	}
	for _, c := range next.Diff(d.settings) {
		if !c.Hot {
			r.Restart = append(r.Restart, c)
			continue
		}
		d.applyHot(next, c.Name)
		r.Applied = append(r.Applied, c)
		d.log.Warn("setting reloaded", "component", "daemon", "setting", c.Name, "from", c.From, "to", c.To)
	}
	for _, c := range r.Restart {
		d.log.Warn("setting changed: restart the daemon to apply it", "component", "daemon", "setting", c.Name, "from", c.From, "to", c.To)
	}
	// Remember the hot values only: a structural change stays pending, and is reported again by
	// the next reload, until a restart.
	merged := d.settings
	if len(r.Applied) > 0 {
		merged = next.With(d.settings, func(v config.Value) bool { return !v.Hot })
	}
	d.settings = merged
	return r
}

// applyWeights sets the link's class weights (P06-R5) from s. They are process-wide: every link
// of this daemon uses them from its next frame.
func (d *Daemon) applyWeights(s *config.Settings) {
	if err := link.SetWeights(int(s.Int("link.weight_reg")), int(s.Int("link.weight_msg")),
		int(s.Int("link.weight_rpc")), int(s.Int("link.weight_bulk"))); err != nil {
		d.log.Error("link weights not changed", "component", "daemon", "err", err)
	}
}

// applyPacing sets the paced delivery (PRD-23) from s.
func (d *Daemon) applyPacing(s *config.Settings) {
	d.Router.SetPacing(router.Pacing{Interval: s.Duration("delivery.interval"),
		MaxBatch: int(s.Int("delivery.max_batch_bytes")), MaxQueue: int(s.Int("delivery.inbox_max"))})
}

func (d *Daemon) applyHot(s *config.Settings, name string) {
	switch name {
	case "limits.max_entities":
		d.Spawner.SetMaxEntities(int(s.Int(name)))
	case "spool.min_free":
		if d.Spool != nil {
			d.Spool.SetMinFreeDisk(uint64(s.Int(name)))
		}
	case "link.weight_reg", "link.weight_msg", "link.weight_rpc", "link.weight_bulk":
		d.applyWeights(s)
	case "delivery.interval", "delivery.max_batch_bytes", "delivery.inbox_max":
		d.applyPacing(s)
	case "delivery.receipt_ttl":
		d.receipts.setTTL(s.Duration(name))
	case "log.level":
		if l, err := obs.ParseLevel(s.String(name)); err == nil {
			d.cfg.LogControl.Level.Set(l)
		}
	case "log.payloads":
		d.cfg.LogControl.SetPayloads(s.Bool(name), d.log)
	}
}
