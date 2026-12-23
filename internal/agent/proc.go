package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
)

// Host is what every driver shares.
type Host struct {
	Bin string   // the name or path of the agent's program
	Dir string   // RSAP's directory for this agent
	Env []string // the environment of its processes
	MCP []string // the command of RSAP's MCP server
}

var versionRe = lazyre.New(`\d+\.\d+\.\d+`)

// where programs are found although the daemon, started by the system, has a short PATH.
var extraPath = []string{".local/bin", ".opencode/bin", ".npm-global/bin", ".bun/bin", "bin"}

func (h *Host) path() (string, error) {
	if strings.Contains(h.Bin, "/") {
		return h.Bin, nil
	}
	if p, err := exec.LookPath(h.Bin); err == nil {
		return filepath.Abs(p)
	}
	home, _ := os.UserHomeDir()
	for _, d := range append(extraPath, "/usr/local/bin", "/opt/homebrew/bin") {
		if !filepath.IsAbs(d) {
			d = filepath.Join(home, d)
		}
		if p, err := exec.LookPath(filepath.Join(d, h.Bin)); err == nil {
			return p, nil
		}
	}
	return "", errf("agent_missing", "%s is not installed on this machine", h.Bin)
}

// run executes the agent's program and returns what it prints. Never a shell.
func (h *Host) run(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	bin, err := h.path()
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.Env = dir, append(append([]string(nil), h.Env...), env...)
	cmd.WaitDelay = 2 * time.Second // a server that it starts may keep our pipes
	var out, diag bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diag
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, exec.ErrNotFound) {
			return "", errf("agent_missing", "cannot run %s: %v", h.Bin, err)
		}
		why := oneLine(diag.String()+" "+out.String(), 400)
		return out.String(), fmt.Errorf("%s %s: %v: %s", filepath.Base(bin), args[0], err, why)
	}
	return out.String(), nil
}

func (h *Host) version(ctx context.Context) (string, error) {
	out, err := h.run(ctx, "", nil, "--version")
	if err != nil {
		return "", err
	}
	if v := versionRe.FindString(out); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("no version number in the output of %s --version", h.Bin)
}

// start runs a program that outlives the daemon, in a session of its own, with its output in log.
func start(bin, dir, log string, env, args []string) (pid int, err error) {
	f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	cmd := exec.Command(bin, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, env, f, f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	go func() { _ = cmd.Wait() }()
	return cmd.Process.Pid, nil
}

// began is when a process started, as ps prints it; "" when there is none.
func began(pid int) string {
	if pid <= 0 {
		return ""
	}
	cmd := exec.Command("ps", "-o", "stat=,lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = []string{"LC_ALL=C", "TZ=UTC", "PATH=" + os.Getenv("PATH")}
	out, err := cmd.Output()
	f := strings.Fields(string(out))
	if err != nil || len(f) < 2 || strings.HasPrefix(f[0], "Z") {
		return ""
	}
	return strings.Join(f[1:], " ")
}

func alive(pid int, since string) bool { return since != "" && began(pid) == since }

// end stops a session's process and those it started, first politely.
func end(ctx context.Context, pid int, since string) error {
	for i, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if !alive(pid, since) {
			return nil
		}
		if syscall.Kill(-pid, sig) != nil {
			_ = syscall.Kill(pid, sig) // it leads no group
		}
		for n := 0; n < 25*(2-i); n++ {
			if !alive(pid, since) {
				return nil
			}
			if err := sleep(ctx, 100*time.Millisecond); err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("process %d does not end", pid)
}

// tail is the end of a log, for an error text.
func tail(path string) string {
	b, _ := os.ReadFile(path)
	return oneLine(string(b[max(0, len(b)-600):]), 600)
}

// with replaces or adds variables.
func with(env []string, kv ...string) []string {
	out := make([]string, 0, len(env)+len(kv))
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		keep := true
		for _, x := range kv {
			keep = keep && !strings.HasPrefix(x, k+"=")
		}
		if keep {
			out = append(out, e)
		}
	}
	return append(out, kv...)
}

func getenv(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], key+"="); ok {
			return v
		}
	}
	return ""
}
