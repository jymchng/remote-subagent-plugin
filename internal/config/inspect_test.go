package config

import (
	"testing"
	"time"
)

func TestInspectSettings(t *testing.T) {
	home := t.TempDir()
	s, err := LoadEnv(home, env(nil))
	if err != nil || !s.Bool("inspect.raw") || s.Duration("inspect.stuck_after") != 10*time.Minute || s.Int("inspect.max_streams") != 32 {
		t.Fatalf("the defaults: %v", err)
	}
	write(t, home, "config.toml", "[inspect]\nraw = false\nstuck_after = \"0\"\nmax_streams = 2\n")
	n, err := LoadEnv(home, env(nil))
	if err != nil || n.Bool("inspect.raw") || n.Duration("inspect.stuck_after") != 0 || n.Int("inspect.max_streams") != 2 {
		t.Fatalf("not read: %v", err)
	}
	for _, d := range n.Diff(s) {
		if !d.Hot {
			t.Errorf("%s needs a restart", d.Name)
		}
	}
	for _, bad := range []string{"max_streams = 0", "stuck_after = \"soon\"", "raw = \"maybe\""} {
		write(t, home, "config.toml", "[inspect]\n"+bad+"\n")
		if _, err := LoadEnv(home, env(nil)); err == nil {
			t.Errorf("%s is accepted", bad)
		}
	}
}
