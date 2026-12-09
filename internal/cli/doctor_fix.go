package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
)

// `rsap doctor --fix` applies only repairs that are safe and reversible, for problems
// doctor itself reports (PRD-16 P16-R1). It never starts or stops the daemon and never
// deletes anything except a hook.port or rsapd.pid whose daemon is gone.

// fixAction is one repair that was applied, or one that was declined.
type fixAction struct {
	Action string `json:"action"` // mkdir, chmod, remove, rewrite-hooks
	Path   string `json:"path"`
	Detail string `json:"detail"`
}

// adminRefuses is true when nothing accepts connections on the admin socket.
func adminRefuses(cfg daemon.Config) bool {
	c, err := net.DialTimeout("unix", cfg.AdminSocket(), 2*time.Second)
	if err != nil {
		return true
	}
	c.Close()
	return false
}

// readPIDFile returns the pid in a pid file: ok false when the file is unreadable or
// not a number.
func readPIDFile(path string) (pid int, exists, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, !os.IsNotExist(err), false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return n, true, err == nil && n > 0
}

// applyFixes performs the repairs and returns what it did and what it declined.
func applyFixes(cfg daemon.Config, hookFiles []string) (done, refused []fixAction) {
	do := func(a fixAction) { done = append(done, a) }
	no := func(a fixAction) { refused = append(refused, a) }

	// 1. RSAP_HOME exists with mode 0700.
	switch st, err := os.Lstat(cfg.Home); {
	case os.IsNotExist(err):
		if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
			no(fixAction{"mkdir", cfg.Home, err.Error()})
		} else {
			do(fixAction{"mkdir", cfg.Home, "created with mode 0700"})
		}
	case err != nil:
		no(fixAction{"mkdir", cfg.Home, err.Error()})
	case st.Mode()&os.ModeSymlink != 0 || !st.IsDir():
		no(fixAction{"chmod", cfg.Home, "not a plain directory; left alone"})
	case st.Mode().Perm() != 0o700:
		old := st.Mode().Perm()
		if err := os.Chmod(cfg.Home, 0o700); err != nil {
			no(fixAction{"chmod", cfg.Home, err.Error()})
		} else {
			do(fixAction{"chmod", cfg.Home, fmt.Sprintf("mode %04o -> 0700", old)})
		}
	}

	// 2. Stale hook.port / rsapd.pid: only when the admin socket refuses connections and
	// the recorded pid is gone.
	if _, err := os.Lstat(cfg.Home); err == nil && adminRefuses(cfg) {
		pid, pidExists, pidOK := readPIDFile(cfg.PIDFile())
		_, perr := os.Lstat(cfg.PortFile())
		portExists := perr == nil
		alive := pidOK && pidAlive(pid)
		switch {
		case alive:
			if pidExists || portExists {
				no(fixAction{"remove", cfg.PIDFile(), fmt.Sprintf("pid %d is still running although the admin socket refuses connections; left alone", pid)})
			}
		default:
			for _, p := range []struct {
				path   string
				exists bool
			}{{cfg.PIDFile(), pidExists}, {cfg.PortFile(), portExists}} {
				if !p.exists {
					continue
				}
				why := "its daemon is not running (admin socket refuses connections)"
				if pidOK {
					why = fmt.Sprintf("pid %d is gone and the admin socket refuses connections", pid)
				}
				if err := os.Remove(p.path); err != nil {
					no(fixAction{"remove", p.path, err.Error()})
				} else {
					do(fixAction{"remove", p.path, "stale: " + why})
				}
			}
		}
	}

	// 3. Files in RSAP_HOME that group or others can access, including the token and the
	// admin socket: chmod 0600. Top level only; symlinks and directories are not touched.
	if ents, err := os.ReadDir(cfg.Home); err == nil {
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			names = append(names, e.Name())
		}
		sort.Strings(names)
		for _, n := range names {
			p := filepath.Join(cfg.Home, n)
			st, err := os.Lstat(p)
			if err != nil || st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if m := st.Mode().Perm(); m&0o077 != 0 {
				if err := os.Chmod(p, 0o600); err != nil {
					no(fixAction{"chmod", p, err.Error()})
				} else {
					do(fixAction{"chmod", p, fmt.Sprintf("mode %04o -> 0600", m)})
				}
			}
		}
	}

	// 4. hooks.json with an http SessionStart hook.
	for _, f := range hookFiles {
		a, refusedIt := fixHooksFile(f)
		if a != nil {
			if refusedIt {
				no(*a)
			} else {
				do(*a)
			}
		}
	}
	return done, refused
}

// shellQuote quotes s for a POSIX shell command line when it needs it.
func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`!*?[]{}()<>|&;#~") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// fixHooksFile converts http SessionStart hooks in path to command hooks. It returns nil
// when there is nothing to convert, and refused=true when it declined to.
func fixHooksFile(path string) (a *fixAction, refused bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false // doctor already reports an unreadable file
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, false // invalid JSON is not ours to repair
	}
	hooks, _ := doc["hooks"].(map[string]any)
	groups, _ := hooks["SessionStart"].([]any)
	exe, err := os.Executable()
	if err == nil {
		if r, e := filepath.EvalSymlinks(exe); e == nil {
			exe = r
		}
		exe, err = filepath.Abs(exe)
	}
	changed := 0
	var newEntries []func()
	for _, g := range groups {
		gm, _ := g.(map[string]any)
		hs, _ := gm["hooks"].([]any)
		for i, h := range hs {
			hm, _ := h.(map[string]any)
			if t, _ := hm["type"].(string); !strings.EqualFold(t, "http") {
				continue
			}
			changed++
			hs, i, hm := hs, i, hm
			newEntries = append(newEntries, func() {
				nh := map[string]any{"type": "command", "command": shellQuote(exe) + " hook sessionstart"}
				if t, ok := hm["timeout"]; ok {
					nh["timeout"] = t
				}
				hs[i] = nh
			})
		}
	}
	if changed == 0 {
		return nil, false
	}
	if err != nil {
		return &fixAction{"rewrite-hooks", path, "cannot resolve the rsap binary: " + err.Error()}, true
	}
	bak := path + ".bak"
	if _, err := os.Lstat(bak); err == nil {
		return &fixAction{"rewrite-hooks", path, bak + " already exists; refusing to overwrite it. Move it away and re-run"}, true
	}
	st, err := os.Stat(path)
	if err != nil {
		return &fixAction{"rewrite-hooks", path, err.Error()}, true
	}
	mode := st.Mode().Perm()
	if err := writeExclusive(bak, raw, mode); err != nil {
		return &fixAction{"rewrite-hooks", path, "cannot write " + bak + ": " + err.Error()}, true
	}
	for _, f := range newEntries {
		f()
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		os.Remove(bak)
		return &fixAction{"rewrite-hooks", path, err.Error()}, true
	}
	tmp := path + ".rsap-tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), mode); err != nil {
		os.Remove(bak)
		return &fixAction{"rewrite-hooks", path, err.Error()}, true
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		os.Remove(bak)
		return &fixAction{"rewrite-hooks", path, err.Error()}, true
	}
	return &fixAction{"rewrite-hooks", path, fmt.Sprintf("%d SessionStart hook(s) changed from type http to type command (%s hook sessionstart); original saved as %s",
		changed, shellQuote(exe), bak)}, false
}

func writeExclusive(path string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}
