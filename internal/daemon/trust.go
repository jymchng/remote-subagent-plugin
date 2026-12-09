package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

var trustMu sync.Mutex // one writer of ~/.claude.json at a time within this process

// trustClaudeDir records "hasTrustDialogAccepted" for dir in ~/.claude.json, as accepting
// Claude Code's trust dialog would (REQUIREMENTS #14). A background session has nobody to answer
// the dialog. The file is read, edited and replaced atomically, keeping its mode and every key
// RSAP does not own. HOME decides which file, so tests with a throwaway HOME never touch the
// real one.
func trustClaudeDir(dir string) error {
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("trust: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("trust: %w", err)
	}
	path := filepath.Join(home, ".claude.json")
	trustMu.Lock()
	defer trustMu.Unlock()
	data := map[string]any{}
	mode := os.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
		b, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("trust: %w", err)
		}
		if len(b) > 0 {
			if err := json.Unmarshal(b, &data); err != nil {
				return fmt.Errorf("trust: %s is not valid JSON, leaving it alone: %w", path, err)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("trust: %w", err)
	}
	projects, _ := data["projects"].(map[string]any)
	if projects == nil {
		projects = map[string]any{}
	}
	p, _ := projects[dir].(map[string]any)
	if p == nil {
		p = map[string]any{}
	}
	if v, _ := p["hasTrustDialogAccepted"].(bool); v {
		return nil // already trusted: do not rewrite the file
	}
	p["hasTrustDialogAccepted"] = true
	projects[dir] = p
	data["projects"] = projects
	out, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".rsap.tmp"
	if err := os.WriteFile(tmp, out, mode); err != nil {
		return fmt.Errorf("trust: %w", err)
	}
	return os.Rename(tmp, path)
}

// TrustDir marks dir trusted for Claude Code in ~/.claude.json, creating it if needed. It is the
// exported form of trustClaudeDir, used by `rsap trust`.
func TrustDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("trust: %w", err)
	}
	return trustClaudeDir(dir)
}
