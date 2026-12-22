//go:build linux

package faults

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/mesh"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

var rsapBin, sinkBin, fakeBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "faults-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	rsapBin, sinkBin, fakeBin = filepath.Join(dir, "rsap"), filepath.Join(dir, "sink"), filepath.Join(dir, "claude")
	for _, b := range [][2]string{{rsapBin, "../../cmd/rsap"}, {sinkBin, "./testdata/sink"}, {fakeBin, "../spawn/testdata/fakeclaude"}} {
		c := exec.Command("go", "build", "-buildvcs=false", "-o", b[0], b[1])
		c.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := c.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "building %s: %v\n%s", b[1], err, out)
			os.RemoveAll(dir)
			os.Exit(1)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// machine is one real rsap daemon (`rsap serve`) with its own HOME and RSAP_HOME.
type machine struct {
	t      *testing.T
	name   string
	dir    string // HOME
	listen string // mesh listen address
	extra  []string
	cmd    *exec.Cmd
	exited chan struct{}
}

func (m *machine) home() string       { return filepath.Join(m.dir, ".rsap") }
func (m *machine) claudeHome() string { return filepath.Join(m.dir, ".claude") }

func (m *machine) env() []string {
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "RSAP_") && !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "FAKE_") {
			env = append(env, kv)
		}
	}
	return append(append(env, "HOME="+m.dir, "RSAP_HOME="+m.home(), "RSAP_MACHINE="+m.name,
		"RSAP_HOOK_ADDR=127.0.0.1:0", "RSAP_DELIVERY_INTERVAL=0s", "RSAP_CLAUDE="+fakeBin, "RSAP_CLAUDE_HOME="+m.claudeHome(),
		"FAKE_STATE="+filepath.Join(m.dir, "fake"), "FAKE_CLAUDE_HOME="+m.claudeHome()), m.extra...)
}

// rsap runs one CLI command against this machine.
func (m *machine) rsap(args ...string) (stdout, stderr string, code int) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, rsapBin, args...)
	c.Env = m.env()
	var o, e bytes.Buffer
	c.Stdout, c.Stderr = &o, &e
	err := c.Run()
	code = 0
	if err != nil {
		code = -1
		if x, ok := err.(*exec.ExitError); ok {
			code = x.ExitCode()
		}
	}
	return o.String(), e.String(), code
}

func (m *machine) must(args ...string) string {
	m.t.Helper()
	o, e, code := m.rsap(args...)
	if code != 0 {
		m.t.Fatalf("%s: rsap %s: exit %d\n%s%s", m.name, strings.Join(args, " "), code, o, e)
	}
	return o
}

// start runs `rsap serve` and waits until its admin socket answers (it opens last).
func (m *machine) start() {
	m.t.Helper()
	if err := m.tryStart(15 * time.Second); err != nil {
		m.t.Fatalf("%s: %v\n%s", m.name, err, m.log())
	}
}

