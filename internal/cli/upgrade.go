package cli

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	defaultRepo = "jymchng/remote-subagent-plugin"
	maxBinary   = 256 << 20 // a release binary is about 18 MiB; refuse anything absurd
)

func releaseRepo() string {
	if r := os.Getenv("RSAP_REPO"); r != "" {
		return r
	}
	return defaultRepo
}

// releaseBase is the URL directory holding SHA256SUMS and the binaries of one release. RSAP_RELEASE_BASE
// overrides it (the installer's tests use the same variable); otherwise `latest` follows GitHub's
// "latest release" link, which skips pre-releases, and a version names its tag.
func releaseBase(version string) string {
	if b := os.Getenv("RSAP_RELEASE_BASE"); b != "" {
		return strings.TrimRight(b, "/")
	}
	if version == "" || version == "latest" {
		return "https://github.com/" + releaseRepo() + "/releases/latest/download"
	}
	return "https://github.com/" + releaseRepo() + "/releases/download/v" + strings.TrimPrefix(version, "v")
}

var httpClient = &http.Client{Timeout: 5 * time.Minute}

func fetchTo(url string, w io.Writer, limit int64) error {
	resp, err := httpClient.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("GET %s: larger than %d bytes", url, limit)
	}
	return nil
}

// parseSums reads a `sha256sum` file into name -> hex digest.
func parseSums(b []byte) map[string]string {
	m := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 {
			m[strings.TrimPrefix(f[1], "*")] = strings.ToLower(f[0])
		}
	}
	return m
}

// pickAsset chooses the rsap binary for goos/goarch from SHA256SUMS. version "" or "latest" takes
// whichever version the file lists; otherwise exactly rsap_<version>_<os>_<arch>.
func pickAsset(sums map[string]string, version, goos, goarch string) (asset, ver string, err error) {
	suffix := "_" + goos + "_" + goarch
	if version != "" && version != "latest" {
		a := "rsap_" + strings.TrimPrefix(version, "v") + suffix
		if _, ok := sums[a]; !ok {
			return "", "", fmt.Errorf("%s is not listed in SHA256SUMS: refusing to upgrade", a)
		}
		return a, strings.TrimPrefix(version, "v"), nil
	}
	for name := range sums {
		if strings.HasPrefix(name, "rsap_") && strings.HasSuffix(name, suffix) {
			return name, strings.TrimSuffix(strings.TrimPrefix(name, "rsap_"), suffix), nil
		}
	}
	return "", "", fmt.Errorf("SHA256SUMS lists no rsap binary for %s/%s", goos, goarch)
}

