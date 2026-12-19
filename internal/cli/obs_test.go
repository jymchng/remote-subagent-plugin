package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
)

// fakeAdmin serves the admin socket of a daemon that is not there: every request gets reply(op).
func fakeAdmin(t *testing.T, reply func(op string) any) {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "cto")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	t.Setenv("RSAP_HOME", root)
	t.Setenv("RSAP_MACHINE", "m00")
	ln, err := net.Listen("unix", filepath.Join(root, "rsapd.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				line, _ := bufio.NewReader(c).ReadBytes('\n')
				var req struct {
					Op string `json:"op"`
				}
				_ = json.Unmarshal(line, &req)
				b, _ := json.Marshal(reply(req.Op))
				c.Write(append(b, '\n'))
			}()
		}
	}()
}

var topEpoch = time.Now()

// simTop is a frame from a simulated 20-machine mesh.
func simTop(n int) daemon.TopReply {
	// TakenAt advances exactly 1 s a frame, as the daemon's clock would at 1 Hz; the real clock made
	// the rate depend on scheduling (998.3/s on a loaded CI runner).
	r := daemon.TopReply{Machine: "m00", TakenAt: topEpoch.Add(time.Duration(n) * time.Second), LinkQueues: map[string]int{"ctrl": 0, "msg": 3, "rpc": 1},
		RouterTotal: int64(1000 * n), SpawnTotal: uint64(n), Sessions: 40, LatencyP50ms: 0.4, LatencyP99ms: 6.4}
	for i := 0; i < 20; i++ {
		r.Members = append(r.Members, daemon.TopMember{Name: fmt.Sprintf("m%02d", i), Self: i == 0, Up: i != 7, RTTms: 0.3 + float64(i)/10, Queued: i % 3})
		r.SpoolDests = append(r.SpoolDests, daemon.TopDest{Dest: fmt.Sprintf("m%02d/abcd%04d", i, i), Depth: 20 - i, OldestMS: int64(i * 100)})
		r.Talkers = append(r.Talkers, daemon.Talker{Entity: fmt.Sprintf("m%02d/abcd%04d", i, i), Messages: uint64(100 - i)})
	}
	r.SpoolDests, r.Talkers = r.SpoolDests[:10], r.Talkers[:8]
	return r
}

// PRD-18 acceptance: `rsap top` renders against a 20-node simulated mesh at 1 Hz without
// exceeding 1% CPU. The real binary runs for six frames against a fake daemon that answers with a
// 20-machine frame; its own CPU time (user + system, start-up included) is measured.
func TestTopTwentyNodesUnderOnePercentCPU(t *testing.T) {
	frame := 0
	fakeAdmin(t, func(op string) any {
		frame++
		if op != "top" {
			return map[string]string{"error": "unknown op"}
		}
		return simTop(frame)
	})
	const frames = 6
	cmd := exec.Command(rsapBin, "top", "--interval", "1s", "-n", fmt.Sprint(frames))
	cmd.Env = append(os.Environ(), "RSAP_HOME="+os.Getenv("RSAP_HOME"), "RSAP_MACHINE=m00")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	wall0 := time.Now()
	if err := cmd.Run(); err != nil {
		t.Fatalf("rsap top: %v %s", err, errb.String())
	}
	wall := time.Since(wall0)
	cpu := cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	pct := 100 * cpu.Seconds() / wall.Seconds()
	t.Logf("rsap top, 20 machines, %d frames at 1 Hz: CPU %v over %v wall = %.3f%%", frames, cpu, wall.Round(time.Millisecond), pct)
	text := out.String()
	for _, want := range []string{"m19", "m07", "down", "TOP TALKERS", "SPOOL DESTINATION", "messages 1000.0/s", "link queues: ctrl 0  msg 3  rpc 1"} {
		if !strings.Contains(text, want) {
			t.Errorf("frame lacks %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "rsap top") != frames {
		t.Errorf("want %d frames, got %d", frames, strings.Count(text, "rsap top"))
	}
	if wall < time.Duration(frames-1)*time.Second {
		t.Errorf("refreshed faster than 1 Hz: %v for %d frames", wall, frames)
	}
	if pct > 1 {
		t.Fatalf("rsap top used %.3f%% CPU, budget 1%%", pct)
	}
}

func TestTraceTimeline(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	evs := []obs.Event{
		{TS: t0, MonoNS: 1000, Machine: "alpha", Name: obs.SpanIngress, TraceID: "T", MsgID: "M", Entity: "beta/x1", Bytes: 120},
		{TS: t0.Add(2 * time.Millisecond), MonoNS: 2001000, Machine: "alpha", Name: obs.SpanSpooled, TraceID: "T", MsgID: "M"},
		{TS: t0.Add(3 * time.Millisecond), MonoNS: 5000, Machine: "beta", Name: obs.SpanOwnerRecv, TraceID: "T", MsgID: "M", Peer: "alpha"},
	}
	fakeAdmin(t, func(op string) any { return daemon.TraceReply{Events: evs, Missing: []string{"acked"}} })
	var out, errb bytes.Buffer
	if code := Run([]string{"trace", "M"}, nil, &out, &errb); code != ExitOK {
		t.Fatalf("rsap trace: %d %s", code, errb.String())
	}
	text := out.String()
	for _, want := range []string{"trace T  msg M", "alpha", "ingress", "2.00ms", "owner_recv", "to beta/x1 120B", "total 3.00ms across 2 machine(s)", "missing events: acked"} {
		if !strings.Contains(text, want) {
			t.Errorf("timeline lacks %q:\n%s", want, text)
		}
	}
	out.Reset()
	if code := Run([]string{"trace", "M", "--json"}, nil, &out, &errb); code != ExitOK || !json.Valid(out.Bytes()) {
		t.Fatalf("--json: %d %q", code, out.String())
	}
}

func TestTraceNotFound(t *testing.T) {
	fakeAdmin(t, func(op string) any { return daemon.TraceReply{} })
	var out, errb bytes.Buffer
	if code := Run([]string{"trace", "nope"}, nil, &out, &errb); code != ExitNotFound || !strings.Contains(out.String(), "no events for nope") {
		t.Fatalf("%d %q", code, out.String())
	}
}

func TestLogLevelCommand(t *testing.T) {
	var got string
	fakeAdmin(t, func(op string) any { got = op; return map[string]string{"level": "warn"} })
	var out, errb bytes.Buffer
	if code := Run([]string{"log-level", "loud"}, nil, &out, &errb); code != ExitUsage {
		t.Fatalf("bad level: %d", code)
	}
	if code := Run([]string{"log-level", "warn"}, nil, &out, &errb); code != ExitOK || strings.TrimSpace(out.String()) != "warn" || got != "log-level" {
		t.Fatalf("log-level warn: %d %q %q", code, out.String(), got)
	}
}

func TestStatusPrintsHealthAndAlerts(t *testing.T) {
	fakeAdmin(t, func(op string) any {
		return daemon.Status{Running: true, Machine: "m00", LogLevel: "info",
			Health: &daemon.Health{OK: false, Components: map[string]daemon.Component{"spool": {State: "unwritable", Detail: "read-only file system"}, "hook": {OK: true, State: "ok"}}},
			Alerts: []daemon.Alert{{Code: "cert_expiring", Severity: "warning", Message: "the mesh certificate expires in 72h"}}}
	})
	var out, errb bytes.Buffer
	Run([]string{"status"}, nil, &out, &errb)
	for _, want := range []string{"health   FAILING (hook=ok spool=unwritable)", "spool: read-only file system", "ALERT    [warning] cert_expiring: the mesh certificate expires in 72h"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, out.String())
		}
	}
}

