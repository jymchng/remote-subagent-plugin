package discover

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func strconvItoa(i int) string { return strconv.Itoa(i) }

func hexID(i int) string { return fmt.Sprintf("%08x-0000-4000-8000-000000000000", 0xc0de0000+i) }

// fakeProc builds a /proc tree with n pids starting at first, each with stat field 22 = 777.
func fakeProc(t testing.TB, n, first int) string {
	t.Helper()
	root, err := os.MkdirTemp("", "fakeproc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	// pid (comm) S ppid ... field 22 is the 20th after ")".
	stat := "1 (cla ) ude) S " + strings.Repeat("0 ", 18) + "777 0 0\n"
	for i := 0; i < n; i++ {
		d := filepath.Join(root, strconv.Itoa(first+i))
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "stat"), []byte(stat), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestParseStatStartField22(t *testing.T) {
	// comm may contain spaces and ')': parsing starts after the LAST ')'.
	line := "4242 (a ) b) S 1 4242 4242 0 -1 4194304 100 0 0 0 1 2 0 0 20 0 1 0 987654 1000 100 18446744073709551615 0 0\n"
	got, err := parseStatStart([]byte(line))
	if err != nil || got != 987654 {
		t.Fatalf("%d %v", got, err)
	}
	for _, bad := range []string{"", "no parens", "1 (x) S 1 2"} {
		if _, err := parseStatStart([]byte(bad)); err == nil {
			t.Fatalf("%q must fail", bad)
		}
	}
}

func TestParseStatMatchesRealProc(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc")
	}
	a, err := procStartTicks("/proc", os.Getpid())
	if err != nil || a == 0 {
		t.Fatal(a, err)
	}
	b, _ := procStartTicks("/proc", os.Getpid())
	if a != b {
		t.Fatal("start time must be stable")
	}
}

func TestLooksLikeClaude(t *testing.T) {
	cases := []struct {
		exe  string
		argv []string
		want bool
	}{
		{"/home/dev/.local/share/claude/versions/2.1.339", []string{"claude", "agents"}, true},
		{"/home/dev/.local/share/claude/versions/2.1.339", nil, true},
		{"/usr/local/bin/claude", nil, true},
		{"/usr/bin/node", []string{"/usr/bin/claude", "--bg"}, true},
		{"/usr/bin/python3.14", []string{"python3", "x.py"}, false},
		{"", []string{"sleep", "1"}, false},
		{"/usr/bin/vim", []string{"vim", "claude.txt"}, false},
		{"/home/u/claude-notes/bin/tool", []string{"tool"}, false}, // "claude-notes" is not "claude"
	}
	for _, c := range cases {
		if got := looksLikeClaude(c.exe, c.argv); got != c.want {
			t.Errorf("%q %v: got %v", c.exe, c.argv, got)
		}
	}
}

func TestProcIsClaudeFromFakeProc(t *testing.T) {
	root := t.TempDir()
	d := filepath.Join(root, "5")
	os.MkdirAll(d, 0o755)
	os.Symlink("/x/claude/versions/2.1.339", filepath.Join(d, "exe"))
	os.WriteFile(filepath.Join(d, "cmdline"), []byte("sleep\x00120\x00"), 0o644)
	if !procIsClaude(root, 5) {
		t.Fatal("exe under a claude/ install dir must count")
	}
	os.Remove(filepath.Join(d, "exe"))
	os.Symlink("/usr/bin/sleep", filepath.Join(d, "exe"))
	if procIsClaude(root, 5) {
		t.Fatal("sleep is not claude")
	}
	if procIsClaude(root, 6) {
		t.Fatal("missing pid is not claude")
	}
}

func TestParseVersionAndRange(t *testing.T) {
	for _, c := range []struct {
		v        string
		in, okay bool
	}{
		{"2.1.332", true, true}, {"2.1.339", true, true}, {"2.1.336 (Claude Code)", true, true},
		{"v2.1.335", true, true}, {"2.1.331", false, true}, {"2.1.352", true, true}, {"2.1.353", false, true},
		{"2.1.336-beta.1", true, true}, {"1.9.9", false, true}, {"2.1", false, false}, {"x", false, false},
	} {
		in, ok := InTestedRange(c.v)
		if in != c.in || ok != c.okay {
			t.Errorf("%q: in=%v ok=%v", c.v, in, ok)
		}
	}
}