// verifySignature checks SHA256SUMS against its cosign signature when cosign is installed, as
// scripts/install.sh does. Without cosign it says so and relies on the checksum.
func verifySignature(base, dir, sumsPath string, stderr io.Writer) error {
	cosign, err := exec.LookPath("cosign")
	if err != nil {
		fmt.Fprintln(stderr, "warning: cosign not found; verifying the SHA-256 checksum only (install cosign to check the signature)")
		return nil
	}
	sig, pem := filepath.Join(dir, "SHA256SUMS.sig"), filepath.Join(dir, "SHA256SUMS.pem")
	for name, p := range map[string]string{"SHA256SUMS.sig": sig, "SHA256SUMS.pem": pem} {
		f, err := os.Create(p)
		if err != nil {
			return err
		}
		err = fetchTo(base+"/"+name, f, 1<<20)
		f.Close()
		if err != nil {
			return fmt.Errorf("could not download %s: %w", name, err)
		}
	}
	id := "^https://github.com/" + regexp.QuoteMeta(releaseRepo()) + `/\.github/workflows/release\.yml@refs/tags/v`
	out, err := exec.Command(cosign, "verify-blob", "--certificate", pem, "--signature", sig,
		"--certificate-identity-regexp", id,
		"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com", sumsPath).CombinedOutput()
	if err != nil {
		return fmt.Errorf("signature verification of SHA256SUMS failed: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// replaceFile atomically puts src's bytes at dst with mode 0755 (the old file stays complete until
// the rename). A running binary can be replaced this way on Linux and macOS.
func replaceFile(src, dst string) error {
	staged, err := os.CreateTemp(filepath.Dir(dst), ".rsap.")
	if err != nil {
		return fmt.Errorf("cannot write next to %s: %w", dst, err)
	}
	name := staged.Name()
	in, err := os.Open(src)
	if err == nil {
		_, err = io.Copy(staged, in)
		in.Close()
	}
	if cerr := staged.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(name, 0o755)
	}
	if err == nil {
		err = os.Rename(name, dst)
	}
	if err != nil {
		os.Remove(name)
	}
	return err
}

// cmdUpgrade is `rsap upgrade [--version V] [--check] [--force]`: download the release, verify its
// checksum (and signature when cosign is present), replace this binary atomically, refresh the plugin
// and restart the daemon if it was running. Mesh identity, spool and sessions are not touched.
func cmdUpgrade(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ver := fs.String("version", "latest", "release to install (default: GitHub's latest non-pre-release)")
	check := fs.Bool("check", false, "only report whether another version is available")
	force := fs.Bool("force", false, "reinstall even when already at that version")
	noSig := fs.Bool("no-verify-signature", false, "skip the cosign check of SHA256SUMS")
	if _, err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" || runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		fmt.Fprintf(stderr, "rsap upgrade: no release binary for %s/%s\n", runtime.GOOS, runtime.GOARCH)
		return ExitGeneric
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		fmt.Fprintln(stderr, "rsap upgrade:", err)
		return ExitGeneric
	}
	tmp, err := os.MkdirTemp("", "rsap-upgrade.")
	if err != nil {
		fmt.Fprintln(stderr, "rsap upgrade:", err)
		return ExitGeneric
	}
	defer os.RemoveAll(tmp)

	base := releaseBase(*ver)
	sumsPath := filepath.Join(tmp, "SHA256SUMS")
	var sb strings.Builder
	if err := fetchTo(base+"/SHA256SUMS", &sb, 1<<20); err != nil {
		hint := ""
		if *ver == "latest" {
			hint = "\n(GitHub's \"latest\" skips pre-releases: if only pre-releases exist, name one with --version, e.g. --version 2.0.0-rc3)"
		}
		fmt.Fprintf(stderr, "rsap upgrade: could not download SHA256SUMS: %v%s\n", err, hint)
		return ExitGeneric
	}
	if err := os.WriteFile(sumsPath, []byte(sb.String()), 0o600); err != nil {
		fmt.Fprintln(stderr, "rsap upgrade:", err)
		return ExitGeneric
	}
	sums := parseSums([]byte(sb.String()))
	asset, newVer, err := pickAsset(sums, *ver, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		fmt.Fprintln(stderr, "rsap upgrade:", err)
		return ExitGeneric
	}
	cur := strings.TrimPrefix(versionString(), "v")
	if *check {
		if newVer == cur {
			fmt.Fprintf(stdout, "rsap %s is the newest release\n", cur)
		} else {
			fmt.Fprintf(stdout, "rsap %s is installed; %s is available (run `rsap upgrade`)\n", cur, newVer)
		}
		return ExitOK
	}
	if newVer == cur && !*force {
		fmt.Fprintf(stdout, "rsap %s is already installed (use --force to reinstall)\n", cur)
		return ExitOK
	}
	if !*noSig {
		if err := verifySignature(base, tmp, sumsPath, stderr); err != nil {
			fmt.Fprintln(stderr, "rsap upgrade:", err, "- aborting, nothing changed")
			return ExitGeneric
		}
	}
	bin := filepath.Join(tmp, asset)
	f, err := os.Create(bin)
	if err != nil {
		fmt.Fprintln(stderr, "rsap upgrade:", err)
		return ExitGeneric
	}
	h := sha256.New()
	err = fetchTo(base+"/"+asset, io.MultiWriter(f, h), maxBinary)
	f.Close()
	if err != nil {
		fmt.Fprintln(stderr, "rsap upgrade:", err)
		return ExitGeneric
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sums[asset] {
		fmt.Fprintf(stderr, "rsap upgrade: checksum mismatch for %s (expected %s, got %s): aborting, nothing changed\n", asset, sums[asset], got)
		return ExitGeneric
	}
	// The new binary must at least run before it replaces the working one.
	os.Chmod(bin, 0o755)
	if out, err := exec.Command(bin, "version").CombinedOutput(); err != nil || !strings.HasPrefix(string(out), "rsap ") {
		fmt.Fprintf(stderr, "rsap upgrade: the downloaded binary does not run (%v %s): aborting, nothing changed\n", err, strings.TrimSpace(string(out)))
		return ExitGeneric
	}
	wasRunning := running()
	if err := replaceFile(bin, exe); err != nil {
		fmt.Fprintln(stderr, "rsap upgrade:", err)
		return ExitGeneric
	}
	fmt.Fprintf(stdout, "rsap %s -> %s installed at %s\n", cur, newVer, exe)

	// From here the NEW binary does the work, so new code refreshes the plugin and restarts itself.
	run := func(a ...string) {
		c := exec.Command(exe, a...)
		c.Stdout, c.Stderr, c.Env = stdout, stderr, os.Environ()
		if err := c.Run(); err != nil {
			fmt.Fprintf(stderr, "rsap upgrade: `rsap %s` failed: %v\n", strings.Join(a, " "), err)
		}
	}
	if _, err := os.Stat(pluginDir()); err == nil {
		run("install-plugin")
	}
	if wasRunning {
		run("restart")
	} else {
		fmt.Fprintln(stdout, "the daemon was not running; start it with `rsap up`")
	}
	return ExitOK
}

// cmdUninstall is `rsap uninstall [--yes] [--purge]`: stop the daemon, remove the service, the
// Claude Code plugin and this binary. Background Claude sessions keep running. The mesh identity,
// spool and logs in RSAP_HOME stay unless --purge, because that directory holds the machine's
// certificate key and, on the founder, the mesh CA key.
func cmdUninstall(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	yes := fs.Bool("yes", false, "do not ask for confirmation")
	fs.BoolVar(yes, "y", false, "same as --yes")
	purge := fs.Bool("purge", false, "also delete RSAP_HOME: mesh identity (and the CA key on the founder), spool, logs")
	keepBin := fs.Bool("keep-binary", false, "do not delete the rsap binary")
	if _, err := parseInterspersed(fs, args); err != nil {
		return ExitUsage
	}
	home := Home()
	if *purge {
		if uh, _ := os.UserHomeDir(); home == "/" || home == "" || home == uh {
			fmt.Fprintf(stderr, "rsap uninstall: refusing to delete %q\n", home)
			return ExitUsage
		}
	}
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	if !*yes {
		if !isTerminal(stdin) {
			fmt.Fprintln(stderr, "rsap uninstall: needs confirmation: run it on a terminal or pass --yes")
			return ExitUsage
		}
		fmt.Fprintf(stdout, "This stops the rsap daemon and removes its service, its Claude Code plugin and %s.\n", exe)
		fmt.Fprintln(stdout, "Background Claude Code sessions keep running.")
		if *purge {
			fmt.Fprintf(stdout, "--purge also DELETES %s: the mesh identity (and the CA key if this machine is the founder).\n", home)
		} else {
			fmt.Fprintf(stdout, "%s is kept (mesh identity, spool, logs).\n", home)
		}
		fmt.Fprint(stdout, "Continue? [y/N] ")
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			fmt.Fprintln(stdout, "cancelled")
			return ExitOK
		}
	}
	rc := ExitOK
	if r := cmdDown(stdout, stderr); r != ExitOK {
		fmt.Fprintln(stderr, "rsap uninstall: the daemon would not stop; continuing")
		rc = r
	}
	removeService(stdout, stderr)
	removePlugin(stdout, stderr)
	if *purge {
		if err := os.RemoveAll(home); err != nil {
			fmt.Fprintln(stderr, "rsap uninstall:", err)
			rc = ExitGeneric
		} else {
			fmt.Fprintln(stdout, "deleted", home)
		}
	}
	if !*keepBin && filepath.Base(exe) == "rsap" {
		if err := os.Remove(exe); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(stderr, "rsap uninstall:", err)
			rc = ExitGeneric
		} else {
			fmt.Fprintln(stdout, "removed", exe)
		}
	}
	if !*purge {
		fmt.Fprintf(stdout, "kept %s; re-installing later reuses this machine's mesh identity.\n", home)
	}
	return rc
}

