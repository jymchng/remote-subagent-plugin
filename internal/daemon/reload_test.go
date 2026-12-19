package daemon

import (
	"os"
	"path/filepath"
	"testing"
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
