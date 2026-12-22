package daemon

import (
	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTOML(t *testing.T, home, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A reload applies a hot setting only when config.toml changed it, so it does not undo
// `rsap log-level`; a structural change stays pending and is reported again until a restart.
func TestReloadAppliesOnlyWhatChanged(t *testing.T) {
	r := newRig(t, nil)
	d := r.d
	home := r.cfg.Home
	if lvl, err := d.SetLogLevel("debug"); err != nil || lvl != "debug" {
		t.Fatalf("log-level: %q %v", lvl, err)
	}
	writeTOML(t, home, "[limits]\nmax_entities = 3\n[otel]\nendpoint = \"http://127.0.0.1:1\"\n")
	rep := d.Reload()
	if rep.Error != "" || len(rep.Applied) != 1 || rep.Applied[0].Name != "limits.max_entities" {
		t.Fatalf("first reload: %+v", rep)
	}
	if len(rep.Restart) != 1 || rep.Restart[0].Name != "otel.endpoint" {
		t.Fatalf("restart: %+v", rep.Restart)
	}
	if got := d.Spawner.MaxEntities(); got != 3 {
		t.Fatalf("max entities = %d", got)
	}
	if lvl, _ := d.SetLogLevel(""); lvl != "debug" {
		t.Fatalf("a reload that did not touch log.level reset it to %q", lvl)
	}
	// Same file again: nothing to apply, the structural change still pending.
	rep = d.Reload()
	if len(rep.Applied) != 0 || len(rep.Restart) != 1 {
		t.Fatalf("second reload: %+v", rep)
	}
	// log.level changed in the file: now it is applied.
	writeTOML(t, home, "[limits]\nmax_entities = 3\n[log]\nlevel = \"error\"\n")
	rep = d.Reload()
	if len(rep.Applied) != 1 || rep.Applied[0].Name != "log.level" || len(rep.Restart) != 0 {
		t.Fatalf("third reload: %+v", rep)
	}
	if lvl, _ := d.SetLogLevel(""); lvl != "error" {
		t.Fatalf("level = %q", lvl)
	}
	// A bad file applies nothing, not even its valid lines.
	writeTOML(t, home, "[limits]\nmax_entities = 9\n[log]\nlevel = \"loud\"\n")
	rep = d.Reload()
	if rep.Code != "bad_config" || len(rep.Applied) != 0 || d.Spawner.MaxEntities() != 3 {
		t.Fatalf("bad file: %+v, max %d", rep, d.Spawner.MaxEntities())
	}
}

// link.weight_* reload into the link's schedule.
func TestReloadAppliesLinkWeights(t *testing.T) {
	t.Cleanup(func() {
		link.SetWeights(link.DefaultWeightReg, link.DefaultWeightMsg, link.DefaultWeightRPC, link.DefaultWeightBulk)
	})
	r := newRig(t, nil)
	writeTOML(t, r.cfg.Home, "[link]\nweight_msg = 8\nweight_bulk = 3\n")
	rep := r.d.Reload()
	if rep.Error != "" || len(rep.Applied) != 2 {
		t.Fatalf("reload: %+v", rep)
	}
	if reg, msg, rpc, bulk := link.Weights(); reg != 1 || msg != 8 || rpc != 2 || bulk != 3 {
		t.Fatalf("weights %d %d %d %d", reg, msg, rpc, bulk)
	}
	writeTOML(t, r.cfg.Home, "[link]\nweight_msg = 17\n")
	if rep := r.d.Reload(); rep.Code != "bad_config" {
		t.Fatalf("weight 17 accepted: %+v", rep)
	}
}

// delivery.* reloads into the router's pacing.
func TestReloadAppliesPacing(t *testing.T) {
	r := newRig(t, nil)
	if r.d.Router.Paced() {
		t.Fatal("a daemon without settings is paced")
	}
	writeTOML(t, r.cfg.Home, "[delivery]\ninterval = \"2s\"\nreceipt_ttl = \"1h\"\n")
	if rep := r.d.Reload(); rep.Error != "" || len(rep.Applied) != 2 || !r.d.Router.Paced() || r.d.receipts.ttl != time.Hour {
		t.Fatalf("%+v paced=%v ttl=%v", rep, r.d.Router.Paced(), r.d.receipts.ttl)
	}
	writeTOML(t, r.cfg.Home, "[delivery]\ninterval = \"0s\"\n")
	if rep := r.d.Reload(); rep.Error != "" || r.d.Router.Paced() {
		t.Fatalf("%+v", rep)
	}
	writeTOML(t, r.cfg.Home, "[delivery]\ninterval = \"soon\"\n")
	if rep := r.d.Reload(); rep.Code != "bad_config" {
		t.Fatalf("a bad interval was accepted: %+v", rep)
	}
}
