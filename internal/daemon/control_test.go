package daemon

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/mesh"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// twoDaemons starts a founder (alpha) and a joined member (beta), each a real daemon with its own
// home, joined through the real join protocol, with the fake claude, and waits for the link.
// testGuard, when set, is the resource guard of the daemons of twoDaemons.
var testGuard atomic.Pointer[func(machine string) error]

func twoDaemons(t *testing.T) (a, b *Daemon) {
	t.Helper()
	return twoDaemonsLogging(t, nil)
}

// twoDaemonsLogging is twoDaemons with each daemon's JSON log (the production logger, at debug
// level) also written to logs when it is not nil.
func twoDaemonsLogging(t *testing.T, logs io.Writer) (a, b *Daemon) {
	t.Helper()
	root, err := osMkdirTemp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeAll(root) })
	// The fake claude insists on these even for `--version`, which the inventory runs with the
	// daemon's own environment. (Spawned sessions get their per-machine values from spawn.Config.Env.)
	t.Setenv("FAKE_STATE", filepath.Join(root, "version-state"))
	t.Setenv("FAKE_CLAUDE_HOME", filepath.Join(root, "version-claude"))
	ah, bh := filepath.Join(root, "a"), filepath.Join(root, "b")
	m, err := pki.Init(ah, "alpha", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ma, mb := freeAddr(t), freeAddr(t)
	if err := SaveMeshConfig(filepath.Join(ah, "mesh.json"), MeshConfig{Listen: ma}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"alpha", "beta"} {
		for _, sfx := range []string{"-state", "-claude"} {
			if err := os.MkdirAll(filepath.Join(root, m+sfx), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk := func(machine, home, listen string) *Daemon {
		logger := slog.New(slog.NewTextHandler(testWriter{t, machine}, &slog.HandlerOptions{Level: slog.LevelDebug}))
		var ctl *obs.LogControl
		if logs != nil {
			ctl = &obs.LogControl{}
			ctl.Level.Set(slog.LevelDebug)
			logger, _ = obs.NewLogger(obs.LogOptions{Machine: machine, Out: io.MultiWriter(testWriter{t, machine}, logs), JSON: true, Control: ctl})
		}
		d, err := New(Config{Machine: machine, Home: home, ClaudeBin: fakeBin, ClaudeHome: filepath.Join(root, machine+"-claude"),
			HookAddr: "127.0.0.1:0", NoDiscover: true, MeshListen: listen,
			Logger: logger, LogControl: ctl,
			SpawnerConfig: func(c *spawn.Config) {
				c.Env = append(c.Env, "FAKE_STATE="+filepath.Join(root, machine+"-state"), "FAKE_CLAUDE_HOME="+filepath.Join(root, machine+"-claude"))
				c.Guard = func() error {
					if f := testGuard.Load(); f != nil {
						return (*f)(machine)
					}
					return nil
				}
				c.PollInterval = 20 * time.Millisecond
				c.StopTimeout = 5 * time.Second
				c.FileGrace = 400 * time.Millisecond
				c.StopSettle = 100 * time.Millisecond
			},
			MeshLink: func(c *mesh.Config) {
				c.LinkOptions.PingInterval, c.LinkOptions.DeadTimeout = 200*time.Millisecond, 1500*time.Millisecond
				c.RetryMin, c.RegistryEach = 30*time.Millisecond, 300*time.Millisecond
			}})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	a = mk("alpha", ah, ma)
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	tok, err := m.NewToken(time.Hour, 1, []string{ma})
	if err != nil {
		t.Fatal(err)
	}
	if beforeJoin != nil {
		beforeJoin(a.JoinListenAddr())
	}
	joinOver(t, a.JoinListenAddr(), tok, "beta", bh, mb, ma)
	b = mk("beta", bh, mb)
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && !(len(a.Mesh.Peers()) == 1 && len(b.Mesh.Peers()) == 1) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(a.Mesh.Peers()) != 1 || len(b.Mesh.Peers()) != 1 {
		t.Fatal("the two daemons did not link")
	}
	return a, b
}

func TestControlCommandsAcrossTheMesh(t *testing.T) {
	a, b := twoDaemons(t)
	ctx := context.Background()
	call := func(prompt string) string {
		return a.Hook.PreToolUse(ctx, hook.Payload{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "s", Cwd: "/tmp",
			ToolInput: hook.ToolInput{SubagentType: "RemoteClaudeSession", Description: "d", Prompt: prompt}})
	}

	// spawn on beta from alpha
	out := call("--machine beta --name rworker\ndo the thing")
	if !strings.Contains(out, "Started [REMOTE] rworker on machine beta") {
		t.Fatalf("spawn: %s", out)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := b.Registry.ByAlias("rworker"); ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// /machines lists both machines
	if out := call("/machines"); !strings.Contains(out, "alpha") || !strings.Contains(out, "beta") || !strings.Contains(out, Noticef()) {
		t.Fatalf("/machines: %s", out)
	}
	// /list shows the remote session with its label and a uds: address
	if out := call("/list"); !strings.Contains(out, "rworker") || !strings.Contains(out, "REMOTE") || !strings.Contains(out, "uds:") {
		t.Fatalf("/list: %s", out)
	}
	// /kill by v1 address stops it ON BETA
	e, _ := a.Registry.ByAlias("rworker")
	out = call("@[REMOTE]" + string(e.ID) + " /kill")
	if !strings.Contains(out, "stopped") {
		t.Fatalf("/kill: %s", out)
	}
	deadline = time.Now().Add(8 * time.Second)
	var st entity.Status
	for time.Now().Before(deadline) {
		if be, ok := b.Registry.Get(e.ID); ok {
			st = be.Status
			if st == entity.StatusStopped {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if st != entity.StatusStopped {
		t.Fatalf("the session on beta is %q after /kill from alpha, want stopped", st)
	}
	// killing again, an unknown one, and a foreground one are all clear errors, never a spawn
	if out := call("@nobody /kill"); !strings.Contains(out, "Could not stop") {
		t.Fatalf("unknown: %s", out)
	}
}

// Noticef is the marker every denied-call reply starts with.
func Noticef() string { return hook.Notice }

// beforeJoin, when set, runs in twoDaemons after the founder is up and before beta joins.
var beforeJoin func(joinAddr string)

func removeAll(p string) { _ = os.RemoveAll(p) }

// joinOver runs the real join: it dials the founder's join port with the pinned join TLS, saves the
// identity into home, and writes mesh.json pointing at the founder.
func joinOver(t *testing.T, joinAddr, token, machine, home, listen, founder string) {
	t.Helper()
	tok, err := pki.ParseToken(token)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := net.DialTimeout("tcp", joinAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial join port %s: %v", joinAddr, err)
	}
	c := tls.Client(raw, pki.JoinClientTLS(tok))
	defer c.Close()
	id, err := pki.Join(tok, machine, pki.JoinOverConn(c))
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if err := id.Save(home); err != nil {
		t.Fatal(err)
	}
	if err := SaveMeshConfig(filepath.Join(home, "mesh.json"), MeshConfig{Listen: listen, Peers: []mesh.Peer{{Addr: founder}}}); err != nil {
		t.Fatal(err)
	}
}

// testWriter prefixes each daemon's log lines with its machine name and sends them to t.Log.
type testWriter struct {
	t *testing.T
	m string
}

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Logf("[%s] %s", w.m, strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// A refusal by the remote machine (here: an alias that is already taken there) must come back as
// that refusal, with its own code. Before the fix mesh.Call handed the link's *RemoteError to the rpc
// client as a Go error, which it reads as "the transport failed after the request was sent", so every
// refusal was reported as "the session may or may not exist".
func TestRemoteRefusalIsNotReportedAsAmbiguous(t *testing.T) {
	a, b := twoDaemons(t)
	ctx := context.Background()
	spawn := func(alias string) string {
		return a.Hook.PreToolUse(ctx, hook.Payload{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "s", Cwd: "/tmp",
			ToolInput: hook.ToolInput{SubagentType: "RemoteClaudeSession", Description: "d", Prompt: "--machine beta --name " + alias + "\ntask"}})
	}
	if out := spawn("first"); !strings.Contains(out, "Started [REMOTE] first on machine beta") {
		t.Fatalf("first spawn: %s", out)
	}
	// make beta hold the alias for something alpha does not know about yet, then ask for it
	id, _ := entity.MakeID("beta", "deadbeef")
	if err := b.Registry.Put(entity.Entity{ID: id, Machine: "beta", Alias: "taken", Role: entity.RoleBG, Label: entity.LabelRemote, Status: entity.StatusIdle}); err != nil {
		t.Fatal(err)
	}
	out := spawn("taken")
	if strings.Contains(out, "spawn_ambiguous") || strings.Contains(out, "may or may not exist") {
		t.Fatalf("a refusal was reported as an ambiguous outcome: %s", out)
	}
	if !strings.Contains(out, "alias_taken") {
		t.Fatalf("want the remote's alias_taken refusal, got: %s", out)
	}
}