func (m *machine) tryStart(wait time.Duration) error {
	logf, err := os.OpenFile(filepath.Join(m.dir, "serve.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	c := exec.Command(rsapBin, "serve", "--foreground")
	c.Env = m.env()
	c.Stdout, c.Stderr = logf, logf
	if err := c.Start(); err != nil {
		logf.Close()
		return err
	}
	m.cmd, m.exited = c, make(chan struct{})
	go func() { c.Wait(); logf.Close(); close(m.exited) }()
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		select {
		case <-m.exited:
			return fmt.Errorf("rsap serve exited during start")
		default:
		}
		if _, _, code := m.rsap("status"); code == 0 {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("rsap serve not ready after %v", wait)
}

func (m *machine) running() bool {
	if m.cmd == nil {
		return false
	}
	select {
	case <-m.exited:
		return false
	default:
		return true
	}
}

// signal sends sig to the daemon; for SIGKILL and SIGTERM it waits until the process is gone.
func (m *machine) signal(sig syscall.Signal) {
	m.t.Helper()
	if !m.running() {
		m.t.Fatalf("%s is not running", m.name)
	}
	_ = m.cmd.Process.Signal(sig)
	if sig == syscall.SIGKILL || sig == syscall.SIGTERM {
		select {
		case <-m.exited:
		case <-time.After(20 * time.Second):
			m.t.Fatalf("%s did not exit after %v", m.name, sig)
		}
	}
}

func (m *machine) log() string {
	b, _ := os.ReadFile(filepath.Join(m.dir, "serve.log"))
	if len(b) > 6000 {
		b = b[len(b)-6000:]
	}
	return string(b)
}

// cluster is a set of machines on one host; the first is the founder.
type cluster struct {
	t    *testing.T
	root string
	m    map[string]*machine
}

// freeAddr hands out a listen address for a mesh port. The ports come from below the kernel's
// ephemeral range, from a counter shared by the parallel tests: a port taken with ":0" and closed
// again is in that range, and an outgoing connection of another test can take it before the daemon
// binds it (seen in CI as "address already in use").
func freeAddr(t *testing.T) string {
	t.Helper()
	for range 2000 {
		// a founder also listens for joins on the mesh port + 1: hand out pairs
		p := 20000 + int(nextPort.Add(2))%10000
		l1, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			continue
		}
		l2, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p+1))
		l1.Close()
		if err != nil {
			continue
		}
		l2.Close()
		return l1.Addr().String()
	}
	t.Fatal("no free port in 20000-29999")
	return ""
}

var nextPort atomic.Int64

func init() { nextPort.Store(int64(os.Getpid()%5000) * 2) }

// emptyMesh is a mesh with no machines yet (add them with add).
func emptyMesh(t *testing.T) *cluster {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "flt")
	if err != nil {
		t.Fatal(err)
	}
	ms := &cluster{t: t, root: root, m: map[string]*machine{}}
	t.Cleanup(func() {
		for _, m := range ms.m {
			if m.running() {
				_ = m.cmd.Process.Signal(syscall.SIGCONT)
				_ = m.cmd.Process.Kill()
				<-m.exited
			}
		}
		if t.Failed() {
			for _, m := range ms.m {
				t.Logf("---- %s serve log (tail)\n%s", m.name, m.log())
			}
		}
		os.RemoveAll(root)
	})
	return ms
}

