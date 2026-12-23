package guest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
)

// putLogins gives the host's coding agents the sponsor's logins, and takes back those it no longer gives. What was written is
// kept in home/logins as <agent> and, for the path, <agent>.path: the script's purge reads both. A file that RSAP did not
// write, or that has changed since, is the host's own and is left alone. (An agent changes it when it renews a token.)
func putLogins(home string, logins map[string]string, env []string) error {
	dir := filepath.Join(home, "logins")
	for _, i := range agent.Infos {
		note := filepath.Join(dir, i.Name)
		give := logins[i.Name]
		path := agent.LoginFile(i.Name, env)
		gave, err := os.ReadFile(note)
		if err == nil {
			if b, err := os.ReadFile(note + ".path"); err == nil {
				path = string(b)
			}
		} else if give == "" {
			continue
		}
		cur, cerr := os.ReadFile(path)
		if cerr != nil && !errors.Is(cerr, os.ErrNotExist) {
			return cerr
		}
		there := cerr == nil
		if there && (err != nil || string(cur) != string(gave)) || give != "" && string(gave) == give {
			continue // also when the login that was given has been removed there
		}
		if give == "" {
			if there {
				if err := os.Remove(path); err != nil {
					return err
				}
			}
			_ = os.Remove(note)
			_ = os.Remove(note + ".path")
			continue
		}
		if err := errors.Join(os.MkdirAll(dir, 0o700), os.MkdirAll(filepath.Dir(path), 0o700)); err != nil {
			return err
		}
		for _, f := range [][2]string{{note + ".path", path}, {note, give}, {path, give}} {
			if err := writeFile(f[0], []byte(f[1])); err != nil {
				return fmt.Errorf("the login of %s: %w", i.Name, err)
			}
		}
	}
	return nil
}
