package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// P07-R8 through the daemon: a session spawned before a restart is in registry.db, and the restarted
// daemon (same Home) has it back under the same ID and alias without anyone re-announcing it.
func TestRegistrySurvivesDaemonRestart(t *testing.T) {
	r := newRig(t, nil)
	_, e := r.spawnVia("persisted")
	before, ok := r.d.Registry.ByAlias("persisted")
	if !ok || before.ID != e.ID {
		t.Fatalf("setup: %+v %v", before, ok)
	}
	r.d.Close() // saves a final time

	if _, err := os.Stat(filepath.Join(r.cfg.Home, "registry.db")); err != nil {
		t.Fatalf("no registry.db after shutdown: %v", err)
	}
	// Start the next daemon with NO reconcile help from claude: the entity must come from the file.
	cfg := r.cfg
	cfg.SpawnerConfig = nil
	d2, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := d2.Registry.Load(cfg.RegistryFile()); err != nil {
		t.Fatal(err)
	}
	got, ok := d2.Registry.ByAlias("persisted")
	if !ok || got.ID != before.ID || got.AliasAt != before.AliasAt {
		t.Fatalf("after restart: %+v %v, want %s with AliasAt %d", got, ok, before.ID, before.AliasAt)
	}
	d2.Close()
}

// A corrupt registry.db never stops the daemon: it starts empty and the bad file is kept aside.
func TestCorruptRegistryFileDoesNotStopTheDaemon(t *testing.T) {
	r := newRig(t, nil)
	r.d.Close()
	path := r.cfg.RegistryFile()
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	d2, err := New(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := d2.Start(ctx); err != nil {
		t.Fatalf("a corrupt registry.db stopped the daemon: %v", err)
	}
	defer d2.Close()
	if m, _ := filepath.Glob(path + ".corrupt-*"); len(m) != 1 {
		t.Fatalf("bad file not kept aside: %v", m)
	}
}
