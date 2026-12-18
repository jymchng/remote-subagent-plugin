package spawn

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// P22-R3: every spawn and stop is recorded with the actor, never the prompt.
func TestAuditRecordsSpawnAndStopWithActorNotPrompt(t *testing.T) {
	t.Parallel()
	logPath := filepath.Join(t.TempDir(), audit.FileName)
	w := newWorld(t, nil, func(c *Config) { c.Audit = audit.Open(logPath) })
	const secret = "PROMPT-PAYLOAD-must-not-be-audited"
	ctx := audit.WithActor(context.Background(), audit.Actor{Machine: "beta", Entity: "beta/0123abcd"})
	res, err := w.sp.Spawn(ctx, Request{Alias: "worker", Prompt: secret, Model: "claude-sonnet-5-5", Mode: "plan", Wait: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	// refused: a flag smuggled in as the permission mode
	if _, err := w.sp.Spawn(context.Background(), Request{Alias: "evil", Prompt: secret, Mode: "--dangerously-skip-permissions", Parent: "gamma/89abcdef"}); err == nil {
		t.Fatal("a flag was accepted as a permission mode")
	}
	if err := w.sp.Stop(ctx, res.ID); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatal("the audit trail holds the prompt")
	}
	evs, _ := audit.ReadAll(logPath)
	if len(evs) != 3 {
		t.Fatalf("%d records, want 3: %s", len(evs), raw)
	}
	sp, bad, st := evs[0], evs[1], evs[2]
	if sp.Op != audit.OpSpawn || sp.Result != audit.ResultOK || sp.ActorMachine != "beta" || sp.ActorEntity != "beta/0123abcd" ||
		sp.Target != string(res.ID) || sp.Alias != "worker" || sp.Mode != "plan" || sp.Model != "claude-sonnet-5-5" || sp.Machine != "mach1" {
		t.Fatalf("spawn record %+v", sp)
	}
	// without a context actor, the parent entity names the actor and its machine
	if bad.Op != audit.OpSpawn || bad.Result != audit.ResultRefused || bad.Code != string(CodeBadRequest) ||
		bad.ActorMachine != "gamma" || bad.ActorEntity != "gamma/89abcdef" {
		t.Fatalf("refused spawn record %+v", bad)
	}
	if st.Op != audit.OpStop || st.Result != audit.ResultOK || st.Target != string(res.ID) || st.ActorMachine != "beta" || st.Alias != "worker" {
		t.Fatalf("stop record %+v", st)
	}
}

// fuzzSpawner is a Spawner that never runs claude: only normalize and spawnArgs are used.
func fuzzSpawner(t testing.TB) *Spawner {
	sp, err := New(Config{Machine: "mach1", Registry: registry.New("mach1"), Cwd: t.TempDir(), Guard: func() error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	return sp
}

// P22 acceptance (flag grammar): whatever a caller (a remote machine included) puts in alias, model,
// agent, mode and prompt, the argument vector holds only the spawner's own flags, each value is one
// element that does not start with "-", and the prompt is last (after "--" when it starts with "-").
func FuzzSpawnArgsNeverInjectAFlag(f *testing.F) {
	for _, s := range [][5]string{
		{"builder", "claude-sonnet-5-5", "Explore", "auto", "do X"},
		{"", "--dangerously-skip-permissions", "", "", "hi"},
		{"a", "", "--settings=/etc/passwd", "bypassPermissions", "-p"},
		{"x", "m", "a", "-x", "--"},
		{"[REMOTE] y", "claude-opus[1m]", "a:b/c@d", "plan", "--resume abc"},
		{"../../etc", "m\nx", "a b", "auto\x00", "\x00"},
	} {
		f.Add(s[0], s[1], s[2], s[3], s[4])
	}
	sp := fuzzSpawner(f)
	fixed := map[string]bool{"--bg": true, "--name": true, "--permission-mode": true, "--model": true, "--agent": true, "--settings": true, "--": true}
	f.Fuzz(func(t *testing.T, alias, model, agent, mode, prompt string) {
		req, err := sp.normalize(Request{Alias: alias, Model: model, Agent: agent, Mode: mode, Prompt: prompt})
		if err != nil {
			return
		}
		args := sp.spawnArgs(req)
		if args[0] != "--bg" {
			t.Fatalf("argv %q", args)
		}
		last := len(args) - 1
		if args[last] != req.Prompt {
			t.Fatalf("prompt is not the last element: %q", args)
		}
		if strings.HasPrefix(req.Prompt, "-") && args[last-1] != "--" {
			t.Fatalf("a prompt starting with - is not after --: %q", args)
		}
		for i := 1; i < last; i++ {
			a := args[i]
			if strings.HasPrefix(a, "-") {
				if !fixed[a] {
					t.Fatalf("argv[%d]=%q is a flag the spawner did not choose: %q", i, a, args)
				}
				continue
			}
			// a value: the element before it must be the flag it belongs to
			if !fixed[args[i-1]] || args[i-1] == "--" || args[i-1] == "--bg" {
				t.Fatalf("argv[%d]=%q is a stray value: %q", i, a, args)
			}
		}
	})
}
