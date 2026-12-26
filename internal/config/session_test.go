package config

import (
	"testing"
	"time"
)

func TestSessionSettings(t *testing.T) {
	home := t.TempDir()
	s, err := LoadEnv(home, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"session.default_timeout", "session.default_idle_stop", "session.gc_after"} {
		if s.Duration(n) != 0 {
			t.Errorf("%s is on by default", n)
		}
	}
	if s.Int("session.max_running") != 0 {
		t.Error("there is a cap by default")
	}
	write(t, home, "config.toml", "[session]\ngc_after = \"14d\"\ndefault_idle_stop = \"90m\"\nmax_running = 4\n")
	n, err := LoadEnv(home, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if n.Duration("session.gc_after") != 14*24*time.Hour || n.Duration("session.default_idle_stop") != 90*time.Minute || n.Int("session.max_running") != 4 {
		t.Error("not read")
	}
	for _, d := range n.Diff(s) {
		if !d.Hot {
			t.Errorf("%s needs a restart", d.Name)
		}
	}
	for _, bad := range []string{"gc_after = \"14\"", "default_timeout = \"-1h\"", "default_idle_stop = \"10ms\"", "max_running = -1"} {
		write(t, home, "config.toml", "[session]\n"+bad+"\n")
		if _, err := LoadEnv(home, env(nil)); err == nil {
			t.Errorf("%s is accepted", bad)
		}
	}
}
