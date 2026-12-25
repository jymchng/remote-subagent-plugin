package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type runConfig struct {
	Machines  int
	Sessions  int
	Scenarios string
	Seconds   float64
	Rate      float64 // chatter: messages/s across the mesh
	FaninRate float64
	LatRate   float64
	SpawnRate float64
	Conns     int
	PerHost   int
	Work      string
	Out       string
	BasePort  int
	Shape     Shape
	ChurnPer  int     // machines that leave and rejoin per minute
	SplitFor  float64 // partition length, seconds
	SoakHours float64
	SoakRate  float64
	SoakEvery time.Duration
	IdleFor   time.Duration // idle: length of the sample
	Settle    time.Duration // idle: wait before it
	Quiet     bool          // daemons write no profiles and do not poll the shape file: both wake them
	Trace     bool          // idle: the first daemon also records an execution trace of the sample
}

type machine struct {
	idx                              int
	name, dir, home, rsapHome, cHome string
	listen                           string
	admin, ctl                       string   // ctl: the first session host's (the stub's spawns go there)
	ctls                             []string // every session host's control socket
	hosts                            []*exec.Cmd
	daemon                           *exec.Cmd
	daemonExit                       chan error
}

type orch struct {
	cfg      runConfig
	self     string // this binary
	claude   string // the same binary, named claude
	ms       []*machine
	shapeF   string
	results  map[string]any
	resultMu sync.Mutex
	tokMu    sync.Mutex
}

func runOrchestrator(args []string) error {
	var c runConfig
	fs := newFlags("run")
	fs.IntVar(&c.Machines, "machines", 3, "daemons (machines) in the mesh")
	fs.IntVar(&c.Sessions, "sessions", 20, "sessions per machine")
	fs.StringVar(&c.Scenarios, "scenarios", "idle,startup,latency,fanin,chatter,spawn,churn,partition", "comma-separated scenarios")
	fs.Float64Var(&c.Seconds, "seconds", 20, "load duration per scenario")
	fs.Float64Var(&c.Rate, "rate", 1000, "chatter: messages/s across the mesh")
	fs.Float64Var(&c.FaninRate, "fanin-rate", 500, "fanin: messages/s into the one receiver")
	fs.Float64Var(&c.LatRate, "latency-rate", 20, "latency: messages/s across the mesh (light load, for S3)")
	fs.Float64Var(&c.SpawnRate, "spawn-rate", 20, "spawn: spawns/s across the mesh")
	fs.IntVar(&c.Conns, "conns", 64, "concurrent writers per machine")
	fs.IntVar(&c.PerHost, "per-host", 100, "sessions per session-host process (Linux reads /proc/<tid>/stat in time linear in the process's thread count, so one process per 100 sessions keeps discovery's cost that of real sessions)")
	fs.StringVar(&c.Work, "work", "", "work directory (wiped); default $TMPDIR/rsap-loadtest")
	fs.StringVar(&c.Out, "out", "loadtest-out", "results directory")
	fs.IntVar(&c.BasePort, "base-port", 31000, "first mesh port (two per machine)")
	fs.DurationVar(&c.Shape.RTT, "rtt", 0, "shaped round-trip time between machines")
	fs.DurationVar(&c.Shape.Jitter, "jitter", 0, "shaped jitter (each direction)")
	fs.Float64Var(&c.Shape.Loss, "loss", 0, "shaped loss, 0..1 (a lost chunk is retransmitted one RTO later)")
	fs.Int64Var(&c.Shape.Bandwidth, "bandwidth", 0, "shaped bandwidth per link and direction, bytes/s (0 = unlimited)")
	fs.IntVar(&c.ChurnPer, "churn", 5, "churn: machines that leave and rejoin per minute")
	fs.Float64Var(&c.SplitFor, "split", 30, "partition: seconds the mesh stays split")
	fs.Float64Var(&c.SoakHours, "soak-hours", 24, "soak: hours of load")
	fs.Float64Var(&c.SoakRate, "soak-rate", 10000, "soak: offered messages/s across the mesh (10% of S6)")
	fs.DurationVar(&c.SoakEvery, "soak-every", time.Minute, "soak: sampling interval")
	fs.DurationVar(&c.IdleFor, "idle-for", 20*time.Second, "idle: how long the daemons are measured (at least a minute covers every periodic job)")
	fs.DurationVar(&c.Settle, "idle-settle", 5*time.Second, "idle: how long to wait before that")
	profiles := fs.Bool("profiles", true, "write profiles, and poll the shape file; both wake the daemons, so turn this off to count wake-ups (a partition then has no effect)")
	fs.BoolVar(&c.Trace, "trace", false, "idle: write an execution trace of each daemon's sample to <out>/profiles (go tool trace)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c.Quiet = !*profiles
	if c.Work == "" {
		c.Work = filepath.Join(os.TempDir(), "rsap-loadtest")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	o := &orch{cfg: c, self: self, results: map[string]any{}}
	defer o.stopAll()
	if err := o.setup(); err != nil {
		return err
	}
	o.result("host", hostInfo())
	o.result("config", c)
	for _, sc := range strings.Split(c.Scenarios, ",") {
		sc = strings.TrimSpace(sc)
		if sc == "" {
			continue
		}
		fmt.Fprintf(os.Stderr, "== scenario %s\n", sc)
		var err error
		switch sc {
		case "idle":
			err = o.idle()
		case "startup":
			err = o.startup()
		case "fanin":
			err = o.fanin()
		case "chatter":
			err = o.chatter()
		case "latency":
			err = o.latency()
		case "spawn":
			err = o.spawnStorm()
		case "churn":
			err = o.churn()
		case "partition":
			err = o.partition()
		case "soak":
			err = o.soak()
		default:
			err = fmt.Errorf("unknown scenario %q", sc)
		}
		if err != nil {
			o.result(sc+".error", err.Error())
			fmt.Fprintf(os.Stderr, "   %s: %v\n", sc, err)
		}
		o.save()
	}
	o.stopAll()
	o.save()
	return nil
}

func hostInfo() map[string]any {
	m := map[string]any{"cpus": runtime.NumCPU(), "goos": runtime.GOOS, "goarch": runtime.GOARCH}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		m["loadavg_at_start"] = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		m["meminfo"] = strings.SplitN(string(b), "\n", 2)[0]
	}
	return m
}

func (o *orch) result(k string, v any) {
	o.resultMu.Lock()
	o.results[k] = v
	o.resultMu.Unlock()
	if s, ok := v.(string); ok {
		fmt.Fprintf(os.Stderr, "   %s: %s\n", k, s)
	} else if b, err := json.Marshal(v); err == nil && len(b) < 400 {
		fmt.Fprintf(os.Stderr, "   %s: %s\n", k, b)
	}
}

func (o *orch) save() {
	o.resultMu.Lock()
	b, _ := json.MarshalIndent(o.results, "", "  ")
	o.resultMu.Unlock()
	_ = os.MkdirAll(o.cfg.Out, 0o755)
	_ = os.WriteFile(filepath.Join(o.cfg.Out, "results.json"), b, 0o644)
}

// --- setup ---------------------------------------------------------------------------------

func (o *orch) env(m *machine, extra ...string) []string {
	env := []string{}
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "HOME=") || strings.HasPrefix(e, "RSAP_") || strings.HasPrefix(e, "LOADTEST_") {
			continue
		}
		env = append(env, e)
	}
	env = append(env, "HOME="+m.home, "RSAP_HOME="+m.rsapHome, "RSAP_MACHINE="+m.name,
		"RSAP_CLAUDE="+o.claude, "RSAP_CLAUDE_HOME="+m.cHome, "RSAP_HOOK_ADDR=127.0.0.1:0", "LOADTEST_CTL="+m.ctl)
	return append(env, extra...)
}