func removeService(stdout, stderr io.Writer) {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "linux":
		unit := filepath.Join(home, ".config", "systemd", "user", "rsap.service")
		if _, err := os.Stat(unit); err != nil {
			return
		}
		if _, err := exec.LookPath("systemctl"); err == nil {
			exec.Command("systemctl", "--user", "disable", "--now", "rsap").Run()
		}
		if err := os.Remove(unit); err == nil {
			fmt.Fprintln(stdout, "removed", unit)
			if _, err := exec.LookPath("systemctl"); err == nil {
				exec.Command("systemctl", "--user", "daemon-reload").Run()
			}
		} else {
			fmt.Fprintln(stderr, "rsap uninstall:", err)
		}
	case "darwin":
		p := filepath.Join(home, "Library", "LaunchAgents", "io.github.jymchng.rsap.plist")
		if _, err := os.Stat(p); err != nil {
			return
		}
		exec.Command("launchctl", "unload", "-w", p).Run()
		if err := os.Remove(p); err == nil {
			fmt.Fprintln(stdout, "removed", p)
		} else {
			fmt.Fprintln(stderr, "rsap uninstall:", err)
		}
	}
}

func removePlugin(stdout, stderr io.Writer) {
	claude := os.Getenv("RSAP_CLAUDE")
	if claude == "" {
		claude = "claude"
	}
	if _, err := exec.LookPath(claude); err == nil {
		exec.Command(claude, "plugin", "uninstall", "rsap@rsap").Run() // not installed is fine
		exec.Command(claude, "plugin", "marketplace", "remove", "rsap").Run()
	}
	if err := os.RemoveAll(pluginDir()); err != nil {
		fmt.Fprintln(stderr, "rsap uninstall:", err)
		return
	}
	fmt.Fprintln(stdout, "removed the Claude Code plugin")
}
