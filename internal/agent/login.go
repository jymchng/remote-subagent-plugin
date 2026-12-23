package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
)

// maxLogin is more than any of these files has.
const maxLogin = 256 << 10

// LoginFile is where an agent keeps what `login` gave it: keys and tokens, nothing else. "" for an unknown agent.
func LoginFile(name string, env []string) string {
	home := getenv(env, "HOME")
	or := func(key, dir string) string {
		if v := getenv(env, key); v != "" {
			return v
		}
		return dir
	}
	switch name {
	case "codex":
		return filepath.Join(or("CODEX_HOME", filepath.Join(home, ".codex")), "auth.json")
	case "fdx":
		return or("FDX_AUTH_FILE", filepath.Join(home, ".fdx", "auth", "credentials.json"))
	case "onlybash":
		return filepath.Join(or("ONLYBASH_HOME", or("ONLYBASH_CONFIG_DIR", filepath.Join(home, ".onlybash"))), "auth.json")
	case "opencode":
		return filepath.Join(or("XDG_DATA_HOME", filepath.Join(home, ".local", "share")), "opencode", "auth.json")
	}
	return ""
}

// Logins reads the login files of these agents, by agent. One that keeps its login elsewhere, such as in the system's keyring, or
// has none is left out.
func Logins(names, env []string) map[string]string {
	out := map[string]string{}
	for _, i := range Infos {
		if !slices.Contains(names, i.Name) {
			continue
		}
		b, err := os.ReadFile(LoginFile(i.Name, env))
		var any map[string]json.RawMessage
		if err == nil && len(b) <= maxLogin && json.Unmarshal(b, &any) == nil && len(any) > 0 {
			out[i.Name] = string(b)
		}
	}
	return out
}