func (o *orch) rsap(m *machine, args ...string) (string, error) {
	cmd := exec.Command(o.self, append([]string{"rsap"}, args...)...)
	cmd.Env = o.env(m)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (o *orch) setup() error {
	c := o.cfg
	_ = os.RemoveAll(c.Work)
	if err := os.MkdirAll(filepath.Join(c.Work, "bin"), 0o755); err != nil {
		return err
	}
	o.claude = filepath.Join(c.Work, "bin", "claude")
	if err := copyFile(o.self, o.claude); err != nil {
		return err
	}
	o.shapeF = filepath.Join(c.Work, "shape.json")
	sh := c.Shape
	sh.Addrs, sh.Group = map[string]string{}, map[string]int{}
	for i := 0; i < c.Machines; i++ {
		m := &machine{idx: i, name: fmt.Sprintf("m%02d", i)}
		m.dir = filepath.Join(c.Work, m.name)
		m.home = m.dir
		m.rsapHome = filepath.Join(m.dir, ".rsap")
		m.cHome = filepath.Join(m.dir, ".claude")
		m.listen = fmt.Sprintf("127.0.0.1:%d", c.BasePort+2*i)
		m.admin = filepath.Join(m.rsapHome, "rsapd.sock")
		for j := 0; j*c.PerHost < c.Sessions || j == 0; j++ {
			m.ctls = append(m.ctls, filepath.Join(m.dir, fmt.Sprintf("ctl%d.sock", j)))
		}
		m.ctl = m.ctls[0]
		for _, d := range []string{m.rsapHome, filepath.Join(m.cHome, "sessions")} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				return err
			}
		}
		sh.Addrs[m.listen] = m.name
		sh.Group[m.name] = i % 2
		o.ms = append(o.ms, m)
	}
	if err := o.writeShape(sh); err != nil {
		return err
	}
	t0 := time.Now()
	f := o.ms[0]
	if out, err := o.rsap(f, "mesh", "init", "--name", f.name, "--listen", f.listen); err != nil {
		return fmt.Errorf("mesh init: %v\n%s", err, out)
	}
	if _, err := o.startDaemon(f); err != nil {
		return err
	}
	// Join the others, a few at a time (each join is a TLS round trip to the founder).
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for _, m := range o.ms[1:] {
		wg.Add(1)
		go func(m *machine) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			err := o.join(m)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		}(m)
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	o.result("setup.mesh_seconds", time.Since(t0).Seconds())
	if err := o.waitMesh(120 * time.Second); err != nil {
		return err
	}
	o.result("setup.links_seconds", time.Since(t0).Seconds())
	// Session hosts.
	t1 := time.Now()
	errs := make(chan error, len(o.ms))
	for _, m := range o.ms {
		go func(m *machine) { errs <- o.startHost(m) }(m)
	}
	for range o.ms {
		if err := <-errs; err != nil {
			return err
		}
	}
	o.result("setup.hosts_seconds", time.Since(t1).Seconds())
	want := o.cfg.Machines * o.cfg.Sessions
	if err := o.waitEntities(want, 300*time.Second); err != nil {
		return err
	}
	o.result("setup.sessions_converged_seconds", time.Since(t1).Seconds())
	o.result("setup.sessions_total", want)
	return nil
}

