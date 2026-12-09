package cli

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeRelease serves SHA256SUMS and one binary: the real rsap test binary (so "the downloaded
// binary runs" holds) stamped as version ver, or arbitrary bytes when body is given.
func fakeRelease(t *testing.T, ver string, body []byte, sumOverride string) *httptest.Server {
	t.Helper()
	if body == nil {
		var err error
		if body, err = os.ReadFile(rsapBin); err != nil {
			t.Fatal(err)
		}
	}
	asset := fmt.Sprintf("rsap_%s_%s_%s", ver, runtime.GOOS, runtime.GOARCH)
	sum := fmt.Sprintf("%x", sha256.Sum256(body))
	if sumOverride != "" {
		sum = sumOverride
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/SHA256SUMS", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  %s\n%s  rsap_%s_plan9_amd64\n", sum, asset, strings.Repeat("0", 64), ver)
	})
	mux.HandleFunc("/"+asset, func(w http.ResponseWriter, r *http.Request) { w.Write(body) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// copyBin gives a test its own rsap binary to be replaced.
func copyBin(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(rsapBin)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "rsap")
	if err := os.WriteFile(p, b, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func runBin(e *env, bin string, args ...string) (string, string, int) {
	c := exec.Command(bin, args...)
	c.Env = e.vars
	var o, er bytes.Buffer
	c.Stdout, c.Stderr = &o, &er
	err := c.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	}
	return o.String(), er.String(), code
}

func TestUpgradeReplacesTheBinaryAndRestartsTheDaemon(t *testing.T) {
	e := newEnv(t)
	bin := copyBin(t, e.root)
	before, _ := os.ReadFile(bin)
	// a "newer" release: the same program with one trailing byte, so the bytes differ
	newer := append(append([]byte{}, before...), 0)
	srv := fakeRelease(t, "9.9.9", newer, "")
	e.vars = append(e.vars, "RSAP_RELEASE_BASE="+srv.URL)

	if _, se, code := runBin(e, bin, "up"); code != 0 {
		t.Fatalf("up: %d %s", code, se)
	}
	pidBefore, _ := os.ReadFile(filepath.Join(e.root, "h", "rsapd.pid"))

	so, se, code := runBin(e, bin, "upgrade", "--version", "9.9.9")
	if code != 0 {
		t.Fatalf("upgrade: %d\n%s\n%s", code, so, se)
	}
	after, _ := os.ReadFile(bin)
	if !bytes.Equal(after, newer) {
		t.Fatalf("binary not replaced (%d bytes, want %d)\n%s%s", len(after), len(newer), so, se)
	}
	if st, _ := os.Stat(bin); st.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", st.Mode())
	}
	pidAfter, _ := os.ReadFile(filepath.Join(e.root, "h", "rsapd.pid"))
	if len(pidAfter) == 0 || bytes.Equal(pidBefore, pidAfter) {
		t.Fatalf("daemon not restarted: pid %q -> %q\n%s%s", pidBefore, pidAfter, so, se)
	}
	if _, _, code := runBin(e, bin, "status"); code != 0 {
		t.Fatalf("status after upgrade: %d", code)
	}
}

func TestUpgradeRefusesBadChecksumAndLeavesBinaryAlone(t *testing.T) {
	e := newEnv(t)
	bin := copyBin(t, e.root)
	before, _ := os.ReadFile(bin)
	srv := fakeRelease(t, "9.9.9", append(append([]byte{}, before...), 1), strings.Repeat("a", 64))
	e.vars = append(e.vars, "RSAP_RELEASE_BASE="+srv.URL)
	_, se, code := runBin(e, bin, "upgrade", "--version", "9.9.9")
	if code == 0 || !strings.Contains(se, "checksum mismatch") {
		t.Fatalf("want checksum refusal, got %d %q", code, se)
	}
	if after, _ := os.ReadFile(bin); !bytes.Equal(after, before) {
		t.Fatal("binary changed after a checksum failure")
	}
	if left, _ := filepath.Glob(filepath.Join(e.root, ".rsap.*")); len(left) != 0 {
		t.Fatalf("staging files left behind: %v", left)
	}
}

func TestUpgradeRefusesABinaryThatDoesNotRun(t *testing.T) {
	e := newEnv(t)
	bin := copyBin(t, e.root)
	before, _ := os.ReadFile(bin)
	srv := fakeRelease(t, "9.9.9", []byte("#!/bin/sh\nexit 3\n"), "") // checksum right, program useless
	e.vars = append(e.vars, "RSAP_RELEASE_BASE="+srv.URL)
	_, se, code := runBin(e, bin, "upgrade", "--version", "9.9.9")
	if code == 0 || !strings.Contains(se, "does not run") {
		t.Fatalf("want refusal, got %d %q", code, se)
	}
	if after, _ := os.ReadFile(bin); !bytes.Equal(after, before) {
		t.Fatal("binary replaced by one that does not run")
	}
}

func TestUpgradeUnlistedVersionAndCheck(t *testing.T) {
	e := newEnv(t)
	bin := copyBin(t, e.root)
	srv := fakeRelease(t, "9.9.9", nil, "")
	e.vars = append(e.vars, "RSAP_RELEASE_BASE="+srv.URL)
	if _, se, code := runBin(e, bin, "upgrade", "--version", "1.2.3"); code == 0 || !strings.Contains(se, "not listed") {
		t.Fatalf("unlisted version: %d %q", code, se)
	}
	before, _ := os.ReadFile(bin)
	so, _, code := runBin(e, bin, "upgrade", "--check")
	if code != 0 || !strings.Contains(so, "9.9.9 is available") {
		t.Fatalf("--check: %d %q", code, so)
	}
	if after, _ := os.ReadFile(bin); !bytes.Equal(after, before) {
		t.Fatal("--check changed the binary")
	}
}

func TestUninstallKeepsIdentityUnlessPurged(t *testing.T) {
	e := newEnv(t)
	bin := copyBin(t, e.root)
	if _, se, code := runBin(e, bin, "mesh", "init", "--name", "mach1"); code != 0 {
		t.Fatalf("mesh init: %d %s", code, se)
	}
	runBin(e, bin, "install-plugin", "--no-register")
	runBin(e, bin, "up")
	home := filepath.Join(e.root, "h")

	// without --yes and without a terminal it must refuse and change nothing
	if _, _, code := runBin(e, bin, "uninstall"); code == 0 {
		t.Fatal("uninstall ran without confirmation")
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatal("binary removed without confirmation")
	}

	so, se, code := runBin(e, bin, "uninstall", "--yes")
	if code != 0 {
		t.Fatalf("uninstall: %d\n%s\n%s", code, so, se)
	}
	if _, err := os.Stat(bin); !os.IsNotExist(err) {
		t.Fatalf("binary still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "plugin-go")); !os.IsNotExist(err) {
		t.Fatalf("plugin still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "pki", "machine.key")); err != nil {
		t.Fatalf("mesh identity must survive uninstall: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "rsapd.pid")); err == nil {
		t.Fatal("daemon still registered after uninstall")
	}

	bin = copyBin(t, e.root)
	if _, se, code := runBin(e, bin, "uninstall", "--yes", "--purge"); code != 0 {
		t.Fatalf("purge: %d %s", code, se)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("--purge left %s: %v", home, err)
	}
}

func TestUninstallPurgeRefusesTheUserHome(t *testing.T) {
	e := newEnv(t)
	bin := copyBin(t, e.root)
	uh := filepath.Join(e.root, "uh")
	os.MkdirAll(uh, 0o755)
	e.vars = append(e.vars, "HOME="+uh, "RSAP_HOME="+uh)
	_, se, code := runBin(e, bin, "uninstall", "--yes", "--purge")
	if code == 0 || !strings.Contains(se, "refusing") {
		t.Fatalf("want refusal: %d %q", code, se)
	}
	if _, err := os.Stat(uh); err != nil {
		t.Fatal("home directory deleted")
	}
}
