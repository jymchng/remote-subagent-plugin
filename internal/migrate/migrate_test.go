package migrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// home makes a short throwaway RSAP_HOME under /tmp (unix socket paths are length limited)
// and copies the named parts of testdata/v1 into it.
func home(t *testing.T, parts ...string) string {
	t.Helper()
	h, err := os.MkdirTemp("/tmp", "rm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(h) })
	for _, p := range parts {
		copyTree(t, filepath.Join("testdata", "v1", p), filepath.Join(h, p))
	}
	return h
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		st, _ := d.Info()
		mode := st.Mode().Perm()
		// Git records only the executable bit, so a fixture checked out in CI comes back 0644 whatever it
		// was here. A v1 private key is 0600 (rsap/config.py writes it so), and the backup test asserts the
		// backup keeps that: give every key the mode a real one has instead of depending on the checkout.
		if strings.HasSuffix(p, ".key") {
			mode = 0o600
		}
		return os.WriteFile(to, b, mode)
	})
	if err != nil {
		t.Fatal(err)
	}
}

var (
	localParts  = []string{"local.json", "certs"}
	remoteParts = []string{"remote.json", "remote.crt", "remote.key", "sessions.json", "claude-settings.json", "plugin"}
)

// snapshot hashes every path, mode and content under dir.
func snapshot(t *testing.T, dir string) string {
	t.Helper()
	var lines []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		info, _ := d.Info()
		line := fmt.Sprintf("%s %v", rel, info.Mode())
		if info.Mode().IsRegular() {
			b, _ := os.ReadFile(p)
			line += fmt.Sprintf(" %x", sha256.Sum256(b))
		}
		lines = append(lines, line)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func run(t *testing.T, o Options) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	o.Out = &buf
	if o.Machine == "" {
		o.Machine = "alpha"
	}
	err := Run(context.Background(), o)
	return buf.String(), err
}

func noClaude(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
}

func code(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return -1
}

func TestNothingFound(t *testing.T) {
	noClaude(t)
	h := home(t)
	out, err := run(t, Options{Home: h})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Nothing to migrate") {
		t.Fatalf("output: %s", out)
	}
	ents, _ := os.ReadDir(h)
	if len(ents) != 0 {
		t.Fatalf("created files: %v", ents)
	}
}

func TestLocalRole(t *testing.T) {
	noClaude(t)
	h := home(t, localParts...)
	out, err := run(t, Options{Home: h, Machine: "alpha"})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"local (machine A)", "FOUNDER", "rsap mesh token --host", `"box1"`, `"Gpu Box"`, "rsap mesh join <that token> --name box1", "--name gpu-box"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "remote (machine B)") {
		t.Errorf("reported a remote role:\n%s", out)
	}
	for _, p := range []string{"pki/ca.key", "pki/machine.crt", "mesh.json", RecordFile, "backup-v1/local.json", "backup-v1/certs/box1.pem", "backup-v1/MANIFEST.json"} {
		if !exists(filepath.Join(h, p)) {
			t.Errorf("missing %s", p)
		}
	}
	// secrets of v1 are not in the Go state
	for _, p := range []string{"mesh.json", RecordFile} {
		b, _ := os.ReadFile(filepath.Join(h, p))
		if bytes.Contains(b, []byte("v1-secret-token")) {
			t.Errorf("%s contains a v1 token", p)
		}
	}
	// the originals are intact
	want, _ := os.ReadFile("testdata/v1/local.json")
	got, _ := os.ReadFile(filepath.Join(h, "local.json"))
	if !bytes.Equal(got, want) {
		t.Error("local.json was modified")
	}
	rec, err := readRecord(h)
	if err != nil || rec.Role != "founder" || rec.Machine != "alpha" || len(rec.V1Remotes) != 2 {
		t.Fatalf("record: %+v %v", rec, err)
	}
}

func TestRemoteRole(t *testing.T) {
	noClaude(t)
	h := home(t, remoteParts...)
	out, err := run(t, Options{Home: h, Machine: "box1"})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"remote (machine B)", "rsap mesh join <token> --name box1", "needs a one-time token from a founder"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if exists(filepath.Join(h, "pki")) || exists(filepath.Join(h, "mesh.json")) {
		t.Error("a member-to-be must not get pki/ or mesh.json")
	}
	if !exists(filepath.Join(h, "backup-v1", "plugin", "bin", "rsap")) || !exists(filepath.Join(h, "backup-v1", "remote.key")) {
		t.Error("backup incomplete")
	}
	st, _ := os.Stat(filepath.Join(h, "backup-v1", "remote.key"))
	if st.Mode().Perm() != 0o600 {
		t.Errorf("backup key mode %v", st.Mode().Perm())
	}
	rec, err := readRecord(h)
	if err != nil || rec.Role != "member" || len(rec.Created) != 0 {
		t.Fatalf("record: %+v %v", rec, err)
	}
}

