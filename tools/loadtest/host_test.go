//go:build linux

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// until waits for what a goroutine or another process will do.
func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within 30 s: %s", what)
		}
	}
}

// fakeAdmin is a daemon's admin socket: it answers each request with what reply returns.
func fakeAdmin(t *testing.T, path string, reply func(op string) any) {
	t.Helper()
	ln, err := net.Listen("unix", path)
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
			var q struct {
				Op string `json:"op"`
			}
			if json.NewDecoder(c).Decode(&q) == nil {
				json.NewEncoder(c).Encode(reply(q.Op))
			}
			c.Close()
		}
	}()
}

type ent struct {
	ID      string `json:"id"`
	Address string `json:"address"`
}

// TestSessionHosts runs two session hosts of one machine and lets their sessions send to each other.
func TestSessionHosts(t *testing.T) {
	d := shortDir(t)
	m := &machine{name: "m01", dir: d, admin: filepath.Join(d, "admin.sock")}
	for i := range 2 {
		ctlSock := filepath.Join(d, fmt.Sprintf("ctl%d.sock", i))
		m.ctls = append(m.ctls, ctlSock)
		go runHost([]string{"-machine", m.name, "-index", "1", "-first", fmt.Sprint(i * 3), "-sessions", "3",
			"-claude-home", filepath.Join(d, "claude"), "-sock-dir", filepath.Join(d, "s"), "-ctl", ctlSock, "-admin", m.admin})
	}
	var sum ctlResp
	until(t, "6 sessions", func() bool {
		var err error
		sum, err = ctl(m, ctlReq{Op: "stats"})
		return err == nil && sum.Sessions == 6
	})

	// what discovery reads: a file per session, named after a live thread, with that thread's start time and a socket
	files, _ := filepath.Glob(filepath.Join(d, "claude", "sessions", "*.json"))
	if len(files) != 6 {
		t.Fatalf("%d session files, want 6", len(files))
	}
	var ents []ent
	for _, f := range files {
		var s struct {
			PID       int    `json:"pid"`
			SessionID string `json:"sessionId"`
			ProcStart string `json:"procStart"`
			Socket    string `json:"messagingSocketPath"`
		}
		b, _ := os.ReadFile(f)
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		ticks, err := threadStart(s.PID)
		if err != nil || fmt.Sprint(ticks) != s.ProcStart || filepath.Base(f) != fmt.Sprintf("%d.json", s.PID) {
			t.Errorf("%s: thread %d started at %d (%v), the file says %s", f, s.PID, ticks, err, s.ProcStart)
		}
		if !strings.HasPrefix(s.SessionID, "01") {
			t.Errorf("session id %s does not start with the machine's index", s.SessionID)
		}
		ents = append(ents, ent{ID: "m01/" + s.SessionID[:8], Address: "uds:" + s.Socket})
	}

	if _, err := ctl(m, ctlReq{Op: "targets"}); err == nil {
		t.Error("targets without a daemon succeeded")
	}
	fakeAdmin(t, m.admin, func(op string) any {
		return map[string]any{"entities": append(ents[:6:6], ent{ID: "m02/00000009", Address: ents[0].Address}, ent{ID: "no-machine", Address: "uds:/x"}, ent{ID: "m02/2", Address: "tcp:x"})}
	})
	if r, err := ctl(m, ctlReq{Op: "targets", Remote: true}); err != nil || r.Targets != 1 {
		t.Errorf("remote targets: %d %v, want only the one of m02", r.Targets, err)
	}
	if r, err := ctl(m, ctlReq{Op: "targets"}); err != nil || r.Targets != 7 {
		t.Errorf("targets: %d %v, want 7", r.Targets, err)
	}

	// load: 100 messages/s for a second, split between the hosts; every one arrives and is timed
	if _, err := ctl(m, ctlReq{Op: "load", Rate: 100, Seconds: 1, Conns: 8}); err != nil {
		t.Fatal(err)
	}
	until(t, "100 messages", func() bool { sum, _ = ctl(m, ctlReq{Op: "stats"}); return sum.Recv >= 100 })
	if sum.Sent != 100 || sum.Recv != 100 || sum.SendErr != 0 || sum.Bad != 0 || sum.Lat.N != 100 {
		t.Errorf("after 100 messages: %+v", sum)
	}
	if p := sum.Lat.pct(.5); p <= 0 || p > 30e6 {
		t.Errorf("median latency %v us", p)
	}

	// fan-in to one session, and to one that is not there
	if r, _ := ctl(m, ctlReq{Op: "stats", Reset: true}); r.Recv != 100 {
		t.Errorf("a reset answers the figures before it, got %d", r.Recv)
	}
	if _, err := ctl(m, ctlReq{Op: "load", Rate: 20, Seconds: .5, Target: ents[2].ID}); err != nil {
		t.Fatal(err)
	}
	until(t, "10 messages", func() bool { sum, _ = ctl(m, ctlReq{Op: "stats"}); return sum.Recv >= 10 })
	var one int
	for _, p := range m.ctls {
		if r, err := ctlOne(p, ctlReq{Op: "stats"}); err == nil && r.Recv > 0 {
			one++
		}
	}
	if one != 1 {
		t.Errorf("a fan-in arrived at %d hosts", one)
	}
	if r, err := ctl(m, ctlReq{Op: "load", Rate: 20, Seconds: .1, Target: "m09/1"}); err != nil || r.SendErr != 2 {
		t.Errorf("a target that does not exist: %+v %v, want one error per host", r, err)
	}

	// a line without the marker is counted, not timed; one longer than the buffer is one line
	c, err := net.Dial("unix", strings.TrimPrefix(ents[0].Address, "uds:"))
	if err != nil {
		t.Fatal(err)
	}
	before, _ := ctl(m, ctlReq{Op: "stats"})
	fmt.Fprintf(c, "hello\nLT|12\nLT|x|\nLT|%d|%s\n", time.Now().UnixNano(), strings.Repeat("a", 200<<10))
	c.Close()
	until(t, "4 lines", func() bool {
		sum, _ = ctl(m, ctlReq{Op: "stats"})
		return sum.Bad+sum.Recv >= before.Recv+4
	})
	if sum.Bad != 3 || sum.Recv != before.Recv+1 {
		t.Errorf("3 bad lines and a long one count as %d bad, %d received", sum.Bad, sum.Recv-before.Recv)
	}

	// spawned sessions get ids of their own range
	r, err := ctlOne(m.ctls[0], ctlReq{Op: "spawn"})
	if err != nil || r.Short != "01800000" || !strings.HasPrefix(r.UUID, r.Short+"-") {
		t.Errorf("spawn: %+v %v", r, err)
	}
	if _, err := ctlOne(m.ctls[0], ctlReq{Op: "dance"}); err == nil || err.Error() != "unknown op" {
		t.Errorf("an unknown op: %v", err)
	}
	raw, err := net.Dial("unix", m.ctls[0])
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	fmt.Fprintln(raw, "junk")
	var bad ctlResp
	if err := json.NewDecoder(raw).Decode(&bad); err != nil || bad.Error == "" {
		t.Errorf("a broken request: %+v %v", bad, err)
	}
}

