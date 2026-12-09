package spawn

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// TestLiveClaude spawns a real `claude --bg` against a local gateway, in a throwaway HOME.
// It is skipped unless RSAP_LIVE_CLAUDE=1. It never touches the real ~/.claude or ~/.rsap,
// and it only ever stops the sessions it started itself.
//
//	RSAP_LIVE_CLAUDE=1 go test -count=1 -run TestLiveClaude -v ./internal/spawn
//
// Optional: RSAP_LIVE_BASE_URL (default http://localhost:4000), RSAP_LIVE_MODEL (gpt-6-luna),
// RSAP_LIVE_CLAUDE_BIN (default: claude on PATH).
func TestLiveClaude(t *testing.T) {
	if os.Getenv("RSAP_LIVE_CLAUDE") != "1" {
		t.Skip("set RSAP_LIVE_CLAUDE=1 to spawn a real claude --bg")
	}
	bin := os.Getenv("RSAP_LIVE_CLAUDE_BIN")
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("claude"); err != nil {
			t.Skip("claude is not on PATH")
		}
	}
	base := envOr("RSAP_LIVE_BASE_URL", "http://localhost:4000")
	model := envOr("RSAP_LIVE_MODEL", "gpt-6-luna")

	// A short HOME: background sessions keep unix sockets under it, and socket paths are
	// limited to ~100 bytes.
	home, err := os.MkdirTemp("/tmp", "rl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	work := filepath.Join(home, "w")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeHome := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeHome, 0o755); err != nil {
		t.Fatal(err)
	}
	prepareTrust(t, home, work)

	settings := filepath.Join(home, "settings.json")
	sb, _ := json.Marshal(map[string]any{"env": map[string]string{
		"ANTHROPIC_BASE_URL": base, "ANTHROPIC_AUTH_TOKEN": "dummy", "RSAP_DISABLE": "1"}})
	if err := os.WriteFile(settings, sb, 0o600); err != nil {
		t.Fatal(err)
	}

	reg := registry.New("live")
	sp, err := New(Config{
		Machine: "live", Registry: reg, ClaudeBin: bin, ClaudeHome: claudeHome, Cwd: work,
		SettingsFile: settings, SpawnTimeout: 90 * time.Second,
		Env: []string{"HOME=" + home, "ANTHROPIC_BASE_URL=" + base, "ANTHROPIC_AUTH_TOKEN=dummy",
			"CLAUDE_CONFIG_DIR=" + claudeHome, "XDG_RUNTIME_DIR=", "TMPDIR=" + home},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var started []entity.ID
	t.Cleanup(func() {
		// Only sessions this test started, and only through the throwaway HOME.
		stopCtx, c := context.WithTimeout(context.Background(), 60*time.Second)
		defer c()
		for _, id := range started {
			_ = sp.Stop(stopCtx, id)
		}
		sp.Close()
		// The daemon of the THROWAWAY config dir only: the environment is the spawner's, which
		// points HOME and CLAUDE_CONFIG_DIR at the throwaway directory. Never the real one.
		cmd := exec.Command(bin, "daemon", "stop")
		cmd.Env = sp.env
		_ = cmd.Run()
	})

	res, err := sp.Spawn(ctx, Request{Alias: "live-smoke", Model: model, Mode: "auto",
		Prompt: "Reply with exactly the single word PONG and nothing else.", Wait: 120 * time.Second})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	started = append(started, res.ID)
	t.Logf("spawned %s session=%s pid=%d socket=%q model(read back)=%q verified=%v", res.ID, res.SessionID,
		res.PID, res.Socket, res.Model, res.Verified)
	t.Logf("first reply: %q", res.FirstReply)
	if res.SessionID == "" || res.SessionID[:8] != shortOf(res.ID) {
		t.Fatalf("bad ids: %+v", res)
	}
	if res.Model != model {
		t.Errorf("model read back %q, want %q", res.Model, model)
	}
	if !strings.Contains(strings.ToUpper(res.FirstReply), "PONG") {
		t.Errorf("first reply %q does not contain PONG", res.FirstReply)
	}

	// Wake: stop, wait for the pid, resume. The hub must still list ONE session.
	if err := sp.Wake(ctx, res.ID, [][]byte{[]byte("Now reply with exactly the single word PING and nothing else.")}); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	st, ok := sp.waitTurn(ctx, res.SessionID, 1)
	if !ok || !strings.Contains(strings.ToUpper(st.reply(1)), "PING") {
		t.Errorf("second reply %q (finished=%v)", st.reply(1), ok)
	}
	rows, err := sp.fetchAgents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rows {
		if strings.HasPrefix(r.Name, "[LOCAL] live-smoke") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("`claude agents` lists %d sessions named [LOCAL] live-smoke, want 1", n)
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// prepareTrust marks work as trusted and onboarding as done in the throwaway HOME, as
// accepting the trust dialog would (the same fields `rsap trust` writes).
func prepareTrust(t *testing.T, home, work string) {
	t.Helper()
	cfg := map[string]any{
		"hasCompletedOnboarding": true,
		"projects":               map[string]any{work: map[string]any{"hasTrustDialogAccepted": true}},
	}
	b, _ := json.Marshal(cfg)
	for _, p := range []string{filepath.Join(home, ".claude.json"), filepath.Join(home, ".claude", ".claude.json")} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
