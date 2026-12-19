package config

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func write(t *testing.T, home, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestDefaultsWithoutAFile(t *testing.T) {
	s, err := LoadEnv(t.TempDir(), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Int("limits.max_entities"); got != 20000 {
		t.Fatalf("max_entities = %d", got)
	}
	if got := s.Get("hook.addr"); got.Text != "127.0.0.1:47318" || got.Source != "default" {
		t.Fatalf("hook.addr = %+v", got)
	}
	if s.Bool("obs.off") || len(s.List("machine.tags")) != 0 {
		t.Fatal("bad defaults")
	}
}

func TestFileThenEnvPrecedence(t *testing.T) {
	home := t.TempDir()
	write(t, home, "config.toml", `# comment
[machine]
name = "gpu1"   # trailing comment
tags = ["gpu", 'fast']

[limits]
max_entities = 1_000

[log]
level = "DEBUG"
payloads = true
`)
	s, err := LoadEnv(home, env(map[string]string{"RSAP_LIMITS_MAX_ENTITIES": "7", "RSAP_MAX_ENTITIES": "9"}))
	if err != nil {
		t.Fatal(err)
	}
	if v := s.Get("machine.name"); v.Text != "gpu1" || v.Source != "file" || v.Origin != "config.toml:3" {
		t.Fatalf("machine.name = %+v", v)
	}
	if got := s.List("machine.tags"); strings.Join(got, ",") != "gpu,fast" {
		t.Fatalf("tags = %v", got)
	}
	// The canonical variable wins over the legacy one, and both over the file.
	if v := s.Get("limits.max_entities"); v.Text != "7" || v.Source != "env" || v.Origin != "RSAP_LIMITS_MAX_ENTITIES" {
		t.Fatalf("max_entities = %+v", v)
	}
	if s.String("log.level") != "debug" || !s.Bool("log.payloads") {
		t.Fatalf("log = %q %v", s.String("log.level"), s.Bool("log.payloads"))
	}
}

func TestLegacyEnvironmentNames(t *testing.T) {
	s, err := LoadEnv(t.TempDir(), env(map[string]string{
		"RSAP_MACHINE": "m1", "RSAP_TAGS": "a, b,,c", "RSAP_CLAUDE": "/bin/claude", "RSAP_MAX_ENTITIES": "5", "RSAP_REPO": "o/r",
	}))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"machine.name": "m1", "machine.tags": "a,b,c", "claude.bin": "/bin/claude", "limits.max_entities": "5", "upgrade.repo": "o/r"} {
		if got := s.String(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestLegacyConfigJSONUnderTheTOML(t *testing.T) {
	home := t.TempDir()
	write(t, home, "config.json", `{"log_level":"warn","metrics_port":9100,"otel":{"endpoint":"http://x"}}`)
	write(t, home, "config.toml", "[metrics]\nport = 9200\n")
	s, err := LoadEnv(home, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if v := s.Get("log.level"); v.Text != "warn" || v.Origin != "config.json" {
		t.Fatalf("log.level = %+v", v)
	}
	if s.Int("metrics.port") != 9200 || s.String("otel.endpoint") != "http://x" {
		t.Fatalf("metrics.port %d otel %q", s.Int("metrics.port"), s.String("otel.endpoint"))
	}
}

// A typo names its line (PRD-16 acceptance: serve exits 2 with the line number).
func TestUnknownKeyNamesTheLine(t *testing.T) {
	for _, c := range []struct{ body, want string }{
		{"[limits]\nmax_entites = 3\n", "config.toml:2: unknown key \"max_entites\" in [limits] (did you mean limits.max_entities?)"},
		{"\n\n[lmits]\nmax_entities = 3\n", "config.toml:4: unknown section [lmits]"},
		{"[log]\nlevel = loud\n", "config.toml:2: level: unsupported value"},
		{"[log]\nlevel = \"loud\"\n", "config.toml:2: log.level: must be debug, info, warn or error"},
		{"[limits]\nmax_entities = \"3\"\n", "config.toml:2: limits.max_entities: want a integer, got a string"},
		{"[limits]\nmax_entities = 0\n", "config.toml:2: limits.max_entities: must be greater than 0"},
		{"max_entities = 3\n", "config.toml:1: key \"max_entities\" outside a [section]"},
		{"[log]\nlevel = \"info\"\nlevel = \"warn\"\n", "config.toml:3: log.level set twice (first on line 2)"},
		{"[log]\n[log]\n", "config.toml:2: section [log] repeated"},
		{"[a.b]\n", "config.toml:1: bad section name"},
		{"[machine]\ntags = [\"a\" \"b\"]\n", "config.toml:2: tags: array: want , between strings"},
		{"[machine]\nname = \"x\n", "config.toml:2: name: unterminated string"},
		{"[hook]\naddr\n", "config.toml:2: want key = value"},
	} {
		home := t.TempDir()
		write(t, home, "config.toml", c.body)
		_, err := LoadEnv(home, env(nil))
		var ce *Error
		if !errors.As(err, &ce) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err = %v, want containing %q", c.body, err, c.want)
		}
	}
}

func TestBadEnvironmentValueIsAnError(t *testing.T) {
	s, err := LoadEnv(t.TempDir(), env(map[string]string{"RSAP_SPOOL_MIN_FREE": "lots"}))
	if err == nil || !strings.Contains(err.Error(), `RSAP_SPOOL_MIN_FREE="lots"`) {
		t.Fatalf("err = %v", err)
	}
	if s.Int("spool.min_free") != 536870912 {
		t.Fatal("a bad value must leave the default")
	}
}

func TestDiffMarksHotSettings(t *testing.T) {
	home := t.TempDir()
	a, _ := LoadEnv(home, env(nil))
	write(t, home, "config.toml", "[limits]\nmax_entities = 3\n[hook]\naddr = \"127.0.0.1:1\"\n")
	b, err := LoadEnv(home, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	d := b.Diff(a)
	if len(d) != 2 || d[0].Name != "hook.addr" || d[0].Hot || d[1].Name != "limits.max_entities" || !d[1].Hot {
		t.Fatalf("diff = %+v", d)
	}
}

// The example file parses and sets nothing: every line is a comment.
func TestExampleParses(t *testing.T) {
	home := t.TempDir()
	ex := Example()
	write(t, home, "config.toml", ex)
	if _, err := LoadEnv(home, env(nil)); err != nil {
		t.Fatal(err)
	}
	// Uncommented, it parses too and changes nothing.
	on := regexp.MustCompile(`(?m)^# ([a-z_]+ = )`).ReplaceAllString(ex, "$1")
	write(t, home, "config.toml", on)
	s, err := LoadEnv(home, env(nil))
	if err != nil {
		t.Fatalf("%v\n%s", err, on)
	}
	d, _ := LoadEnv(t.TempDir(), env(nil))
	if diff := s.Diff(d); len(diff) != 0 {
		t.Fatalf("uncommented example changed %+v", diff)
	}
}

func TestEveryDefaultIsValid(t *testing.T) {
	for _, d := range Defs {
		if d.Default == "" && (d.Kind == Int || d.Kind == Bool) {
			t.Errorf("%s: no default", d.Name())
			continue
		}
		if d.Default != "" {
			if err := validate(d, d.Default); err != nil {
				t.Errorf("%s: default %q: %v", d.Name(), d.Default, err)
			}
		}
	}
}
