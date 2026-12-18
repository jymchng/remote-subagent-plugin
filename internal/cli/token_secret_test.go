package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// `rsap mesh token` prints the token once, on stdout; the hint on stderr does not repeat it
// (threat review S-13: a service that captures stderr would keep a bearer secret).
func TestMeshTokenOnlyOnStdout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("RSAP_HOME", filepath.Join(home, ".rsap"))
	t.Setenv("RSAP_MACHINE", "")
	var out, errb bytes.Buffer
	if code := Run([]string{"mesh", "init", "--name", "founder"}, nil, &out, &errb); code != 0 {
		t.Fatalf("mesh init: %d: %s", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := Run([]string{"mesh", "token", "--host", "127.0.0.1:27999"}, nil, &out, &errb); code != 0 {
		t.Fatalf("mesh token: %d: %s", code, errb.String())
	}
	tok := strings.TrimSpace(out.String())
	if !strings.HasPrefix(tok, "rsap1.") {
		t.Fatalf("stdout %q is not a token", out.String())
	}
	if strings.Contains(errb.String(), tok) {
		t.Fatalf("the token is on stderr too: %s", errb.String())
	}
	if !strings.Contains(errb.String(), "rsap mesh join") {
		t.Fatalf("stderr lost its hint: %s", errb.String())
	}
}
