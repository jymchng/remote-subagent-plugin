package daemon

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
)

// A spawn alpha asks of beta is in beta's audit trail with alpha as the actor (P22-R3): the mesh
// passes the link's peer to the spawner, and the daemon gives the spawner its audit log.
func TestRemoteSpawnIsAuditedWithTheCallingMachine(t *testing.T) {
	a, b := twoDaemons(t)
	out := a.Hook.PreToolUse(context.Background(), hook.Payload{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "s", Cwd: "/tmp",
		ToolInput: hook.ToolInput{SubagentType: "RemoteClaudeSession", Description: "d", Prompt: "--machine beta --name audited\nSECRET-PROMPT-42"}})
	if !strings.Contains(out, "Started [REMOTE] audited on machine beta") {
		t.Fatalf("spawn: %s", out)
	}
	var got []audit.Event
	waitFor(t, 5*time.Second, "spawn record on beta", func() bool {
		evs, _ := audit.ReadAll(b.Audit().Path())
		got = nil
		for _, e := range evs {
			if e.Op == audit.OpSpawn {
				got = append(got, e)
			}
		}
		return len(got) == 1
	})
	e := got[0]
	if e.Result != audit.ResultOK || e.Machine != "beta" || e.ActorMachine != "alpha" || e.Alias != "audited" {
		t.Fatalf("spawn record: %+v", e)
	}
	raw, _ := os.ReadFile(b.Audit().Path())
	if strings.Contains(string(raw), "SECRET-PROMPT-42") {
		t.Fatal("the audit trail holds the prompt")
	}
}

// daemon.New makes an existing, world-readable RSAP_HOME private (S-3).
func TestNewMakesTheHomePrivate(t *testing.T) {
	r := newRig(t, func(c *Config) {
		if err := os.MkdirAll(c.Home, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(c.Home, 0o755)
	})
	st, err := os.Stat(r.cfg.Home)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("home mode %04o, want 0700", st.Mode().Perm())
	}
}

// Clients that open the join port and send nothing do not hold up a real join (S-5): each
// connection is served on its own, and a silent one only waits out its own deadline.
func TestSilentJoinConnectionsDoNotBlockAJoin(t *testing.T) {
	var idle []net.Conn
	beforeJoin = func(addr string) {
		for i := 0; i < 3; i++ {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			idle = append(idle, c)
		}
		time.Sleep(100 * time.Millisecond) // let the founder accept them first
	}
	t.Cleanup(func() {
		beforeJoin = nil
		for _, c := range idle {
			c.Close()
		}
	})
	start := time.Now()
	twoDaemons(t)
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("join took %v behind 3 silent connections", took)
	}
}

// A symlink at the hook token path is refused, not followed (S-6).
func TestLoadTokenRefusesASymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.WriteFile(real, []byte(strings.Repeat("a", 64)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := hook.LoadToken(real); err != nil {
		t.Fatalf("regular token file: %v", err)
	}
	link := filepath.Join(dir, "hook.token")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := hook.LoadToken(link); err == nil {
		t.Fatal("a symlinked token was accepted")
	}
}
