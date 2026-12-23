package guest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
)

func TestLogins(t *testing.T) {
	home, guest := t.TempDir(), t.TempDir()
	env := []string{"HOME=" + home}
	codex, fdx := agent.LoginFile("codex", env), agent.LoginFile("fdx", env)
	put := func(m map[string]string) {
		t.Helper()
		if err := putLogins(guest, m, env); err != nil {
			t.Fatal(err)
		}
	}
	is := func(path, want string) {
		t.Helper()
		if b, _ := os.ReadFile(path); string(b) != want {
			t.Errorf("%s holds %q, want %q", path, b, want)
		}
	}
	write := func(path, text string) {
		t.Helper()
		_ = os.MkdirAll(filepath.Dir(path), 0o700)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(fdx, "own")
	put(map[string]string{"codex": "one", "fdx": "one"})
	is(codex, "one")
	is(fdx, "own") // the host has its own
	for _, p := range []string{codex, filepath.Join(guest, "logins", "codex")} {
		if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", p, st, err)
		}
	}
	put(map[string]string{"codex": "two"})
	is(codex, "two") // the sponsor has another
	write(codex, "renewed there")
	put(map[string]string{"codex": "two"})
	put(map[string]string{"codex": "three"})
	put(nil)
	is(codex, "renewed there")

	write(codex, "two")
	put(nil) // no longer given
	if _, err := os.Stat(codex); err == nil {
		t.Error("a login that is no longer given stays")
	}
	put(map[string]string{"codex": "four"})
	_ = os.Remove(codex)
	put(map[string]string{"codex": "four"})
	if _, err := os.Stat(codex); err == nil {
		t.Error("a login that was removed there comes back")
	}
	is(fdx, "own")
}