// expireCert re-signs m's machine certificate with the founder's CA key, unchanged but for its
// dates: issued at issued, valid 90 days. The daemon must be stopped.
func expireCert(t *testing.T, founder, m *machine, issued time.Time) {
	t.Helper()
	read := func(home, name, typ string) []byte {
		b, err := os.ReadFile(filepath.Join(home, "pki", name))
		if err != nil {
			t.Fatal(err)
		}
		blk, _ := pem.Decode(b)
		if blk == nil || blk.Type != typ {
			t.Fatalf("%s: no %s block", name, typ)
		}
		return blk.Bytes
	}
	caCert, err := x509.ParseCertificate(read(founder.home(), "ca.crt", "CERTIFICATE"))
	if err != nil {
		t.Fatal(err)
	}
	k, err := x509.ParsePKCS8PrivateKey(read(founder.home(), "ca.key", "PRIVATE KEY"))
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(read(m.home(), "machine.crt", "CERTIFICATE"))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := *cert
	tmpl.NotBefore, tmpl.NotAfter = issued, issued.Add(90*24*time.Hour)
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, caCert, cert.PublicKey, k.(*ecdsa.PrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.home(), "pki", "machine.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// foundIn makes m the founder of a new mesh, as `rsap mesh init` does, with the clock at now.
func foundIn(t *testing.T, m *machine, now time.Time) {
	t.Helper()
	if _, err := pki.Init(m.home(), m.name, now); err != nil {
		t.Fatal(err)
	}
	if err := daemon.SaveMeshConfig(filepath.Join(m.home(), "mesh.json"), daemon.MeshConfig{Listen: m.listen}); err != nil {
		t.Fatal(err)
	}
}

// joinIn joins m to founder's mesh in-process, as `rsap mesh join` does minus the join port.
func joinIn(t *testing.T, founder, m *machine) {
	t.Helper()
	fm, err := pki.LoadMesh(founder.home())
	if err != nil {
		t.Fatal(err)
	}
	tokStr, err := fm.NewToken(time.Hour, 1, []string{founder.listen})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := pki.ParseToken(tokStr)
	if err != nil {
		t.Fatal(err)
	}
	id, err := pki.Join(tok, m.name, fm.HandleJoin)
	if err != nil {
		t.Fatalf("join %s: %v", m.name, err)
	}
	if err := id.Save(m.home()); err != nil {
		t.Fatal(err)
	}
	if err := daemon.SaveMeshConfig(filepath.Join(m.home(), "mesh.json"), daemon.MeshConfig{Listen: m.listen,
		Peers: []mesh.Peer{{Addr: founder.listen}}}); err != nil {
		t.Fatal(err)
	}
}

// newMesh starts a founder and joins the others to it, then waits until every machine sees every
// other one up. Socket paths must stay under 104 bytes, so the root is short.
func newMesh(t *testing.T, names ...string) *cluster {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "flt")
	if err != nil {
		t.Fatal(err)
	}
	ms := &cluster{t: t, root: root, m: map[string]*machine{}}
	t.Cleanup(func() {
		for _, m := range ms.m {
			if m.running() {
				_ = m.cmd.Process.Signal(syscall.SIGCONT)
				_ = m.cmd.Process.Kill()
				<-m.exited
			}
		}
		if t.Failed() {
			for _, m := range ms.m {
				t.Logf("---- %s serve log (tail)\n%s", m.name, m.log())
			}
		}
		os.RemoveAll(root)
	})
	for i, n := range names {
		m := ms.add(n)
		if i == 0 {
			m.must("mesh", "init", "--name", n, "--listen", m.listen)
		} else {
			tok := strings.TrimSpace(ms.m[names[0]].must("mesh", "token", "--host", ms.m[names[0]].listen))
			m.must("mesh", "join", tok, "--name", n, "--listen", m.listen)
		}
		m.start()
	}
	for _, a := range names {
		for _, b := range names {
			if a != b {
				ms.waitLink(a, b, "up", 20*time.Second)
			}
		}
	}
	return ms
}

func (ms *cluster) add(name string) *machine {
	dir := filepath.Join(ms.root, name)
	for _, d := range []string{dir, filepath.Join(dir, ".claude", "sessions"), filepath.Join(dir, "fake")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			ms.t.Fatal(err)
		}
	}
	m := &machine{t: ms.t, name: name, dir: dir, listen: freeAddr(ms.t)}
	ms.m[name] = m
	return m
}

// link is how machine a sees peer b in `rsap mesh ls` ("up", "left", "down", ...).
func (ms *cluster) link(a, b string) string {
	o, _, _ := ms.m[a].rsap("mesh", "ls")
	for _, l := range strings.Split(o, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == b {
			return f[1]
		}
	}
	return ""
}

func (ms *cluster) waitLink(a, b, state string, d time.Duration) {
	ms.t.Helper()
	if !waitUntil(d, func() bool { return ms.link(a, b) == state }) {
		ms.t.Fatalf("%s never saw %s as %s (saw %q)", a, b, state, ms.link(a, b))
	}
}

