package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCmdMigrateExitCodes(t *testing.T) {
	h, err := os.MkdirTemp("/tmp", "rc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(h)
	t.Setenv("RSAP_HOME", h)
	t.Setenv("RSAP_MACHINE", "alpha")
	t.Setenv("PATH", t.TempDir())
	run := func(args ...string) (int, string, string) {
		var o, e bytes.Buffer
		c := cmdMigrate(args, &o, &e)
		return c, o.String(), e.String()
	}
	// nothing found: exit 0
	if c, out, _ := run("--yes"); c != ExitOK || !strings.Contains(out, "Nothing to migrate") {
		t.Fatalf("nothing found: %d %s", c, out)
	}
	// usage
	if c, _, _ := run("extra"); c != ExitUsage {
		t.Fatalf("usage: %d", c)
	}
	if c, _, _ := run("--bogus"); c != ExitUsage {
		t.Fatalf("bad flag: %d", c)
	}
	os.WriteFile(filepath.Join(h, "local.json"), []byte(`{"remotes":{"b":{"host":"h","port":1}}}`), 0o600)
	// dry run changes nothing
	if c, out, _ := run("--dry-run"); c != ExitOK || !strings.Contains(out, "dry run") || pathExists(filepath.Join(h, "pki")) {
		t.Fatalf("dry-run: %d %s", c, out)
	}
	// without --yes and without a terminal: refused with ExitAuth, nothing written
	if c, _, e := run(); c != ExitAuth || !strings.Contains(e, "--yes") || pathExists(filepath.Join(h, "backup-v1")) {
		t.Fatalf("no confirmation: %d %s", c, e)
	}
	if c, _, e := run("--yes"); c != ExitOK {
		t.Fatalf("migrate: %d %s", c, e)
	}
	if c, out, _ := run("--yes"); c != ExitOK || !strings.Contains(out, "already migrated") {
		t.Fatalf("again: %d %s", c, out)
	}
	if c, _, _ := run("--rollback", "--yes"); c != ExitOK {
		t.Fatalf("rollback: %d", c)
	}
	if c, _, _ := run("--rollback", "--yes"); c != ExitNotFound {
		t.Fatalf("second rollback: %d", c)
	}
}

func pathExists(p string) bool { _, err := os.Lstat(p); return err == nil }
