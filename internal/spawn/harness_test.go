package spawn

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// fakeBin is the fake claude, built once in TestMain.
var fakeBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "spawn-fake-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fakeBin = filepath.Join(dir, "claude")
	build := exec.Command("go", "build", "-o", fakeBin, "./testdata/fakeclaude")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building the fake claude: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// world is one test's isolated machine: its own claude home, fake database and registry.
// Nothing here touches the real ~/.claude or ~/.rsap.
type world struct {
	t     *testing.T
	state string
	home  string
	work  string
	reg   *registry.Registry
	sp    *Spawner
}

type opt func(*Config)

// newWorld builds a world. env are FAKE_* variables for the fake claude.
func newWorld(t *testing.T, env map[string]string, opts ...opt) *world {
	t.Helper()
	root := t.TempDir()
	w := &world{t: t, state: filepath.Join(root, "state"), home: filepath.Join(root, "claude"),
		work: filepath.Join(root, "work"), reg: registry.New("mach1")}
	for _, d := range []string{w.state, w.home, w.work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{
		Machine: "mach1", Registry: w.reg, ClaudeBin: fakeBin, ClaudeHome: w.home, Cwd: w.work,
		Env:   []string{"FAKE_STATE=" + w.state, "FAKE_CLAUDE_HOME=" + w.home},
		Guard: func() error { return nil }, PollInterval: 20 * time.Millisecond,
		StopTimeout: 5 * time.Second, FileGrace: 400 * time.Millisecond,
		StopSettle: 100 * time.Millisecond,
	}
	for k, v := range env {
		cfg.Env = append(cfg.Env, k+"="+v)
	}
	for _, o := range opts {
		o(&cfg)
	}
	sp, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	w.sp = sp
	t.Cleanup(func() {
		sp.Close()
		w.killAll()
	})
	return w
}

// killAll ends every fake session process this world started.
func (w *world) killAll() {
	for _, r := range w.db() {
		if r.PID > 0 {
			_ = syscall.Kill(r.PID, syscall.SIGKILL)
		}
	}
}

type dbRec struct {
	Short, UUID, Name, Model, Agent string
	PID                             int
}

// db lists the fake's sessions: one per distinct session ever created.
func (w *world) db() []dbRec {
	var out []dbRec
	m, _ := filepath.Glob(filepath.Join(w.state, "db", "*.json"))
	for _, p := range m {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var r dbRec
		if json.Unmarshal(b, &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

type argvRec struct {
	Kind        string   `json:"kind"`
	Argv        []string `json:"argv"`
	Cwd         string   `json:"cwd"`
	RSAPDisable string   `json:"rsap_disable"`
}

// argvLog is every claude invocation the fake saw, in order.
func (w *world) argvLog() []argvRec {
	var out []argvRec
	f, err := os.Open(filepath.Join(w.state, "argv.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		var r argvRec
		if json.Unmarshal(sc.Bytes(), &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

func (w *world) argvOf(kind string) []argvRec {
	var out []argvRec
	for _, r := range w.argvLog() {
		if r.Kind == kind {
			out = append(out, r)
		}
	}
	return out
}

type event struct {
	At   int64
	What string
}

func (w *world) events() []event {
	var out []event
	f, err := os.Open(filepath.Join(w.state, "events.log"))
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		at, what, _ := strings.Cut(sc.Text(), " ")
		n, _ := strconv.ParseInt(at, 10, 64)
		out = append(out, event{n, what})
	}
	return out
}

// maxConcurrentSpawns replays spawn-start/spawn-end and returns the peak overlap.
func (w *world) maxConcurrentSpawns() int {
	type edge struct {
		at    int64
		delta int
	}
	var edges []edge
	for _, e := range w.events() {
		switch {
		case strings.HasPrefix(e.What, "spawn-start "):
			edges = append(edges, edge{e.At, +1})
		case strings.HasPrefix(e.What, "spawn-end "):
			edges = append(edges, edge{e.At, -1})
		}
	}
	// Ends sort before starts at the same instant.
	for i := 1; i < len(edges); i++ {
		for j := i; j > 0 && (edges[j].at < edges[j-1].at ||
			edges[j].at == edges[j-1].at && edges[j].delta < edges[j-1].delta); j-- {
			edges[j], edges[j-1] = edges[j-1], edges[j]
		}
	}
	cur, peak := 0, 0
	for _, e := range edges {
		cur += e.delta
		if cur > peak {
			peak = cur
		}
	}
	return peak
}

func (w *world) agentsCalls() int { return len(w.argvOf("agents")) }

func eventIndex(evs []event, prefix string) int {
	for i, e := range evs {
		if strings.HasPrefix(e.What, prefix) {
			return i
		}
	}
	return -1
}

// writeTranscript appends lines to a hand-made transcript for tests that do not need the fake.
func writeTranscript(t *testing.T, home, sessionID string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(home, "projects", "-proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, sessionID+".jsonl")
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		if _, err := f.WriteString(l + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	return p
}