// TestStaleConnections: a load after a restart of the daemon has no send errors from connections to the old one.
func TestStaleConnections(t *testing.T) {
	d := shortDir(t)
	peer, admin := filepath.Join(d, "peer.sock"), filepath.Join(d, "admin.sock")
	fakeAdmin(t, admin, func(string) any { return map[string]any{"entities": []ent{{ID: "m02/1", Address: "uds:" + peer}}} })
	h := &host{cfg: hostConfig{Machine: "m01", Admin: admin}, lat: newHistogram(), sessions: []*session{{short: "x"}}}
	for round := range 2 {
		ln, err := net.Listen("unix", peer)
		if err != nil {
			t.Fatal(err)
		}
		conns := make(chan net.Conn, 100)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					close(conns)
					return
				}
				conns <- c
				go h.read(c)
			}
		}()
		if n, err := h.refreshTargets(true); n != 1 || err != nil {
			t.Fatal(n, err)
		}
		h.load(ctlReq{Rate: 1000, Seconds: .05, Conns: 4})
		if s, e := h.sent.Load(), h.sendErr.Load(); s != int64(50*(round+1)) || e != 0 {
			t.Errorf("round %d: %d sent, %d errors", round, s, e)
		}
		until(t, "all lines", func() bool { return h.recv.Load() == int64(50*(round+1)) })
		ln.Close() // the daemon goes: its socket and every connection
		for c := range conns {
			c.Close()
		}
	}
}

