package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoginsReadOnlyWhatWasAskedFor(t *testing.T) {
	home := t.TempDir()
	env := []string{"HOME=" + home, "XDG_DATA_HOME=" + home + "/data"}
	for p, text := range map[string]string{".codex/auth.json": `{"OPENAI_API_KEY":"k"}`, ".fdx/auth/credentials.json": `{"a":1}`,
		"data/opencode/auth.json": `{}`, ".onlybash/auth.json": "not json"} {
		p = filepath.Join(home, p)
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := Logins([]string{"codex", "opencode", "onlybash", "no-such-agent"}, env)
	if len(got) != 1 || got["codex"] != `{"OPENAI_API_KEY":"k"}` {
		t.Errorf("%v", got)
	}
}
