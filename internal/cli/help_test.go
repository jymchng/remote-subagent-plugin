package cli

import (
	"bytes"
	"flag"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/help/*.golden")

// Every command answers --help with its usage and exit codes, kept in testdata/help (PRD-16
// acceptance). `go test ./internal/cli -run TestHelpGolden -update` rewrites the files.
func TestHelpGolden(t *testing.T) {
	for _, cmd := range commandNames() {
		var so, se bytes.Buffer
		if code := Run([]string{cmd, "--help"}, nil, &so, &se); code != ExitOK || se.Len() != 0 {
			t.Errorf("%s --help: exit %d, stderr %q", cmd, code, se.String())
			continue
		}
		var h bytes.Buffer
		if code := Run([]string{"help", cmd}, nil, &h, &se); code != ExitOK || h.String() != so.String() {
			t.Errorf("help %s differs from %s --help (exit %d)", cmd, cmd, code)
		}
		f := filepath.Join("testdata", "help", cmd+".golden")
		if *updateGolden {
			os.MkdirAll(filepath.Dir(f), 0o755)
			if err := os.WriteFile(f, so.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(f)
		if err != nil {
			t.Errorf("%s: %v (run with -update)", cmd, err)
			continue
		}
		if so.String() != string(want) {
			t.Errorf("%s --help changed (run with -update if intended):\n--- got\n%s--- want\n%s", cmd, so.String(), want)
		}
		if !strings.HasPrefix(so.String(), "usage: rsap "+cmd) || !strings.Contains(so.String(), "\nexit codes:\n  0  ok\n") {
			t.Errorf("%s --help lacks its usage or exit codes:\n%s", cmd, so.String())
		}
	}
}

// helpTable has exactly the commands of commandTree (which a test keeps equal to Run), every
// exit code it documents has a meaning, and every subcommand appears in its usage.
func TestHelpCoversEveryCommand(t *testing.T) {
	var missing, extra []string
	for _, c := range commandNames() {
		if _, ok := helpTable[c]; !ok {
			missing = append(missing, c)
		}
	}
	for c := range helpTable {
		if _, ok := commandTree[c]; !ok {
			extra = append(extra, c)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing)+len(extra) > 0 {
		t.Fatalf("help missing %v, help for unknown %v", missing, extra)
	}
	for c, h := range helpTable {
		for _, code := range h.exits {
			if _, ok := exitMeaning[code]; !ok {
				t.Errorf("%s: exit %d has no meaning", c, code)
			}
		}
		for _, s := range commandTree[c].subs {
			if c == "log-level" {
				continue // levels, not subcommands
			}
			if !strings.Contains(h.usage, s) {
				t.Errorf("%s: usage does not mention %s", c, s)
			}
		}
	}
}

func TestWantsHelp(t *testing.T) {
	for _, c := range []struct {
		cmd  string
		args []string
		want bool
	}{
		{"stop", []string{"--help"}, true},
		{"spool", []string{"purge", "-h"}, true},
		{"send", []string{"x", "--help"}, false}, // message text
		{"send", []string{"--help"}, true},
		{"spawn", []string{"local", "--", "--help"}, false},
		{"spawn", []string{"local", "say --help"}, false},
		{"ls", nil, false},
	} {
		if got := wantsHelp(c.cmd, c.args); got != c.want {
			t.Errorf("wantsHelp(%s, %q) = %v", c.cmd, c.args, got)
		}
	}
	var so, se bytes.Buffer
	if code := Run([]string{"help", "frob"}, nil, &so, &se); code != ExitUsage {
		t.Fatalf("help frob: %d", code)
	}
}

// P16-R11: `rsap version` and `rsap send` start in under 20 ms. Medians of 15 runs of the real
// binary, each interleaved with a run of /bin/true whose median is subtracted: what the kernel
// takes to create any process on a busy CI runner is not rsap's start-up.
func TestStartupSpeed(t *testing.T) {
	e := newEnv(t)
	trueBin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no true binary for the baseline")
	}
	median := func(d []time.Duration) time.Duration {
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		return d[len(d)/2]
	}
	for _, args := range [][]string{{"version"}, {"send", "@nobody", "hi"}} {
		var d, base []time.Duration
		for i := 0; i < 15; i++ {
			t0 := time.Now()
			exec.Command(trueBin).Run()
			base = append(base, time.Since(t0))
			t0 = time.Now()
			e.run(nil, args...) // send exits 4: no daemon, which is the start-up path measured
			d = append(d, time.Since(t0))
		}
		med, b := median(d), median(base)
		if med-b > 20*time.Millisecond {
			t.Errorf("rsap %s: median %v, process baseline %v: start-up %v, want < 20ms", args[0], med, b, med-b)
		} else {
			t.Logf("rsap %s: median %v, process baseline %v", args[0], med, b)
		}
	}
}

// Every package-level pattern of the binary compiles (they compile lazily, P16-R11).
func TestEveryLazyPatternCompiles(t *testing.T) {
	if err := lazyre.CompileAll(); err != nil {
		t.Fatal(err)
	}
}

// `rsap help` lists every command, so a new one cannot be left out of it.
func TestUsageListsEveryCommand(t *testing.T) {
	var out, errOut strings.Builder
	Run([]string{"help"}, strings.NewReader(""), &out, &errOut)
	for _, c := range commandNames() {
		if c != "help" && !strings.Contains(out.String(), "\n  "+c+" ") && !strings.Contains(out.String(), "\n  "+c+"\n") {
			t.Errorf("rsap help does not list %s", c)
		}
	}
}
