//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func selfCmd(p *os.Process) *exec.Cmd { return &exec.Cmd{Process: p} }

// freePorts is the first of n free ports in a row.
func freePorts(t *testing.T, n int) int {
	t.Helper()
next:
	for base := 21000 + os.Getpid()%8000; base < 60000; base += n {
		for i := range n {
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", base+i))
			if err != nil {
				continue next
			}
			ln.Close()
		}
		return base
	}
	t.Fatal("no free ports")
	return 0
}

// TestRun is a small load test from end to end: three real daemons over the shaped network, sessions on all of them,
// and every scenario but idle (25 s of waiting).
func TestRun(t *testing.T) {
	d := shortDir(t)
	out := filepath.Join(d, "out")
	t.Setenv(asProgram, "1")
	base := freePorts(t, 6)
	err := runOrchestrator([]string{"-machines", "3", "-sessions", "3", "-per-host", "2", "-work", filepath.Join(d, "w"), "-out", out,
		"-base-port", strconv.Itoa(base), "-rtt", "4ms", "-jitter", "1ms", "-conns", "4",
		"-scenarios", "startup, latency,fanin,chatter,spawn,churn,partition,soak,dance,", "-seconds", "2", "-latency-rate", "30", "-fanin-rate", "30",
		"-rate", "80", "-spawn-rate", "3", "-churn", "30", "-split", "1", "-soak-hours", "0.0015", "-soak-rate", "30", "-soak-every", "200ms"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(out, "results.json"))
	if err != nil {
		t.Fatal(err)
	}
	var res map[string]json.RawMessage
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatal(err)
	}
	for k, v := range res {
		if strings.HasSuffix(k, ".error") != (k == "dance.error") {
			t.Errorf("%s: %s", k, v)
		}
	}
	if !strings.Contains(string(res["dance.error"]), "unknown scenario") {
		t.Errorf("an unknown scenario: %s", res["dance.error"])
	}
	if s := string(res["setup.sessions_total"]); s != "9" {
		t.Errorf("sessions: %s", s)
	}

	arrived := func(name string, l loadResult, want int64) {
		if l.Sent < want || l.SendErrors != 0 || l.Received < l.Sent || l.Delivered < 1 {
			t.Errorf("%s: %+v, want at least %d messages and all of them delivered", name, l, want)
		}
		if l.ShapeOneWay != 2 || l.P50ms <= 0 || l.P99ms < l.P50ms || l.MaxMs < l.P99ms {
			t.Errorf("%s: latencies %+v", name, l)
		}
	}
	for name, want := range map[string]int64{"latency": 50, "fanin": 50, "chatter": 150} {
		var l loadResult
		if !get(res, name, &l) {
			t.Errorf("no result of %s", name)
			continue
		}
		arrived(name, l, want)
		// latency and chatter only send to other machines: no message is faster than the network, less its jitter
		if name != "fanin" && l.P50ms < 1 {
			t.Errorf("%s: a median of %.2f ms over a network of 2 ms one way", name, l.P50ms)
		}
	}
	var st struct {
		S      []float64 `json:"start_to_ready_seconds"`
		Phases []string  `json:"phases"`
	}
	if !get(res, "startup", &st) || len(st.S) != 3 || st.S[0] <= 0 || !strings.Contains(strings.Join(st.Phases, ""), "daemon ready") {
		t.Errorf("startup: %s", res["startup"])
	}
	var sp struct {
		OK, Failed int
		P50        float64 `json:"p50_ms"`
	}
	if !get(res, "spawn", &sp) || sp.OK != 6 || sp.Failed != 0 || sp.P50 <= 0 {
		t.Errorf("spawn: %s, want 6 sessions started", res["spawn"])
	}
	var ch struct {
		Load loadResult `json:"load"`
		Conv []float64  `json:"rejoin_convergence_seconds"`
	}
	if !get(res, "churn", &ch) || len(ch.Conv) == 0 {
		t.Errorf("churn: %s, want a machine that left and came back", res["churn"])
	}
	arrived("churn", ch.Load, 30)
	var pa struct {
		Load loadResult `json:"load"`
		Heal float64    `json:"heal_convergence_seconds"`
	}
	if !get(res, "partition", &pa) || pa.Heal < 0 {
		t.Errorf("partition: %s, want a mesh that healed", res["partition"])
	}
	arrived("partition", pa.Load, 400)
	if pa.Load.Footprint.MaxRSSMiB <= 0 {
		t.Errorf("partition: no footprint of the daemons: %+v", pa.Load.Footprint)
	}
	var so struct {
		Samples  int   `json:"samples"`
		Received int64 `json:"received"`
		Gor      int   `json:"goroutines_early_max"`
	}
	if !get(res, "soak", &so) || so.Samples < 20 || so.Received == 0 || so.Gor == 0 {
		t.Errorf("soak: %s", res["soak"])
	}

	// the run left profiles and no process
	for _, p := range []string{"cpu", "heap", "mutex", "block", "goroutine"} {
		if fi, err := os.Stat(filepath.Join(out, "profiles", "m00."+p+".pprof")); err != nil || fi.Size() == 0 {
			t.Errorf("the %s profile of m00: %v", p, err)
		}
	}
	for port := base; port < base+6; port++ {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			c.Close()
			t.Errorf("something still listens on port %d", port)
		}
	}
	rep := stdoutOf(t, func() { err = runReport([]string{filepath.Join(out, "results.json")}) })
	if err != nil || !strings.Contains(rep, "| S8 | Membership convergence after join or failure") {
		t.Errorf("the report of the run: %v\n%s", err, rep)
	}
}

