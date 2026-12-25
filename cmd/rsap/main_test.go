package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/version"
)

// The test binary is the program when RSAP_TEST_MAIN is set.
func TestMain(m *testing.M) {
	if os.Getenv("RSAP_TEST_MAIN") != "" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestProgram(t *testing.T) {
	home := t.TempDir()
	run := func(args ...string) (stdout, stderr string, code int) {
		var out, diag strings.Builder
		c := exec.Command(os.Args[0], args...)
		c.Env = append(os.Environ(), "RSAP_TEST_MAIN=1", "HOME="+home, "RSAP_HOME="+home+"/.rsap")
		c.Stdout, c.Stderr = &out, &diag
		_ = c.Run()
		return out.String(), diag.String(), c.ProcessState.ExitCode()
	}
	for _, arg := range []string{"version", "--version"} {
		if out, _, code := run(arg); code != 0 || out != version.String()+"\n" {
			t.Errorf("%s: %d %q", arg, code, out)
		}
	}
	if out, _, code := run("help"); code != 0 || !strings.Contains(out, "usage: rsap") {
		t.Errorf("help: %d %q", code, out)
	}
	if out, diag, code := run("no-such-command"); code == 0 || out != "" || !strings.Contains(diag, "no-such-command") {
		t.Errorf("an unknown command: exit %d, %q, %q", code, out, diag)
	}
}