func (o *orch) writeShape(sh Shape) error {
	b, _ := json.Marshal(sh)
	tmp := o.shapeF + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, o.shapeF)
}

func (o *orch) readShape() Shape {
	var sh Shape
	b, _ := os.ReadFile(o.shapeF)
	_ = json.Unmarshal(b, &sh)
	return sh
}

func (o *orch) join(m *machine) error {
	var last error
	for attempt := 0; attempt < 5; attempt++ { // a founder busy with dozens of joins may drop one
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
		tok, err := o.token()
		if err != nil {
			last = err
			continue
		}
		out, err := o.rsap(m, "mesh", "join", tok, "--name", m.name, "--listen", m.listen)
		if err != nil {
			last = fmt.Errorf("mesh join %s: %v\n%s", m.name, err, out)
			continue
		}
		_, err = o.startDaemon(m)
		return err
	}
	return last
}

// token issues one join token from the founder; `rsap mesh token` rewrites the founder's token
// store, so one at a time.
func (o *orch) token() (string, error) {
	f := o.ms[0]
	o.tokMu.Lock()
	defer o.tokMu.Unlock()
	out, err := o.rsap(f, "mesh", "token", "--host", f.listen)
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "rsap1.") {
			return strings.TrimSpace(l), nil
		}
	}
	return "", fmt.Errorf("mesh token: %v\n%s", err, out)
}