// TestDaemonProfiles checks the profile segments of the idle scenario: each SIGUSR1 starts a new one.
func TestDaemonProfiles(t *testing.T) {
	d := shortDir(t)
	t.Setenv(asProgram, "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	o := &orch{cfg: runConfig{Machines: 1, Sessions: 0, PerHost: 1, Work: filepath.Join(d, "w"), Out: filepath.Join(d, "out"), BasePort: freePorts(t, 2)}, self: exe, results: map[string]any{}}
	defer o.stopAll()
	if err := o.setup(); err != nil {
		t.Fatal(err)
	}
	prof := func(name string) func() bool {
		return func() bool {
			_, err := os.Stat(filepath.Join(o.cfg.Out, "profiles", "m00.cpu"+name+".pprof"))
			return err == nil
		}
	}
	until(t, "the first profile", prof(""))
	if prof(".idle")() {
		t.Error("the idle profile exists before the idle window")
	}
	// the daemon may still be about to ask for the signal, which would end it: its debug socket opens just before
	until(t, "the debug socket", func() bool { d, err := debugOf(o.ms[0]); return err == nil && d.Goroutines > 0 && d.HeapInuse > 0 })
	until(t, "a handler for SIGUSR1", func() bool { return catches(t, o.ms[0].daemon.Process.Pid, syscall.SIGUSR1) })
	o.signalDaemons(syscall.SIGUSR1)
	until(t, "the idle profile", prof(".idle"))
	o.signalDaemons(syscall.SIGUSR1)
	until(t, "the profile after idle", prof(".after-idle"))

	// a second daemon with the same home cannot start, and its error is passed on
	m := *o.ms[0]
	m.admin = filepath.Join(d, "nosuch.sock")
	if _, err := o.startDaemon(&m); err == nil || !strings.Contains(err.Error(), "daemon m00 exited") {
		t.Errorf("a second daemon: %v", err)
	}
	// so does a mesh that exists already
	if out, err := o.rsap(o.ms[0], "mesh", "init", "--name", "m00"); err == nil {
		t.Errorf("a second mesh init: %s", out)
	}
}

// catches reports whether the process has a handler for sig.
func catches(t *testing.T, pid int, sig syscall.Signal) bool {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(b), "SigCgt:")
	mask, err := strconv.ParseUint(strings.Fields(rest)[0], 16, 64)
	return err == nil && mask&(1<<(uint(sig)-1)) != 0
}

func TestSetupTrouble(t *testing.T) {
	d := shortDir(t)
	file := filepath.Join(d, "file")
	os.WriteFile(file, nil, 0o600)
	if err := runOrchestrator([]string{"-work", filepath.Join(file, "w"), "-out", filepath.Join(d, "out")}); err == nil {
		t.Error("a work directory that cannot be made is no error")
	}
	// a founder that cannot be made: /bin/false in place of the program
	o := &orch{cfg: runConfig{Machines: 1, PerHost: 1, Work: filepath.Join(d, "w"), Out: d}, self: "/bin/false", results: map[string]any{}}
	if err := o.setup(); err == nil || !strings.Contains(err.Error(), "mesh init") {
		t.Errorf("setup with a program that fails: %v", err)
	}
	if _, err := o.token(); err == nil || !strings.Contains(err.Error(), "mesh token") {
		t.Errorf("a token from a program that fails: %v", err)
	}
	if _, err := o.startDaemon(o.ms[0]); err == nil || !strings.Contains(err.Error(), "exited") {
		t.Errorf("a daemon that exits at once: %v", err)
	}
	o.claude = filepath.Join(d, "nosuch")
	if err := o.startHost(o.ms[0]); err == nil {
		t.Error("a session host that is not there started")
	}
	if err := o.spawnStorm(); err == nil || !strings.Contains(err.Error(), "stub --bg") {
		t.Errorf("a spawn storm without the stub: %v", err)
	}
}