func TestHostTrouble(t *testing.T) {
	d := shortDir(t)
	file := filepath.Join(d, "file")
	os.WriteFile(file, nil, 0o600)
	for _, args := range [][]string{
		{"-nosuch"},
		{"-claude-home", file},
		{"-claude-home", d, "-sock-dir", filepath.Join(file, "s")},
		{"-claude-home", d, "-sock-dir", d, "-ctl", filepath.Join(d, "nodir", "ctl")},
	} {
		if err := runHost(args); err == nil {
			t.Errorf("runHost %v did not fail", args)
		}
	}
	h := &host{cfg: hostConfig{SockDir: filepath.Join(d, "nodir"), ClaudeHome: d}, lat: newHistogram()}
	if r := h.do(ctlReq{Op: "spawn"}); r.Error == "" {
		t.Errorf("a session without a directory for its socket: %+v", r)
	}
	h.load(ctlReq{Rate: 10, Seconds: 1}) // no targets and no sessions: nothing to send
	if h.sent.Load() != 0 || h.sendErr.Load() != 0 {
		t.Error("a host without targets sent something")
	}
	if err := h.sendOne(&session{}, &target{Addr: filepath.Join(d, "gone")}, 1); err == nil {
		t.Error("sending to a socket that is gone succeeded")
	}
	if _, err := threadStart(1 << 30); err == nil {
		t.Error("a thread that does not exist has a start time")
	}
}

// TestObservation checks how the orchestrator reads the mesh: every running machine must see every other one.
func TestObservation(t *testing.T) {
	d := shortDir(t)
	self, _ := os.FindProcess(os.Getpid())
	o := &orch{cfg: runConfig{Out: d}, results: map[string]any{}, shapeF: filepath.Join(d, "shape.json")}
	cmd := selfCmd(self)
	seen := make([]string, 2)
	for i := range 2 {
		m := &machine{name: fmt.Sprintf("m%02d", i), rsapHome: d, admin: filepath.Join(d, fmt.Sprintf("a%d.sock", i)), daemon: cmd}
		o.ms = append(o.ms, m)
		seen[i] = fmt.Sprintf(`{"machines":[{"name":"m%02d","self":true},{"name":"m%02d","up":true}],"entities":[{"id":"x/1"},{"id":"x/2"}]}`, i, 1-i)
	}
	fakeAdmin(t, o.ms[0].admin, func(string) any { return json.RawMessage(seen[0]) })
	if o.allUp() {
		t.Error("all up, with a machine that does not answer")
	}
	fakeAdmin(t, o.ms[1].admin, func(string) any { return json.RawMessage(seen[1]) })
	if !o.allUp() || o.waitMesh(time.Second) != nil {
		t.Error("the mesh is linked and not seen so")
	}
	if err := o.waitEntities(2, time.Second); err != nil {
		t.Error(err)
	}
	if err := o.waitEntities(3, time.Millisecond); err == nil || !strings.Contains(err.Error(), "did not reach 3 sessions") {
		t.Errorf("waiting for a third session: %v", err)
	}
	o.ms = append(o.ms, &machine{name: "m02", daemon: cmd, admin: filepath.Join(d, "gone")})
	if err := o.waitMesh(time.Millisecond); err == nil || !strings.Contains(err.Error(), "not fully linked") {
		t.Errorf("a machine nobody sees: %v", err)
	}
	o.ms[2].daemon = nil // stopped on purpose: the others need not see it
	if !o.allUp() {
		t.Error("a stopped machine keeps the mesh from being whole")
	}
	if fp := o.sampleDaemons(20 * time.Millisecond); fp.MaxRSSMiB <= 0 || fp.MeanRSSMiB > fp.MaxRSSMiB*1.001 {
		t.Errorf("the footprint of this process: %+v", fp)
	}
	if _, _, threads := procStat(os.Getpid()); threads < 2 {
		t.Errorf("this process has %d threads", threads)
	}
	if err := o.churn(); err == nil || !strings.Contains(err.Error(), "-churn") {
		t.Errorf("churn with no machine per minute: %v", err)
	}
	o.ms = o.ms[:1]
	if err := o.churn(); err == nil || !strings.Contains(err.Error(), "3 machines") {
		t.Errorf("churn with 1 machine: %v", err)
	}
	if err := o.partition(); err == nil {
		t.Error("partition ran with 1 machine")
	}
	o.ms[0].ctls = []string{filepath.Join(d, "gone")}
	if err := o.refreshTargets(true); err == nil {
		t.Error("targets came from a session host that is gone")
	}

	log := filepath.Join(d, "daemon.log")
	os.WriteFile(log, []byte("a daemon ready t=1\nb\nc daemon ready t=2\nd\n"), 0o600)
	if l := lastReadyLine(log); l != "c daemon ready t=2" {
		t.Errorf("last ready line %q", l)
	}
	if l := lastReadyLine(log + "x"); l != "" {
		t.Errorf("no log: %q", l)
	}
	if err := copyFile(filepath.Join(d, "nosuch"), filepath.Join(d, "x")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("copy of a missing file: %v", err)
	}
	if err := copyFile(log, filepath.Join(d, "nodir", "x")); err == nil {
		t.Error("copy into a missing directory succeeded")
	}
}