func waitUntil(d time.Duration, f func() bool) bool {
	deadline := time.Now().Add(d)
	for {
		if f() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// sink is a fake session on a machine (see testdata/sink).
type sink struct {
	id  string // entity ID, machine/<first 8 hex of the session id>
	out string
	cmd *exec.Cmd
}

func (m *machine) sink(name string, args ...string) *sink {
	m.t.Helper()
	var b [16]byte
	_, _ = rand.Read(b[:])
	h := hex.EncodeToString(b[:])
	uuid := h[:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:]
	s := &sink{id: m.name + "/" + uuid[:8], out: filepath.Join(m.dir, "recv-"+name)}
	c := exec.Command(sinkBin, append([]string{"-home", m.claudeHome(), "-session", uuid, "-name", name,
		"-sock", filepath.Join(m.dir, name+".sock"), "-out", s.out}, args...)...)
	c.Args[0] = "claude" // discovery takes it for a Claude Code process
	stdout, err := c.StdoutPipe()
	if err != nil {
		m.t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		m.t.Fatal(err)
	}
	s.cmd = c
	m.t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	if l, _ := bufio.NewReader(stdout).ReadString('\n'); strings.TrimSpace(l) != "READY" {
		m.t.Fatalf("sink %s did not start: %q", name, l)
	}
	return s
}

// knows waits until machine m's registry holds id (discovery on the owner, then replication).
func (m *machine) knows(id string, d time.Duration) {
	m.t.Helper()
	if !waitUntil(d, func() bool { o, _, _ := m.rsap("ls"); return strings.Contains(o, id) }) {
		o, _, _ := m.rsap("ls")
		m.t.Fatalf("%s never listed %s:\n%s", m.name, id, o)
	}
}

var tokenRE = regexp.MustCompile(`m-[0-9]{5}`)

// received returns the message tokens (m-00001 ...) the sink got, in arrival order.
func (s *sink) received() []string {
	b, _ := os.ReadFile(s.out)
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l == "" {
			continue
		}
		msg, err := wire.Parse([]byte(l))
		if err != nil {
			out = append(out, "MALFORMED")
			continue
		}
		out = append(out, tokenRE.FindAllString(msg.Body, -1)...)
	}
	return out
}

type sendResult struct {
	token, result string
	code          int
	took          time.Duration
}

func (r sendResult) acked() bool {
	return r.code == 0 && (r.result == "delivered" || r.result == "queued")
}

// send sends message number i (token m-%05d, padded to size bytes) from machine m to id.
func (m *machine) send(id string, i, size int) sendResult {
	tok := fmt.Sprintf("m-%05d", i)
	text := tok
	if size > len(text) {
		text += " " + strings.Repeat("x", size-len(text)-1)
	}
	start := time.Now()
	o, _, code := m.rsap("send", id, text)
	return sendResult{token: tok, result: strings.TrimSpace(o), code: code, took: time.Since(start)}
}

// checkDelivery waits until every acknowledged message reached the sink, then checks the order of
// first arrivals follows the order of sending (ordered at-least-once per pair) and that nothing
// that was not sent arrived. It returns the number of duplicates.
func checkDelivery(t *testing.T, s *sink, sent []sendResult, d time.Duration) int {
	t.Helper()
	var acked []string
	for _, r := range sent {
		if r.acked() {
			acked = append(acked, r.token)
		}
	}
	missing := func() []string {
		got := map[string]bool{}
		for _, tok := range s.received() {
			got[tok] = true
		}
		var miss []string
		for _, tok := range acked {
			if !got[tok] {
				miss = append(miss, tok)
			}
		}
		return miss
	}
	if !waitUntil(d, func() bool { return len(missing()) == 0 }) {
		t.Fatalf("acknowledged messages lost: %v (of %d acknowledged)", missing(), len(acked))
	}
	sentIdx := map[string]int{}
	for i, r := range sent {
		sentIdx[r.token] = i
	}
	seen, last, dups := map[string]bool{}, -1, 0
	for _, tok := range s.received() {
		i, ok := sentIdx[tok]
		if !ok {
			t.Fatalf("the sink got %q, which was never sent", tok)
		}
		if seen[tok] {
			dups++
			continue
		}
		seen[tok] = true
		if i < last {
			t.Fatalf("out of order: %s arrived after %s; arrivals: %v", tok, sent[last].token, s.received())
		}
		last = i
	}
	return dups
}
