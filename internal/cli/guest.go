package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/config"
	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/guest"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/sshhost"
)

// rsap guest runs on an SSH host only, started by the machine that uses the host (PRD-35, internal/guest).

func cmdGuest(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintln(stderr, "usage: rsap guest serve|attach|status --home DIR   (run over SSH by another machine's daemon)")
		return ExitUsage
	}
	if len(args) == 0 {
		return usage()
	}
	sub, args := args[0], args[1:]
	fs, asJSON := newFlags("guest "+sub, stderr)
	home := fs.String("home", "", "the guest's directory")
	foreground := fs.Bool("foreground", false, "serve: be the daemon, instead of starting it")
	if pos, err := parseInterspersed(fs, args); err != nil || len(pos) != 0 || !filepath.IsAbs(*home) {
		return usage()
	}
	fail := func(err error) int { fmt.Fprintf(stderr, "rsap guest %s: %v\n", sub, err); return ExitGeneric }
	switch sub {
	case "serve":
		if *foreground {
			return serveGuest(*home, stderr)
		}
		exe, err := os.Executable()
		if err != nil {
			return fail(err)
		}
		if err := guest.Serve(*home, exe, stdin, stdout, promoteGuest); err != nil {
			return fail(err)
		}
		return ExitOK
	case "attach":
		if err := guest.Attach(*home, stdin, stdout); err != nil {
			return fail(err)
		}
		return ExitOK
	case "status":
		st, err := guest.Load(*home)
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(stderr, "rsap guest status: there is no guest in", *home)
			return ExitNotFound
		}
		if err != nil {
			return fail(err)
		}
		up := guest.Running(*home)
		if *asJSON {
			printJSON(stdout, map[string]any{"machine": st.Machine, "sponsor": st.Sponsor, "mesh_id": st.MeshID, "running": up})
			return ExitOK
		}
		state := "not running"
		if up {
			state = "running"
		}
		fmt.Fprintf(stdout, "guest %s of %s (mesh %s): %s\n", st.Machine, st.Sponsor, st.MeshID, state)
		return ExitOK
	}
	return usage()
}

func serveGuest(home string, stderr io.Writer) int {
	st, err := guest.Load(home)
	if err != nil {
		fmt.Fprintln(stderr, "rsap guest serve:", err)
		return ExitGeneric
	}
	os.Setenv("RSAP_HOME", home)
	if st.Path != "" {
		os.Setenv("PATH", st.Path)
	}
	s, err := config.Load(home)
	if err != nil {
		fmt.Fprintln(stderr, "rsap guest serve: bad configuration:", err)
		return ExitUsage
	}
	idle := make(chan struct{})
	return serveDaemon(daemon.Config{
		Machine: st.Machine, Home: home, ClaudeBin: st.Claude, Agents: agentPrograms(s), AgentMCP: agentMCP(), SettingsFile: settingsFile(), WorkDir: guest.WorkDir(home),
		MaxEntities: int(s.Int("limits.max_entities")), SpoolMinFree: uint64(s.Int("spool.min_free")),
		Settings: s, NoDiscover: !st.Discover,
		Guest: &daemon.GuestMode{MeshID: st.MeshID, Sponsor: st.Sponsor, Socket: guest.Socket(home), NoAuto: st.NoAuto,
			IdleExit: time.Duration(st.IdleExit) * time.Millisecond, OnIdle: func() { close(idle) }},
	}, false, stderr, idle)
}

