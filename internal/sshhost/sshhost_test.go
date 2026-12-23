package sshhost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/sshconn"
)

const testID = "0123456789ab"

// fakeSSH installs an ssh that runs the remote command here, in a throwaway home, with the given shell. It records
// its arguments, one call per line.
func fakeSSH(t *testing.T, shell string) (home, log string) {
	t.Helper()
	dir := t.TempDir()
	home, log = filepath.Join(dir, "home"), filepath.Join(dir, "calls")
	if err := os.MkdirAll(filepath.Join(home, ".local", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "ssh")
	text := "#!/bin/bash\n{ printf '%q ' \"$@\"; echo; } >>" + log + "\nfor last; do :; done\n" +
		"[ -z \"$FAKE_SSH_FAIL\" ] || { echo \"$FAKE_SSH_FAIL\" >&2; exit 255; }\n" +
		"echo 'Welcome to this machine'\n" +
		"cd " + home + " && exec env -i HOME=" + home + " PATH=/usr/bin:/bin SHELL=/bin/bash " + shell + " -c \"$last\"\n"
	if err := os.WriteFile(bin, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	sshconn.Configure(bin, 0)
	t.Cleanup(func() { sshconn.Configure("ssh", 0) })
	return home, log
}

func putClaude(t *testing.T, home string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, ".local/bin/claude"), []byte("#!/bin/sh\necho '2.1.350 (Claude Code)'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func client(name string) Client {
	return Client{Host: Host{Name: name, Dest: "user@gpu1", Port: 2222}, MeshShort: testID}
}

func ctx10(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// The script probes, takes a binary and purges, whichever shell reads it: some read their input in blocks.
func TestProbeUploadPurge(t *testing.T) {
	for _, sh := range []string{"/bin/sh", "bash", "dash", "busybox sh", "zsh"} {
		if _, err := exec.LookPath(strings.Fields(sh)[0]); err != nil {
			continue
		}
		t.Run(sh, func(t *testing.T) {
			home, _ := fakeSSH(t, sh)
			if !strings.HasPrefix(sh, "/") { // `exec sh -s` finds this shell
				p := filepath.Join(home, "sh")
				real, _ := exec.LookPath(strings.Fields(sh)[0])
				_ = os.Symlink(real, p)
				b, _ := os.ReadFile(filepath.Join(filepath.Dir(home), "ssh"))
				os.WriteFile(filepath.Join(filepath.Dir(home), "ssh"), bytes.Replace(b, []byte("PATH="), []byte("PATH="+home+":"), 1), 0o755)
			}
			putClaude(t, home)
			if err := os.WriteFile(filepath.Join(home, ".local/bin/opencode"), []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "rsap")
			// newlines and text that would run if a shell read it
			data := bytes.Repeat([]byte("purge\nexit\n\x00\xff$(touch pwned)\n"), 60000)
			if err := os.WriteFile(file, data, 0o600); err != nil {
				t.Fatal(err)
			}
			sum, err := Checksum(file)
			if err != nil {
				t.Fatal(err)
			}
			c, ctx := client("box"), ctx10(t)
			s, err := c.Open(ctx, sum)
			if err != nil {
				t.Fatal(err)
			}
			p := s.Probe
			if !Supported(p.OS, p.Arch) || p.Base != home+"/.rsap-guest" || p.Claude != home+"/.local/bin/claude" ||
				p.ClaudeVersion != "2.1.350 (Claude Code)" || p.DiskFree <= 0 || p.Guest != "none" || p.Exec != "ok" || p.Have || p.Login == "yes" ||
				!slices.Contains(p.Agents, "opencode") || slices.Contains(p.Agents, "no-such-agent") {
				t.Fatalf("%+v", p)
			}
			if err := s.Check(); err != nil {
				t.Fatal(err)
			}
			if err := s.Upload(ctx, file); err != nil {
				t.Fatal(err)
			}
			s.Close()
			dst := filepath.Join(home, ".rsap-guest/bin", sum, "rsap")
			if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("the file arrived changed: %v", err)
			}
			if st, _ := os.Stat(dst); st.Mode().Perm() != 0o700 {
				t.Errorf("mode %v", st.Mode())
			}

			gh := filepath.Join(home, ".rsap-guest", testID)
			work := filepath.Join(home, ".rsap-guest", "work-"+testID)
			for _, d := range []string{gh, work + "/empty", work + "/used"} {
				os.MkdirAll(d, 0o755)
			}
			os.WriteFile(gh+"/guest.json", []byte("{}"), 0o600)
			os.WriteFile(work+"/used/result", nil, 0o600)
			s, err = c.Open(ctx, sum)
			if err != nil {
				t.Fatal(err)
			}
			if !s.Probe.Have || s.Probe.Guest != "stopped" {
				t.Errorf("%+v", s.Probe)
			}
			// Logins of other agents that the guest was given: one as it was, one changed there since.
			logins := filepath.Join(home, ".rsap-guest", testID, "logins")
			for p, text := range map[string]string{logins + "/codex": "k", logins + "/codex.path": home + "/a b/x.json", home + "/a b/x.json": "k",
				logins + "/fdx": "k", logins + "/fdx.path": home + "/fdx/y.json", home + "/fdx/y.json": "own"} {
				if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte(text), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			left, err := s.Purge(ctx)
			s.Close()
			if err != nil || len(left) != 2 || left[0] != work || !strings.Contains(left[1], "login of fdx,") {
				t.Errorf("left %q, %v", left, err)
			}
			if _, err := os.Stat(home + "/a b"); err == nil {
				t.Error("the given login stays")
			}
			if b, _ := os.ReadFile(home + "/fdx/y.json"); string(b) != "own" {
				t.Error("the host's own login is gone")
			}
			var rest []string
			filepath.Walk(filepath.Join(home, ".rsap-guest"), func(p string, _ os.FileInfo, _ error) error {
				rest = append(rest, strings.TrimPrefix(p, home+"/.rsap-guest"))
				return nil
			})
			if strings.Join(rest, " ") != " /work-"+testID+" /work-"+testID+"/used /work-"+testID+"/used/result" {
				t.Errorf("left behind: %q", rest)
			}
			if _, err := os.Stat(filepath.Join(home, "pwned")); err == nil {
				t.Error("the uploaded bytes were run")
			}
		})
	}
}

// A purge touches nothing that a guest did not make, and a probe leaves nothing.
func TestScriptLeavesOthersAlone(t *testing.T) {
	home, _ := fakeSSH(t, "/bin/sh")
	c, ctx := client("box"), ctx10(t)
	s, err := c.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(filepath.Join(home, ".rsap-guest")); err == nil {
		t.Error("a probe left a directory")
	}
	other := filepath.Join(home, ".rsap-guest", "ba9876543210")
	mine := filepath.Join(home, ".rsap-guest", testID)
	bin := filepath.Join(home, ".rsap-guest", "bin", "x")
	for _, d := range []string{other, mine, bin} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(other+"/guest.json", nil, 0o600)
	if s, err = c.Open(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for _, d := range []string{other, mine, bin} { // mine holds no guest.json: not a guest's
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s is gone", d)
		}
	}
}

// Every ssh call runs one of the three fixed commands, with checked tokens only (P35-R11).
func TestRemoteCommandsAreConstants(t *testing.T) {
	home, log := fakeSSH(t, "/bin/sh")
	putClaude(t, home)
	c, ctx := client("box"), ctx10(t)
	c.Host.Identity = "/keys/a b"
	sum := strings.Repeat("ab", 32)
	s, err := c.Open(ctx, sum)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	dir := filepath.Join(s.Probe.Base, "bin", sum)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(dir+"/rsap", []byte("#!/bin/sh\n[ $2 = attach ] && { echo hi; echo '@@attach=ok'; exec cat; }\nread -r l; echo hi; printf '%s\\n' \"$l\"\n"), 0o755)
	req := map[string]string{"prompt": "'; $(touch pwned) `id` \"\n"}
	rep := map[string]string{}
	conn, _, err := c.Serve(ctx, s.Probe.Base, sum, req, &rep)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if rep["prompt"] != req["prompt"] {
		t.Errorf("%q", rep)
	}
	conn, err = c.Attach(ctx, s.Probe.Base, sum)
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte("ping"))
	b := make([]byte, 4)
	if _, err := conn.Read(b); err != nil || string(b) != "ping" {
		t.Errorf("%q %v", b, err)
	}
	conn.Close()
	for _, bad := range []string{"/home/a b", "/x;id", "/x$(id)", "relative", "/x\ny", ""} {
		if _, err := c.Attach(ctx, bad, sum); err == nil {
			t.Errorf("base %q was put into a command", bad)
		}
	}
	if _, err := c.Attach(ctx, "/ok/dir", "abc; id"); err == nil {
		t.Error("a bad checksum was put into a command")
	}
	calls, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	head := `^-T -o BatchMode=yes -o ConnectTimeout=10 (-o ServerAliveInterval=15 -o ServerAliveCountMax=3 )?-i /keys/a\\ b -p 2222 -l user -- gpu1 `
	want := []string{`exec\\ sh\\ -s ?$`, `exec\\ [A-Za-z0-9._/-]+/rsap\\ guest\\ serve\\ --home\\ [A-Za-z0-9._/-]+ ?$`, `exec\\ [A-Za-z0-9._/-]+/rsap\\ guest\\ attach\\ --home\\ [A-Za-z0-9._/-]+ ?$`}
	if len(lines) != len(want) {
		t.Fatalf("%d ssh calls, want %d: %q", len(lines), len(want), lines)
	}
	for i, w := range want {
		if !regexp.MustCompile(head + w).MatchString(lines[i]) {
			t.Errorf("call %d: %s", i, lines[i])
		}
	}
	if _, err := os.Stat(filepath.Join(home, "pwned")); err == nil {
		t.Error("the request was run by a shell")
	}
}

func TestErrorCodes(t *testing.T) {
	fakeSSH(t, "/bin/sh")
	for msg, want := range map[string]string{
		"user@gpu1: Permission denied (publickey).": CodeAuth,
		"No ED25519 host key is known for gpu1 and you have requested strict checking. Host key verification failed.": CodeHostKey,
		"ssh: connect to host gpu1 port 22: Connection refused":                                                       CodeUnreachable,
		"ssh: Could not resolve hostname gpu1: Name or service not known":                                             CodeUnreachable,
	} {
		t.Setenv("FAKE_SSH_FAIL", msg)
		if _, err := client("box").Open(ctx10(t), ""); code(err) != want {
			t.Errorf("%s: %v", msg, err)
		}
		if _, err := client("box").Attach(ctx10(t), "/x/y", strings.Repeat("a", 64)); code(err) != want {
			t.Errorf("attach: %s: %v", msg, err)
		}
	}
	s := &Session{host: Host{Name: "box"}, Probe: Probe{OS: "linux", Arch: "riscv64", Exec: "ok"}}
	if code(s.Check()) != CodePlatform {
		t.Error(s.Check())
	}
	s.Probe = Probe{OS: "linux", Arch: "amd64", Exec: "ok", Base: "/home/x/.rsap-guest"}
	if code(s.Check()) != CodeClaude {
		t.Error(s.Check())
	}
	s.Probe = Probe{OS: "linux", Arch: "amd64"}
	if code(s.Check()) != CodeNoExec {
		t.Error(s.Check())
	}
}

func TestHosts(t *testing.T) {
	good := Host{Name: "gpu1", Dest: "user@gpu1"}
	for _, f := range []func(*Host){
		func(h *Host) { h.Name = "GPU" }, func(h *Host) { h.Name = "auto" }, func(h *Host) { h.Dest = "-oProxyCommand=id" },
		func(h *Host) { h.Dest = "a b" }, func(h *Host) { h.Dest = "" }, func(h *Host) { h.Dest = "gpu1:22" }, func(h *Host) { h.Dest = "gpu1/9" },
		func(h *Host) { h.Port = 70000 }, func(h *Host) { h.Auto = "yes" }, func(h *Host) { h.Identity = "key" },
		func(h *Host) { h.GuestDir = "/" }, func(h *Host) { h.GuestDir = "/tmp" }, func(h *Host) { h.GuestDir = "/a/../b" },
		func(h *Host) { h.GuestDir = "/a/b; id" }, func(h *Host) { h.GuestDir = "a/b" }, func(h *Host) { h.ClaudePath = "claude" },
	} {
		h := good
		if f(&h); h.Validate() == nil {
			t.Errorf("accepted: %+v", h)
		}
	}
	p := filepath.Join(t.TempDir(), "hosts.json")
	tb, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := tb.Put(good); err != nil {
		t.Fatal(err)
	}
	tb.SetPin("gpu1", "aa")
	tb.SetPin("other", "bb")
	if tb, err = Open(p); err != nil || len(tb.All()) != 1 {
		t.Fatalf("%v %+v", err, tb.All())
	}
	if h, _ := tb.Get("gpu1"); h.Pin != "aa" || h.Dest != good.Dest {
		t.Errorf("%+v", h)
	}
	for addr, want := range map[string]Host{
		"ssh://user@Box_1:2222": {Name: "ssh-box-1", Dest: "user@Box_1", Port: 2222, AdHoc: true},
		"ssh://10.0.0.5":        {Name: "ssh-10-0-0-5", Dest: "10.0.0.5", AdHoc: true},
	} {
		if h, err := AdHoc(addr); err != nil || h != want {
			t.Errorf("%s: %+v %v", addr, h, err)
		}
	}
	for _, bad := range []string{"ssh://-x", "ssh://a/9", "gpu1", "ssh://u:p@h"} {
		if _, err := AdHoc(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// A host needs Claude Code or one of the other coding agents.
func TestCheckWantsAnAgent(t *testing.T) {
	s := &Session{Probe: Probe{OS: "linux", Arch: "amd64", Base: "/h/.rsap-guest", Exec: "ok"}, host: Host{Name: "box"}}
	var e *Error
	if err := s.Check(); !errors.As(err, &e) || e.Code != CodeClaude {
		t.Errorf("a host without any: %v", err)
	}
	s.Probe.Agents = []string{"codex"}
	if err := s.Check(); err != nil {
		t.Errorf("a host with codex: %v", err)
	}
}