func TestBothRoles(t *testing.T) {
	noClaude(t)
	h := home(t, append(append([]string{}, localParts...), remoteParts...)...)
	out, err := run(t, Options{Home: h})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "local (machine A) and remote (machine B)") || !strings.Contains(out, "founder daemon adopts them") {
		t.Errorf("output:\n%s", out)
	}
	rec, _ := readRecord(h)
	if rec.Role != "founder" || len(rec.V1Roles) != 2 {
		t.Fatalf("record: %+v", rec)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	noClaude(t)
	h := home(t, append(append([]string{}, localParts...), remoteParts...)...)
	before := snapshot(t, h)
	out, err := run(t, Options{Home: h, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if after := snapshot(t, h); after != before {
		t.Fatalf("dry run changed the directory:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	for _, want := range []string{"plan:", "back up to", "dry run: nothing was changed", "pki"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// rollback dry run too, after a real migration
	if _, err := run(t, Options{Home: h}); err != nil {
		t.Fatal(err)
	}
	before = snapshot(t, h)
	if _, err := run(t, Options{Home: h, Rollback: true, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if after := snapshot(t, h); after != before {
		t.Fatal("rollback --dry-run changed the directory")
	}
}

func TestIdempotent(t *testing.T) {
	noClaude(t)
	h := home(t, localParts...)
	if _, err := run(t, Options{Home: h}); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, h)
	out, err := run(t, Options{Home: h})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "already migrated") {
		t.Fatalf("output: %s", out)
	}
	if snapshot(t, h) != before {
		t.Fatal("second run changed the directory")
	}
}

func TestCollisionRefused(t *testing.T) {
	noClaude(t)
	for _, c := range []string{"pki", "mesh.json", "spool", "dedup"} {
		h := home(t, localParts...)
		p := filepath.Join(h, c)
		if c == "mesh.json" {
			os.WriteFile(p, []byte("{}"), 0o600)
		} else {
			os.Mkdir(p, 0o700)
		}
		before := snapshot(t, h)
		_, err := run(t, Options{Home: h})
		if err == nil || code(err) != ExitGeneric || !strings.Contains(err.Error(), c) {
			t.Fatalf("%s: err = %v", c, err)
		}
		if snapshot(t, h) != before {
			t.Fatalf("%s: refusal changed the directory", c)
		}
	}
}

func TestBackupExistsRefused(t *testing.T) {
	noClaude(t)
	h := home(t, localParts...)
	os.MkdirAll(filepath.Join(h, "backup-v1"), 0o700)
	os.WriteFile(filepath.Join(h, "backup-v1", "old"), []byte("x"), 0o600)
	before := snapshot(t, h)
	_, err := run(t, Options{Home: h})
	if err == nil || !strings.Contains(err.Error(), "backup-v1") {
		t.Fatalf("err = %v", err)
	}
	if snapshot(t, h) != before {
		t.Fatal("changed")
	}
	// an empty backup-v1 is fine
	h2 := home(t, localParts...)
	os.MkdirAll(filepath.Join(h2, "backup-v1"), 0o700)
	if _, err := run(t, Options{Home: h2}); err != nil {
		t.Fatalf("empty backup-v1 refused: %v", err)
	}
}

func TestRollbackRestoresByteForByte(t *testing.T) {
	noClaude(t)
	h := home(t, append(append([]string{}, localParts...), remoteParts...)...)
	original := snapshot(t, h)
	if _, err := run(t, Options{Home: h}); err != nil {
		t.Fatal(err)
	}
	// the user (or the Python daemon) damages v1 files after migrating
	os.WriteFile(filepath.Join(h, "local.json"), []byte("{}"), 0o600)
	os.Remove(filepath.Join(h, "remote.key"))
	os.RemoveAll(filepath.Join(h, "plugin"))

	out, err := run(t, Options{Home: h, Rollback: true})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"rolled back", "up local", "up remote", "nothing was started for you"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, gone := range []string{"pki", "mesh.json", RecordFile} {
		if exists(filepath.Join(h, gone)) {
			t.Errorf("%s still exists", gone)
		}
	}
	// strip the kept backup and compare with the original
	os.RemoveAll(filepath.Join(h, "backup-v1.rolled-back"))
	if got := snapshot(t, h); got != original {
		t.Fatalf("not byte for byte:\nwant:\n%s\ngot:\n%s", original, got)
	}
	// a fresh migration is possible again
	if _, err := run(t, Options{Home: h}); err != nil {
		t.Fatalf("migrate after rollback: %v", err)
	}
}

func TestRollbackLeavesModifiedCreatedFile(t *testing.T) {
	noClaude(t)
	h := home(t, localParts...)
	if _, err := run(t, Options{Home: h}); err != nil {
		t.Fatal(err)
	}
	mesh := filepath.Join(h, "mesh.json")
	os.WriteFile(mesh, []byte(`{"listen":"10.0.0.1:9999"}`), 0o600)
	extra := filepath.Join(h, "pki", "user-added.txt") // not created by migrate
	os.WriteFile(extra, []byte("mine"), 0o600)
	caKey, _ := os.ReadFile(filepath.Join(h, "pki", "ca.key"))

	out, err := run(t, Options{Home: h, Rollback: true})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if b, _ := os.ReadFile(mesh); string(b) != `{"listen":"10.0.0.1:9999"}` {
		t.Fatalf("modified mesh.json was touched: %q", b)
	}
	if !exists(extra) {
		t.Fatal("user file removed")
	}
	if exists(filepath.Join(h, "pki", "ca.key")) {
		t.Fatalf("unmodified created file kept (%d bytes)", len(caKey))
	}
	for _, want := range []string{"mesh.json (modified since migrate)", "LEFT IN PLACE", "pki/ (not empty)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if exists(filepath.Join(h, RecordFile)) {
		t.Error("record kept")
	}
}

func TestRollbackRefusedWhileDaemonAnswers(t *testing.T) {
	noClaude(t)
	h := home(t, localParts...)
	if _, err := run(t, Options{Home: h}); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(h, "rsapd.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	before := snapshot(t, h)
	_, err = run(t, Options{Home: h, Rollback: true})
	if err == nil || code(err) != ExitGeneric || !strings.Contains(err.Error(), "rsap down") {
		t.Fatalf("err = %v", err)
	}
	if snapshot(t, h) != before {
		t.Fatal("refused rollback changed the directory")
	}
	// a stale socket file nobody answers on does not block it
	ln.Close()
	time.Sleep(10 * time.Millisecond)
	if _, err := run(t, Options{Home: h, Rollback: true, DryRun: true}); err != nil {
		t.Fatalf("stale socket blocked rollback: %v", err)
	}
}

func TestRollbackWithoutBackup(t *testing.T) {
	noClaude(t)
	h := home(t, localParts...)
	_, err := run(t, Options{Home: h, Rollback: true})
	if code(err) != ExitNotFound {
		t.Fatalf("err = %v", err)
	}
}

func fakeClaude(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	fixture, _ := filepath.Abs("testdata/claude-agents.json")
	script := "#!/bin/sh\n[ \"$1 $2 $3\" = \"agents --json --all\" ] || exit 9\ncat '" + fixture + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestListsV1SessionsThroughClaudeOnPath(t *testing.T) {
	fakeClaude(t)
	h := home(t, remoteParts...)
	before := snapshot(t, h)
	out, err := run(t, Options{Home: h, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1a2b3c4d", "[REMOTE] build the thing", "5e6f7a8b", "adopts them by name"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "my own notes") {
		t.Errorf("listed a non-[REMOTE] session:\n%s", out)
	}
	if snapshot(t, h) != before {
		t.Fatal("changed")
	}
}

func TestLocalRoleDoesNotRunClaude(t *testing.T) {
	// a claude that fails loudly if it is ever run
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755)
	t.Setenv("PATH", dir)
	h := home(t, localParts...)
	if _, err := run(t, Options{Home: h}); err != nil {
		t.Fatal(err)
	}
	if exists(marker) {
		t.Fatal("claude was run on a machine without remote.json")
	}
}

func TestClaudeAbsentDoesNotFail(t *testing.T) {
	noClaude(t)
	h := home(t, remoteParts...)
	out, err := run(t, Options{Home: h})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "not on PATH") {
		t.Errorf("output:\n%s", out)
	}
}

func TestClaudeFailingDoesNotFail(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\necho not json\nexit 3\n"), 0o755)
	t.Setenv("PATH", dir)
	h := home(t, remoteParts...)
	out, err := run(t, Options{Home: h})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "sessions were not listed") {
		t.Errorf("output:\n%s", out)
	}
}

func TestCorruptConfig(t *testing.T) {
	noClaude(t)
	for _, name := range []string{"local.json", "remote.json"} {
		h := home(t)
		os.WriteFile(filepath.Join(h, name), []byte(`{"remotes": {`), 0o600)
		before := snapshot(t, h)
		_, err := run(t, Options{Home: h})
		if err == nil || code(err) != ExitGeneric || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "nothing was changed") {
			t.Fatalf("%s: err = %v", name, err)
		}
		if snapshot(t, h) != before {
			t.Fatalf("%s: changed", name)
		}
	}
}

func TestBadMachineName(t *testing.T) {
	noClaude(t)
	h := home(t, localParts...)
	_, err := run(t, Options{Home: h, Machine: "Bad Name"})
	if code(err) != ExitUsage {
		t.Fatalf("err = %v", err)
	}
	if exists(filepath.Join(h, "backup-v1")) {
		t.Fatal("wrote a backup")
	}
}

func TestConfirmDeclined(t *testing.T) {
	noClaude(t)
	h := home(t, localParts...)
	before := snapshot(t, h)
	_, err := run(t, Options{Home: h, Confirm: func() error { return &Error{Code: ExitAuth, Msg: "no"} }})
	if code(err) != ExitAuth {
		t.Fatalf("err = %v", err)
	}
	if snapshot(t, h) != before {
		t.Fatal("changed")
	}
}

func TestSanitizeMachine(t *testing.T) {
	for in, want := range map[string]string{"box1": "box1", "Gpu Box": "gpu-box", "--": "machine", "A_b.c": "a-b-c"} {
		if got := SanitizeMachine(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}