// promoteGuest turns the guest in home into a member of the mesh (P35-R21). Its directory becomes ~/.rsap, with the
// sessions' table and the queued messages, and a link stays in the old place: the running sessions know addresses
// there.
func promoteGuest(home string, q guest.Request, send func(pki.JoinRequest) (pki.JoinResponse, error)) (r guest.Reply, err error) {
	st, err := guest.Load(home)
	if err != nil {
		return r, err
	}
	u, err := os.UserHomeDir()
	if err != nil {
		return r, err
	}
	dst := filepath.Join(u, ".rsap")
	if _, err := os.Lstat(dst); err == nil {
		return r, sshhost.Errorf(sshhost.CodeBadRequest, "RSAP is installed there already (%s exists): join the mesh with it instead", dst)
	}
	tok, err := pki.ParseToken(q.Token)
	if err != nil {
		return r, err
	}
	id, err := pki.Join(tok, st.Machine, send)
	if err != nil {
		return r, err
	}
	joined := home + ".join"
	defer os.RemoveAll(joined)
	if err := id.Save(joined); err != nil {
		return r, err
	}
	bin := filepath.Join(u, ".local", "bin", "rsap")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return r, err
	}
	if err := replaceFile(st.Bin, bin); err != nil {
		return r, err
	}
	if err := guest.Stop(home); err != nil {
		return r, err
	}
	r.Port = freePort(7777)
	steps := []func() error{
		func() error { return os.Rename(filepath.Join(home, "pki"), filepath.Join(home, "pki.guest")) },
		func() error { return os.Rename(filepath.Join(joined, "pki"), filepath.Join(home, "pki")) },
		func() error { return os.RemoveAll(filepath.Join(home, "pki.guest")) },
		func() error { return os.Remove(filepath.Join(home, "guest.json")) },
		func() error {
			return daemon.SaveMeshConfig(filepath.Join(home, "mesh.json"), daemon.MeshConfig{Listen: fmt.Sprintf("127.0.0.1:%d", r.Port)})
		},
		func() error {
			conf := fmt.Sprintf("[claude]\nbin = %q\n", st.Claude)
			if p := freePort(47318); p != 47318 { // another account's rsap has the default one
				conf += fmt.Sprintf("\n[hook]\naddr = \"127.0.0.1:%d\"\n", p)
			}
			return os.WriteFile(filepath.Join(home, "config.toml"), []byte(conf), 0o600)
		},
		func() error { return os.Rename(home, dst) },
		func() error { return os.Symlink(dst, home) },
	}
	for _, f := range steps {
		if err := f(); err != nil {
			return r, fmt.Errorf("the machine joined, but: %w", err)
		}
	}
	run := func(args ...string) (string, error) {
		c := exec.Command(bin, args...)
		for _, e := range os.Environ() {
			if !strings.HasPrefix(e, "RSAP_") && !strings.HasPrefix(e, "PATH=") {
				c.Env = append(c.Env, e)
			}
		}
		c.Env = append(c.Env, "PATH="+st.Path)
		out, err := c.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	service, _ := run("install-service") // says itself what did not work; `rsap up` works regardless
	if out, err := run("up"); err != nil && !strings.Contains(out, "already running") {
		return r, fmt.Errorf("the machine joined, but its daemon did not start: %s", out)
	}
	r.Note = service + "\nOn that machine: `rsap install-plugin` adds the Claude Code plugin, for sessions started by hand there."
	return r, nil
}

// freePort is a port of the loopback address that nobody uses, want if possible.
func freePort(want int) int {
	for _, p := range []int{want, 0} {
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			defer ln.Close()
			return ln.Addr().(*net.TCPAddr).Port
		}
	}
	return want
}

var releaseVersion = versionString // tests set it

// fetchBinary returns this version's release binary for another platform, checked like `rsap upgrade` checks it. It is
// downloaded once (P35-R7).
func fetchBinary(ctx context.Context, goos, goarch string) (string, error) {
	version := strings.TrimPrefix(releaseVersion(), "v")
	if version == "" || version == "dev" {
		if os.Getenv("RSAP_RELEASE_BASE") == "" {
			return "", fmt.Errorf("this rsap is not a release, so there is no %s/%s binary of the same version to send", goos, goarch)
		}
		version = "latest"
	}
	dir := filepath.Join(Home(), "binaries")
	dst := filepath.Join(dir, fmt.Sprintf("rsap_%s_%s_%s", version, goos, goarch))
	if _, err := os.Stat(dst); err == nil && version != "latest" {
		return dst, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(dir, "fetch.")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	base := releaseBase(version)
	var sb strings.Builder
	if err := fetchTo(base+"/SHA256SUMS", &sb, 1<<20); err != nil {
		return "", err
	}
	sumsPath := filepath.Join(tmp, "SHA256SUMS")
	if err := os.WriteFile(sumsPath, []byte(sb.String()), 0o600); err != nil {
		return "", err
	}
	if err := verifySignature(base, tmp, sumsPath, io.Discard); err != nil {
		return "", err
	}
	sums := parseSums([]byte(sb.String()))
	asset, _, err := pickAsset(sums, version, goos, goarch)
	if err != nil {
		return "", err
	}
	f, err := os.Create(filepath.Join(tmp, "rsap"))
	if err != nil {
		return "", err
	}
	h := sha256.New()
	err = fetchTo(base+"/"+asset, io.MultiWriter(f, h), maxBinary)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sums[asset] {
		return "", fmt.Errorf("checksum mismatch for %s (expected %s, got %s)", asset, sums[asset], got)
	}
	return dst, os.Rename(f.Name(), dst)
}