func TestDebugPprofWritesFile(t *testing.T) {
	fakeAdmin(t, func(op string) any { return daemon.PprofReply{Data: []byte{0x1f, 0x8b, 1, 2}} })
	dst := filepath.Join(os.Getenv("RSAP_HOME"), "heap.pprof")
	var out, errb bytes.Buffer
	if code := Run([]string{"debug", "pprof", "heap", "-o", dst}, nil, &out, &errb); code != ExitOK {
		t.Fatalf("%d %s", code, errb.String())
	}
	if b, err := os.ReadFile(dst); err != nil || len(b) != 4 {
		t.Fatalf("profile file: %v %d", err, len(b))
	}
}

// `rsap serve` logs JSON to the rotated file by default and text to stderr with --foreground,
// with the level and payload switch from config.json.
func TestSetupLogging(t *testing.T) {
	home := t.TempDir()
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"log_level":"debug","log_payloads":true}`), 0o600)
	cfg := daemon.Config{Machine: "m1", Home: home}
	var stderr bytes.Buffer
	closer, err := setupLogging(&cfg, false, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Logger.Debug("dbg", "text", "VISIBLE-BECAUSE-PAYLOADS")
	closer()
	b, _ := os.ReadFile(filepath.Join(home, "log", "rsapd.log"))
	if !strings.Contains(string(b), `"msg":"log_payloads is ON`) || !strings.Contains(string(b), `"msg":"dbg"`) ||
		!strings.Contains(string(b), "VISIBLE-BECAUSE-PAYLOADS") || !strings.Contains(stderr.String(), "WARNING: log.payloads") {
		t.Fatalf("log file:\n%s\nstderr: %s", b, stderr.String())
	}
	if cfg.LogFile == "" || cfg.LogControl == nil || cfg.Obs == nil {
		t.Fatal("config not filled in")
	}

	os.Remove(filepath.Join(home, "config.json"))
	cfg = daemon.Config{Machine: "m1", Home: home}
	stderr.Reset()
	closer, _ = setupLogging(&cfg, true, &stderr)
	cfg.Logger.Info("hello", "prompt", "HIDDEN")
	cfg.Logger.Debug("not at info")
	closer()
	if !strings.Contains(stderr.String(), "msg=hello") || strings.Contains(stderr.String(), "HIDDEN") || strings.Contains(stderr.String(), "not at info") {
		t.Fatalf("foreground: %s", stderr.String())
	}
}