// startDaemon starts the machine's daemon and returns how long it took to be ready (its admin
// socket accepts a connection: `rsap up`'s definition, the admin socket opens last).
func (o *orch) startDaemon(m *machine) (time.Duration, error) {
	logf, err := os.OpenFile(filepath.Join(m.dir, "daemon.out"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, err
	}
	cmd := exec.Command(o.self, "daemon", "-machine", m.name, "-home", m.rsapHome, "-claude-home", m.cHome,
		"-claude", o.claude, "-shape", o.shapeF)
	switch dir := filepath.Join(o.cfg.Out, "profiles"); {
	case o.cfg.Trace:
		cmd.Args = append(cmd.Args, "-trace", dir)
	case !o.cfg.Quiet:
		cmd.Args = append(cmd.Args, "-profiles", dir)
	}
	cmd.Env = o.env(m)
	cmd.Stdout, cmd.Stderr = logf, logf
	t0 := time.Now()
	if err := cmd.Start(); err != nil {
		logf.Close()
		return 0, err
	}
	m.daemon = cmd
	m.daemonExit = make(chan error, 1)
	go func() { m.daemonExit <- cmd.Wait(); logf.Close() }()
	for time.Since(t0) < 60*time.Second {
		if c, err := net.DialTimeout("unix", m.admin, time.Second); err == nil {
			c.Close()
			return time.Since(t0), nil
		}
		select {
		case err := <-m.daemonExit:
			b, _ := os.ReadFile(filepath.Join(m.dir, "daemon.out"))
			return 0, fmt.Errorf("daemon %s exited: %v\n%s", m.name, err, b)
		case <-time.After(2 * time.Millisecond):
		}
	}
	return 0, fmt.Errorf("daemon %s not ready after 60 s", m.name)
}

func (o *orch) stopDaemon(m *machine) {
	if m.daemon == nil || m.daemon.Process == nil {
		return
	}
	_ = m.daemon.Process.Signal(syscall.SIGTERM)
	select {
	case <-m.daemonExit:
	case <-time.After(20 * time.Second):
		_ = m.daemon.Process.Kill()
		<-m.daemonExit
	}
	m.daemon = nil
}

func (o *orch) startHost(m *machine) error {
	for j, path := range m.ctls {
		n := o.cfg.Sessions - j*o.cfg.PerHost
		if n > o.cfg.PerHost {
			n = o.cfg.PerHost
		}
		logf, err := os.Create(filepath.Join(m.dir, fmt.Sprintf("host%d.out", j)))
		if err != nil {
			return err
		}
		cmd := exec.Command(o.claude, "loadtest-host", "-machine", m.name, "-index", strconv.Itoa(m.idx),
			"-first", strconv.Itoa(j*o.cfg.PerHost), "-sessions", strconv.Itoa(n), "-claude-home", m.cHome,
			"-sock-dir", filepath.Join(m.dir, "s"), "-ctl", path, "-admin", m.admin)
		cmd.Env = o.env(m)
		cmd.Stdout, cmd.Stderr = logf, logf
		if err := cmd.Start(); err != nil {
			return err
		}
		m.hosts = append(m.hosts, cmd)
	}
	for t0 := time.Now(); time.Since(t0) < 15*time.Minute; time.Sleep(200 * time.Millisecond) {
		if r, err := ctl(m, ctlReq{Op: "stats"}); err == nil && r.Sessions >= o.cfg.Sessions {
			return nil
		}
	}
	return fmt.Errorf("session hosts of %s did not start their %d sessions (see %s/host*.out)", m.name, o.cfg.Sessions, m.dir)
}

func (o *orch) stopAll() {
	for _, m := range o.ms {
		o.stopDaemon(m)
		for _, h := range m.hosts {
			if h.Process != nil {
				_ = h.Process.Kill()
				_, _ = h.Process.Wait()
			}
		}
		m.hosts = nil
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// --- observation ---------------------------------------------------------------------------

type meshReply struct {
	Machines []struct {
		Name string `json:"name"`
		Self bool   `json:"self"`
		Up   bool   `json:"up"`
		Left bool   `json:"left"`
	} `json:"machines"`
}

// allUp reports whether every running machine sees every other running machine as up.
func (o *orch) allUp() bool {
	running := map[string]bool{}
	for _, m := range o.ms {
		if m.daemon != nil {
			running[m.name] = true
		}
	}
	for _, m := range o.ms {
		if m.daemon == nil {
			continue
		}
		var r meshReply
		if adminCall(m.admin, map[string]string{"op": "mesh"}, &r) != nil {
			return false
		}
		up := map[string]bool{}
		for _, x := range r.Machines {
			if x.Up || x.Self {
				up[x.Name] = true
			}
		}
		for n := range running {
			if n != m.name && !up[n] {
				return false
			}
		}
	}
	return true
}

func (o *orch) waitMesh(limit time.Duration) error {
	t0 := time.Now()
	for time.Since(t0) < limit {
		if o.allUp() {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("mesh not fully linked after %v", limit)
}

func (o *orch) waitEntities(want int, limit time.Duration) error {
	t0 := time.Now()
	for time.Since(t0) < limit {
		ok := true
		for _, m := range o.ms {
			var l listed
			if adminCall(m.admin, map[string]string{"op": "ls"}, &l) != nil || len(l.Entities) < want {
				ok = false
				break
			}
		}
		if ok {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("registries did not reach %d sessions in %v", want, limit)
}

// ctl sends r to every session host of m and adds up the answers: a load's rate and writers
// are split between the hosts.
func ctl(m *machine, r ctlReq) (ctlResp, error) {
	n := len(m.ctls)
	if r.Op == "load" {
		r.Rate /= float64(n)
		if r.Conns = r.Conns / n; r.Conns < 4 {
			r.Conns = 4
		}
	}
	out := make([]ctlResp, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, p := range m.ctls {
		wg.Add(1)
		go func(i int, p string) {
			defer wg.Done()
			out[i], errs[i] = ctlOne(p, r)
		}(i, p)
	}
	wg.Wait()
	var sum ctlResp
	for i := range out {
		if errs[i] != nil {
			return sum, errs[i]
		}
		sum.Sent += out[i].Sent
		sum.SendErr += out[i].SendErr
		sum.Recv += out[i].Recv
		sum.Bad += out[i].Bad
		sum.Sessions += out[i].Sessions
		sum.Lat.merge(out[i].Lat)
		if i == 0 {
			sum.Targets, sum.At = out[i].Targets, out[i].At
		}
	}
	return sum, nil
}

func ctlOne(path string, r ctlReq) (ctlResp, error) {
	c, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		return ctlResp{}, err
	}
	defer c.Close()
	b, _ := json.Marshal(r)
	if _, err := c.Write(append(b, '\n')); err != nil {
		return ctlResp{}, err
	}
	line, err := bufio.NewReaderSize(c, 1<<20).ReadBytes('\n')
	if err != nil {
		return ctlResp{}, err
	}
	var resp ctlResp
	if err := json.Unmarshal(line, &resp); err != nil {
		return resp, err
	}
	if resp.Error != "" {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

// procStat is a process's CPU time (user+system) and RSS from /proc.
func procStat(pid int) (cpu time.Duration, rss int64, threads int) {
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		s := string(b)
		f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
		if len(f) > 17 {
			ut, _ := strconv.ParseInt(f[11], 10, 64)
			st, _ := strconv.ParseInt(f[12], 10, 64)
			cpu = time.Duration(ut+st) * time.Second / 100 // USER_HZ
			threads, _ = strconv.Atoi(f[17])
		}
	}
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "VmRSS:") {
				f := strings.Fields(l)
				kb, _ := strconv.ParseInt(f[1], 10, 64)
				rss = kb << 10
			}
		}
	}
	return
}

type footprint struct {
	MaxRSSMiB  float64 `json:"max_rss_mib"`
	MeanRSSMiB float64 `json:"mean_rss_mib"`
	MaxCPUPct  float64 `json:"max_cpu_percent"`
	MeanCPUPct float64 `json:"mean_cpu_percent"`
	// Switches are voluntary context switches: a thread of the daemon went to sleep and was woken again. The count is
	// the kernel's, over all threads.
	MaxSwitches  float64 `json:"max_switches_per_s"`
	MeanSwitches float64 `json:"mean_switches_per_s"`
}

// switches adds up the voluntary context switches of a process's threads.
func switches(pid int) (n int64) {
	fs, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/status", pid))
	for _, f := range fs {
		b, _ := os.ReadFile(f)
		if _, v, ok := strings.Cut(string(b), "\nvoluntary_ctxt_switches:"); ok {
			v, _, _ = strings.Cut(v, "\n")
			i, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			n += i
		}
	}
	return n
}

// sampleDaemons measures every running daemon's RSS and CPU over d.
func (o *orch) sampleDaemons(d time.Duration) footprint {
	type st struct {
		cpu time.Duration
		pid int
		sw  int64
	}
	var before []st
	for _, m := range o.ms {
		if m.daemon != nil {
			c, _, _ := procStat(m.daemon.Process.Pid)
			before = append(before, st{c, m.daemon.Process.Pid, switches(m.daemon.Process.Pid)})
		}
	}
	time.Sleep(d)
	var fp footprint
	for _, b := range before {
		c, rss, _ := procStat(b.pid)
		pct := float64(c-b.cpu) / float64(d) * 100
		mib := float64(rss) / (1 << 20)
		sw := float64(switches(b.pid)-b.sw) / d.Seconds()
		fp.MeanSwitches += sw / float64(len(before))
		fp.MaxSwitches = max(fp.MaxSwitches, sw)
		fp.MeanRSSMiB += mib / float64(len(before))
		fp.MeanCPUPct += pct / float64(len(before))
		if mib > fp.MaxRSSMiB {
			fp.MaxRSSMiB = mib
		}
		if pct > fp.MaxCPUPct {
			fp.MaxCPUPct = pct
		}
	}
	return fp
}

// --- load helpers --------------------------------------------------------------------------

type loadResult struct {
	Offered     float64 `json:"offered_msgs_per_s"`
	Sent        int64   `json:"sent"`
	SendErrors  int64   `json:"send_errors"`
	Received    int64   `json:"received"`
	Delivered   float64 `json:"delivered_fraction"`
	Throughput  float64 `json:"received_msgs_per_s"`
	P50ms       float64 `json:"latency_p50_ms"`
	P99ms       float64 `json:"latency_p99_ms"`
	MaxMs       float64 `json:"latency_max_ms"`
	DrainSec    float64 `json:"drain_seconds"`
	ShapeOneWay float64 `json:"shaped_one_way_ms"`
	P99Overhead float64 `json:"p99_overhead_over_one_way_ms"`
	// CPUPerMsgUS is the CPU time of all daemons from the first send to the last delivery, per
	// message received, in microseconds. It depends far less on the host's load than a latency does.
	CPUPerMsgUS float64 `json:"daemon_cpu_per_msg_us"`
	Footprint   footprint
}

// daemonCPU is the CPU time all running daemons have used so far.
func (o *orch) daemonCPU() (sum time.Duration) {
	for _, m := range o.ms {
		if m.daemon != nil {
			c, _, _ := procStat(m.daemon.Process.Pid)
			sum += c
		}
	}
	return sum
}

func (o *orch) resetStats() {
	for _, m := range o.ms {
		_, _ = ctl(m, ctlReq{Op: "stats", Reset: true})
	}
}

func (o *orch) collect() (sent, sendErr, recv int64, h histSnap) {
	for _, m := range o.ms {
		r, err := ctl(m, ctlReq{Op: "stats"})
		if err != nil {
			continue
		}
		sent += r.Sent
		sendErr += r.SendErr
		recv += r.Recv
		h.merge(r.Lat)
	}
	return
}

func (o *orch) refreshTargets(remote bool) error {
	for _, m := range o.ms {
		if _, err := ctl(m, ctlReq{Op: "targets", Remote: remote}); err != nil {
			return fmt.Errorf("%s targets: %w", m.name, err)
		}
	}
	return nil
}

// drive runs load on the given hosts (rate split evenly), waits for delivery to finish (the
// spools drain), and returns the measured result. during runs alongside the load.
func (o *orch) drive(hosts []*machine, rate, seconds float64, target string, during func()) loadResult {
	o.resetStats()
	var wg sync.WaitGroup
	t0, cpu0 := time.Now(), o.daemonCPU()
	per := rate / float64(len(hosts))
	var fp footprint
	fpDone := make(chan struct{})
	go func() {
		defer close(fpDone)
		if seconds > 4 {
			time.Sleep(time.Duration(seconds*float64(time.Second)) / 4)
			fp = o.sampleDaemons(time.Duration(seconds*float64(time.Second)) / 2)
		}
	}()
	for _, m := range hosts {
		wg.Add(1)
		go func(m *machine) {
			defer wg.Done()
			_, _ = ctl(m, ctlReq{Op: "load", Rate: per, Seconds: seconds, Conns: o.cfg.Conns, Target: target})
		}(m)
	}
	if during != nil {
		during()
	}
	wg.Wait()
	<-fpDone
	sendDone := time.Since(t0)
	// Drain: wait until every sent message has arrived or nothing moves for 15 s.
	var sent, sendErr, recv int64
	var h histSnap
	last, lastChange := int64(-1), time.Now()
	for {
		sent, sendErr, recv, h = o.collect()
		if recv >= sent {
			break
		}
		if recv != last {
			last, lastChange = recv, time.Now()
		}
		if time.Since(lastChange) > 15*time.Second {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	total := time.Since(t0)
	sh := o.readShape()
	r := loadResult{
		Offered: rate, Sent: sent, SendErrors: sendErr, Received: recv,
		Throughput: float64(recv) / total.Seconds(),
		P50ms:      h.pct(0.50) / 1000, P99ms: h.pct(0.99) / 1000, MaxMs: float64(h.MaxUS) / 1000,
		DrainSec:    (total - sendDone).Seconds(),
		ShapeOneWay: float64(sh.RTT/2) / float64(time.Millisecond),
		Footprint:   fp,
	}
	if sent > 0 {
		r.Delivered = float64(recv) / float64(sent)
	}
	if recv > 0 {
		r.CPUPerMsgUS = float64(o.daemonCPU()-cpu0) / float64(time.Microsecond) / float64(recv)
	}
	r.P99Overhead = r.P99ms - r.ShapeOneWay
	return r
}

// --- scenarios -----------------------------------------------------------------------------

// idle is S10: every daemon's RSS and CPU with the whole mesh's sessions registered and no load.
func (o *orch) idle() error {
	time.Sleep(o.cfg.Settle)
	o.signalDaemons(syscall.SIGUSR1) // a CPU profile of the idle window alone
	fp := o.sampleDaemons(o.cfg.IdleFor)
	o.signalDaemons(syscall.SIGUSR1)
	o.result("idle", map[string]any{"entities_per_registry": o.cfg.Machines * o.cfg.Sessions, "footprint": fp})
	return nil
}

// startup is S11: restart one daemon (its registry holds every session) and time it to ready.
func (o *orch) startup() error {
	m := o.ms[len(o.ms)-1]
	var ds []float64
	var phases []string
	for i := 0; i < 3; i++ {
		o.stopDaemon(m)
		d, err := o.startDaemon(m)
		if err != nil {
			return err
		}
		ds = append(ds, d.Seconds())
		phases = append(phases, lastReadyLine(filepath.Join(m.rsapHome, "daemon.log")))
	}
	sort.Float64s(ds)
	o.result("startup", map[string]any{"machine": m.name, "start_to_ready_seconds": ds, "phases": phases})
	return o.waitMesh(60 * time.Second)
}

// fanin: every host sends to one session (the first session of m00).
func (o *orch) fanin() error {
	if err := o.refreshTargets(false); err != nil {
		return err
	}
	target := o.ms[0].name + "/" + fmt.Sprintf("%02x%06x", 0, 0)
	r := o.drive(o.ms, o.cfg.FaninRate, o.cfg.Seconds, target, nil)
	o.result("fanin", r)
	return nil
}

// latency is S3: light all-pairs load (LatRate), so the latency is the path's own, not queueing.
func (o *orch) latency() error {
	if err := o.refreshTargets(o.cfg.Machines > 1); err != nil {
		return err
	}
	r := o.drive(o.ms, o.cfg.LatRate, o.cfg.Seconds, "", nil)
	o.result("latency", r)
	return nil
}

// chatter: every host sends to random sessions on other machines.
func (o *orch) chatter() error {
	if err := o.refreshTargets(o.cfg.Machines > 1); err != nil {
		return err
	}
	r := o.drive(o.ms, o.cfg.Rate, o.cfg.Seconds, "", nil)
	o.result("chatter", r)
	return nil
}

type spawnReply struct {
	ID    string `json:"id"`
	Code  string `json:"code"`
	Error string `json:"error"`
}

// spawnStorm: spawns through the admin socket at SpawnRate across all machines. S12 is the
// spawn latency minus what the stub `claude --bg` itself took (measured here, by running it).
func (o *orch) spawnStorm() error {
	// Calibrate the stub: exec + one session-host round trip, as the daemon runs it.
	var stub []float64
	for i := 0; i < 20; i++ {
		cmd := exec.Command(o.claude, "--bg", "--name", "x", "calibrate")
		cmd.Env = o.env(o.ms[0])
		t0 := time.Now()
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("stub --bg: %v %s", err, out)
		}
		stub = append(stub, float64(time.Since(t0).Microseconds())/1000)
	}
	sort.Float64s(stub)
	h := newHistogram()
	var ok, failed atomic.Int64
	var lastErr atomic.Value
	total := int(o.cfg.SpawnRate * o.cfg.Seconds)
	var wg sync.WaitGroup
	t0 := time.Now()
	for i := 0; i < total; i++ {
		due := t0.Add(time.Duration(float64(i) / o.cfg.SpawnRate * float64(time.Second)))
		time.Sleep(time.Until(due))
		m := o.ms[rand.IntN(len(o.ms))]
		wg.Add(1)
		go func(m *machine) {
			defer wg.Done()
			s := time.Now()
			var r spawnReply
			err := adminCall(m.admin, map[string]any{"op": "spawn", "prompt": "loadtest", "wait": 0}, &r)
			if err == nil && r.Error != "" {
				err = errors.New(r.Code + ": " + r.Error)
			}
			if err != nil {
				failed.Add(1)
				lastErr.Store(err.Error())
				return
			}
			h.add(time.Since(s))
			ok.Add(1)
		}(m)
	}
	wg.Wait()
	el := time.Since(t0).Seconds()
	sn := h.snap()
	res := map[string]any{
		"offered_per_s": o.cfg.SpawnRate, "ok": ok.Load(), "failed": failed.Load(),
		"achieved_per_s": float64(ok.Load()) / el,
		"p50_ms":         sn.pct(.5) / 1000, "p99_ms": sn.pct(.99) / 1000,
		"stub_bg_p50_ms": stub[len(stub)/2], "stub_bg_p90_ms": stub[len(stub)*9/10],
		"rsap_overhead_p50_ms": sn.pct(.5)/1000 - stub[len(stub)/2],
		"rsap_overhead_p99_ms": sn.pct(.99)/1000 - stub[len(stub)/2],
	}
	if v := lastErr.Load(); v != nil {
		res["last_error"] = v
	}
	o.result("spawn", res)
	return nil
}

// churn: machines leave (graceful stop) and rejoin under chatter load, ChurnPer a minute. For
// each rejoin the time until every running machine sees every other up is S8.
func (o *orch) churn() error {
	if len(o.ms) < 3 {
		return errors.New("churn needs at least 3 machines")
	}
	if o.cfg.ChurnPer < 1 {
		return errors.New("churn needs -churn of at least 1")
	}
	if err := o.refreshTargets(true); err != nil {
		return err
	}
	var conv []float64
	var mu sync.Mutex
	every := time.Minute / time.Duration(o.cfg.ChurnPer)
	r := o.drive(o.ms[:1], o.cfg.Rate/4, o.cfg.Seconds, "", func() {
		end := time.Now().Add(time.Duration(o.cfg.Seconds * float64(time.Second)))
		for time.Now().Add(every).Before(end.Add(every / 2)) {
			m := o.ms[1+rand.IntN(len(o.ms)-1)]
			o.stopDaemon(m)
			time.Sleep(every / 3)
			if _, err := o.startDaemon(m); err != nil {
				o.result("churn.error", err.Error())
				return
			}
			t0 := time.Now()
			if o.waitMesh(60*time.Second) == nil {
				mu.Lock()
				conv = append(conv, time.Since(t0).Seconds())
				mu.Unlock()
			}
			if w := every - every/3 - time.Since(t0); w > 0 {
				time.Sleep(w)
			}
		}
	})
	sort.Float64s(conv)
	o.result("churn", map[string]any{"load_from": o.ms[0].name, "load": r, "rejoin_convergence_seconds": conv})
	return nil
}

// partition: split the mesh into two halves (shaper) for SplitFor seconds under chatter load,
// heal, and time how long until every machine sees every other up again (S8). Messages sent
// across the split wait in the spool and must arrive after the heal.
func (o *orch) partition() error {
	if len(o.ms) < 2 {
		return errors.New("partition needs at least 2 machines")
	}
	if err := o.refreshTargets(true); err != nil {
		return err
	}
	var heal float64
	seconds := o.cfg.SplitFor + 10
	r := o.drive(o.ms, o.cfg.Rate/2, seconds, "", func() {
		time.Sleep(5 * time.Second)
		sh := o.readShape()
		sh.Split = true
		_ = o.writeShape(sh)
		time.Sleep(time.Duration(o.cfg.SplitFor * float64(time.Second)))
		sh.Split = false
		_ = o.writeShape(sh)
		t0 := time.Now()
		if o.waitMesh(120*time.Second) == nil {
			heal = time.Since(t0).Seconds()
		} else {
			heal = -1
		}
	})
	o.result("partition", map[string]any{"split_seconds": o.cfg.SplitFor, "load": r, "heal_convergence_seconds": heal})
	return nil
}

type soakSample struct {
	At         float64 `json:"t_hours"`
	RSSMiB     float64 `json:"rss_mib"` // sum over daemons
	Goroutines int     `json:"goroutines"`
	HeapMiB    float64 `json:"heap_inuse_mib"`
	Received   int64   `json:"received"`
	Sent       int64   `json:"sent"`
}

func debugOf(m *machine) (debugInfo, error) {
	var d debugInfo
	c, err := net.DialTimeout("unix", filepath.Join(m.rsapHome, "lt-debug.sock"), 5*time.Second)
	if err != nil {
		return d, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	err = json.NewDecoder(c).Decode(&d)
	return d, err
}

// soak is the 24 h run of PRD-19's acceptance: chatter at SoakRate (10% of S6) for SoakHours,
// sampling every daemon's RSS and goroutine count. It passes when RSS stays flat (the median of
// the last tenth within 5% of the median of the second tenth, after warm-up) and the goroutine
// count does not grow (last tenth's maximum within 10% of the second tenth's).
func (o *orch) soak() error {
	if err := o.refreshTargets(o.cfg.Machines > 1); err != nil {
		return err
	}
	dur := time.Duration(o.cfg.SoakHours * float64(time.Hour))
	var samples []soakSample
	t0 := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		per := o.cfg.SoakRate / float64(len(o.ms))
		for _, m := range o.ms {
			wg.Add(1)
			go func(m *machine) {
				defer wg.Done()
				_, _ = ctl(m, ctlReq{Op: "load", Rate: per, Seconds: dur.Seconds(), Conns: o.cfg.Conns})
			}(m)
		}
		wg.Wait()
	}()
	tick := time.NewTicker(o.cfg.SoakEvery)
	defer tick.Stop()
	for loop := true; loop; {
		select {
		case <-done:
			loop = false
		case <-tick.C:
		}
		var s soakSample
		s.At = time.Since(t0).Hours()
		for _, m := range o.ms {
			if m.daemon == nil {
				continue
			}
			_, rss, _ := procStat(m.daemon.Process.Pid)
			s.RSSMiB += float64(rss) / (1 << 20)
			if d, err := debugOf(m); err == nil {
				s.Goroutines += d.Goroutines
				s.HeapMiB += float64(d.HeapInuse) / (1 << 20)
			}
		}
		s.Sent, _, s.Received, _ = o.collect()
		samples = append(samples, s)
		o.result("soak.samples", samples)
		o.save()
	}
	o.result("soak", soakVerdict(samples))
	return nil
}

func soakVerdict(ss []soakSample) map[string]any {
	n := len(ss)
	if n < 20 {
		return map[string]any{"verdict": "too few samples", "samples": n}
	}
	tenth := n / 10
	early, late := ss[tenth:2*tenth], ss[n-tenth:]
	med := func(xs []soakSample, f func(soakSample) float64) float64 {
		v := make([]float64, len(xs))
		for i, x := range xs {
			v[i] = f(x)
		}
		sort.Float64s(v)
		return v[len(v)/2]
	}
	maxG := func(xs []soakSample) int {
		m := 0
		for _, x := range xs {
			if x.Goroutines > m {
				m = x.Goroutines
			}
		}
		return m
	}
	rss := func(x soakSample) float64 { return x.RSSMiB }
	e, l := med(early, rss), med(late, rss)
	drift := (l - e) / e * 100
	ge, gl := maxG(early), maxG(late)
	ok := drift <= 5 && drift >= -5 && float64(gl) <= float64(ge)*1.10
	last := ss[n-1]
	return map[string]any{
		"hours": last.At, "samples": n,
		"rss_early_mib": e, "rss_late_mib": l, "rss_drift_percent": drift,
		"goroutines_early_max": ge, "goroutines_late_max": gl,
		"sent": last.Sent, "received": last.Received,
		"pass": ok,
	}
}

// lastReadyLine is the daemon's last "daemon ready" log line: how long each start phase took.
func lastReadyLine(path string) string {
	b, _ := os.ReadFile(path)
	lines := strings.Split(string(b), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(lines[i], "daemon ready") {
			return lines[i]
		}
	}
	return ""
}

func (o *orch) signalDaemons(sig syscall.Signal) {
	for _, m := range o.ms {
		if m.daemon != nil && m.daemon.Process != nil {
			_ = m.daemon.Process.Signal(sig)
		}
	}
}
