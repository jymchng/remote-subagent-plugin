package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestViaSSHTakesTheTokensPort(t *testing.T) {
	for _, c := range [][3]string{
		{"ssh://user@gpu1", "10.0.0.5:7790", "ssh://user@gpu1/7790"},
		{"ssh://user@gpu1/7800", "10.0.0.5:7790", "ssh://user@gpu1/7800"},
		{"ssh://gpu1", "ssh://other", "ssh://gpu1"},
	} {
		if got, err := viaSSH(c[0], []string{c[1]}); err != nil || got != c[2] {
			t.Errorf("%v: %q %v", c, got, err)
		}
	}
	if _, err := viaSSH("ssh://-oProxyCommand=x", nil); err == nil {
		t.Error("an option passed as a host")
	}
}

func TestOutboundOnlyFounderAndPeers(t *testing.T) {
	e := newEnv(t)
	if so, se, code := e.run(nil, "mesh", "init", "--name", "m1", "--listen", "none"); code != 0 {
		t.Fatalf("init: %d %q %q", code, so, se)
	}
	for _, args := range [][]string{{"--host", "10.0.0.5"}, {"--join-via", "ssh://gpu1"}, {"--join-via", "ssh://gpu1", "--host", "x"}, {}} {
		if _, se, code := e.run(nil, append([]string{"mesh", "token"}, args...)...); code != ExitUsage || se == "" {
			t.Errorf("token %v: %d %q", args, code, se)
		}
	}
	if _, _, code := e.run(nil, "mesh", "token", "--join-at", "m2"); code != ExitNotRunning {
		t.Errorf("--join-at without a daemon: %d", code)
	}
	for _, bad := range [][]string{{"m2"}, {"m2", "nohostport"}, {"m2", "ssh://-x"}, {"BAD NAME", "h:1"}, {"--rm"}} {
		if _, _, code := e.run(nil, append([]string{"mesh", "peer"}, bad...)...); code != ExitUsage {
			t.Errorf("peer %v: %d", bad, code)
		}
	}
	e.run(nil, "mesh", "peer", "m2", "10.0.0.5:7777")
	if _, _, code := e.run(nil, "mesh", "peer", "m2", "ssh://user@gpu1"); code != 0 {
		t.Fatalf("peer set: %d", code)
	}
	if so, _, _ := e.run(nil, "mesh", "peer"); !strings.Contains(so, "ssh://user@gpu1") || strings.Contains(so, "10.0.0.5") {
		t.Errorf("peer list: %q", so)
	}
	if _, _, code := e.run(nil, "mesh", "peer", "m2", "--rm"); code != 0 {
		t.Errorf("rm: %d", code)
	}
	if _, _, code := e.run(nil, "mesh", "peer", "m2", "--rm"); code != ExitNotFound {
		t.Errorf("rm twice: %d", code)
	}
	b, _ := os.ReadFile(filepath.Join(rsapHome(e), "mesh.json"))
	if !strings.Contains(string(b), `"none"`) {
		t.Errorf("mesh peer lost the rest of mesh.json: %s", b)
	}
}

func rsapHome(e *env) string {
	for _, v := range e.vars {
		if h, ok := strings.CutPrefix(v, "RSAP_HOME="); ok {
			return h
		}
	}
	e.t.Fatal("no RSAP_HOME in the test environment")
	return ""
}