func TestAutoAlias(t *testing.T) {
	hex := "0123456789abcdef0123456789abcdef"
	cases := []struct{ machine, cwd, want string }{
		{"m1", "/work/My Project", "m1-my-project-0123"},
		{"gpu1", "/home/u/App.v2", "gpu1-app-v2-0123"},
		{"m1", "/", "m1-session-0123"}, // base of "/" is "/": sanitises to nothing
		{"m1", "", "m1-session-0123"},
		{"m1", "/w/ünï", "m1-n-0123"},
		{"m1", "/w/___", "m1-___-0123"},
	}
	for _, c := range cases {
		got := autoAlias(c.machine, c.cwd, hex, 0)
		if got != c.want {
			t.Errorf("%s %q: %q want %q", c.machine, c.cwd, got, c.want)
		}
	}
	// Retry n takes the n-th window.
	if got := autoAlias("m1", "/w/app", hex, 1); got != "m1-app-4567" {
		t.Fatal(got)
	}
	// Long names are cut to the 32-character alias limit and stay valid; so do weird ones.
	for _, cwd := range []string{strings.Repeat("x", 200), "/w/-" + strings.Repeat("ab-", 30), "/w/%%%", "/w/ ", "/w/.hidden", "/w/\x00\xff"} {
		for try := 0; try < 9; try++ {
			a := autoAlias("a-very-long-machine-name-here", cwd, hex, try)
			if err := entity.ValidAlias(a); err != nil || len(a) > 32 {
				t.Errorf("cwd %q try %d: %q (%d): %v", cwd, try, a, len(a), err)
			}
		}
	}
	if a := autoAlias("m1", "/w/app", "ab", 0); entity.ValidAlias(a) != nil {
		t.Fatal(a)
	}
}

func TestParseSessionFileGolden(t *testing.T) {
	b, err := os.ReadFile("golden/session-interactive-2.1.336.json")
	if err != nil {
		t.Fatal(err)
	}
	var raw struct{ PID int }
	json.Unmarshal([]byte(strings.ToLower(string(b))), &raw)
	s, err := parseSessionFile(b, 976545)
	if err != nil {
		t.Fatal(err)
	}
	if s.PID != 976545 || s.short != "00000000" || s.Kind != "interactive" || s.ProcStart != "429124733" ||
		s.Status != "busy" || s.Version != "2.1.336" || s.Name != "main" || s.StartedAt != 1796608716893 ||
		s.MessagingSocketPath != "/run/user/1000/cc-socks/976545.sock" || s.Cwd != "/home/dev/project" {
		t.Fatalf("%+v", s)
	}
	if _, err := parseSessionFile(b, 1); err == nil {
		t.Fatal("file name pid mismatch must fail")
	}
}

func TestParseSessionFileVariants(t *testing.T) {
	ok := func(js string) sessionFile {
		t.Helper()
		s, err := parseSessionFile([]byte(js), 5)
		if err != nil {
			t.Fatalf("%s: %v", js, err)
		}
		return s
	}
	if s := ok(`{"pid":5,"sessionId":"ABCDEF12-0000-4000-8000-000000000000","procStart":99}`); s.ProcStart != "99" || s.short != "abcdef12" {
		t.Fatalf("%+v", s)
	}
	for _, js := range []string{`{}`, `{"pid":5}`, `{"pid":5,"sessionId":"zz"}`, `{"pid":5,"sessionId":"xyzxyzxy-1"}`, `[]`, `{"pid":"5"}`} {
		if _, err := parseSessionFile([]byte(js), 5); err == nil {
			t.Errorf("%s must fail", js)
		}
	}
}

func TestSessionFileNames(t *testing.T) {
	for n, want := range map[string]bool{
		"123.json": true, "1.json": true, "123.json.bak": false, "123.json.key": false,
		"123." + strings.Repeat("a", 64) + ".key": false, "abc.json": false, ".json": false, "123.JSON": false, "../1.json": false,
	} {
		if sessionFileRe.MatchString(n) != want {
			t.Errorf("%q", n)
		}
		if _, ok := sessionFilePID(n); ok != want {
			t.Errorf("sessionFilePID(%q) = %v", n, ok)
		}
	}
}
