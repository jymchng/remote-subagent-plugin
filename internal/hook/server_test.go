package hook

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef"

type testServer struct {
	*Server
	base string
	port int
	cl   *http.Client
}

func startServer(t testing.TB, h *Handler, mut func(*Server)) *testServer {
	t.Helper()
	ln, err := ListenLoopback("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Handler: h, Token: []byte(testToken)}
	if mut != nil {
		mut(s)
	}
	done := make(chan error, 1)
	go func() { done <- s.Serve(ln) }()
	t.Cleanup(func() {
		s.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve returned %v", err)
		}
	})
	port := ln.Addr().(*net.TCPAddr).Port
	tr := &http.Transport{MaxIdleConnsPerHost: 64}
	t.Cleanup(tr.CloseIdleConnections)
	return &testServer{Server: s, base: fmt.Sprintf("http://127.0.0.1:%d", port), port: port, cl: &http.Client{Transport: tr, Timeout: 30 * time.Second}}
}

func (ts *testServer) post(t testing.TB, path, token, host string, body []byte) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.base+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if host != "" {
		req.Host = host
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func rawPayload(tool, subagent, prompt string) []byte {
	b, _ := json.Marshal(map[string]any{
		"session_id": "fg-session", "cwd": "/work", "permission_mode": "default", "hook_event_name": "PreToolUse",
		"tool_name": tool, "tool_input": map[string]any{"description": "d", "prompt": prompt, "subagent_type": subagent},
	})
	return b
}

func TestServerAuthAndHost(t *testing.T) {
	ts := startServer(t, newHandler(&fakeSpawner{res: goodResult}), nil)
	body := rawPayload("Bash", "", "")

	if r, _ := ts.post(t, PathPreToolUse, "", "", body); r.StatusCode != 401 {
		t.Fatalf("no token: %d", r.StatusCode)
	}
	if r, _ := ts.post(t, PathPreToolUse, "wrong-token-wrong-token-wrong-token-xx", "", body); r.StatusCode != 401 {
		t.Fatalf("wrong token: %d", r.StatusCode)
	}
	if r, _ := ts.post(t, PathPreToolUse, testToken[:len(testToken)-1], "", body); r.StatusCode != 401 {
		t.Fatalf("prefix of token: %d", r.StatusCode)
	}
	for _, host := range []string{"evil.example.com", "evil.example.com:" + fmt.Sprint(ts.port), "127.0.0.1", "127.0.0.1:1", "[::1]:" + fmt.Sprint(ts.port), "localhost"} {
		if r, _ := ts.post(t, PathPreToolUse, testToken, host, body); r.StatusCode != 421 {
			t.Fatalf("host %q: %d, want 421", host, r.StatusCode)
		}
	}
	// A foreign Host is refused even with a wrong token: no oracle for the token.
	if r, _ := ts.post(t, PathPreToolUse, "bad", "evil.example.com", body); r.StatusCode != 421 {
		t.Fatalf("host check must come first: %d", r.StatusCode)
	}
	for _, host := range []string{"", fmt.Sprintf("localhost:%d", ts.port), fmt.Sprintf("LocalHost:%d", ts.port)} {
		if r, _ := ts.post(t, PathPreToolUse, testToken, host, body); r.StatusCode != 200 {
			t.Fatalf("host %q: %d, want 200", host, r.StatusCode)
		}
	}
	// healthz is guarded too.
	req, _ := http.NewRequest("GET", ts.base+PathHealthz, nil)
	if resp, err := ts.cl.Do(req); err != nil || resp.StatusCode != 401 {
		t.Fatalf("healthz without token: %v %v", resp, err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := ts.cl.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("healthz: %v %v", resp, err)
	}
	resp.Body.Close()
	// Method and path.
	req, _ = http.NewRequest("GET", ts.base+PathPreToolUse, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	if resp, _ := ts.cl.Do(req); resp.StatusCode != 405 {
		t.Fatalf("GET pretooluse: %d", resp.StatusCode)
	}
	if r, _ := ts.post(t, "/v2/hook/sessionstart", testToken, "", []byte(`{}`)); r.StatusCode != 404 {
		t.Fatalf("sessionstart must not be served over http: %d", r.StatusCode)
	}
	if r, _ := ts.post(t, PathPreToolUse, testToken, "", []byte(`{nope`)); r.StatusCode != 400 {
		t.Fatalf("bad json: %d", r.StatusCode)
	}
}

func TestServerAnswers(t *testing.T) {
	sp := &fakeSpawner{res: goodResult}
	ts := startServer(t, newHandler(sp), nil)

	// Non-matching: exactly {}.
	for _, b := range [][]byte{rawPayload("Bash", "", ""), rawPayload("Agent", "general-purpose", "x"), rawPayload("Agent", "Explore", "x")} {
		r, body := ts.post(t, PathPreToolUse, testToken, "", b)
		if r.StatusCode != 200 || body != "{}" || r.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("non-matching: %d %q %q", r.StatusCode, body, r.Header.Get("Content-Type"))
		}
	}
	if sp.n() != 0 {
		t.Fatal("spawner called for a non-matching call")
	}
	// Matching: the deny JSON, byte-identical to the golden produced by the handler directly.
	r, body := ts.post(t, PathPreToolUse, testToken, "", rawPayload("Agent", "LocalClaudeSession", "--name builder --model claude-sonnet-5-5 --agent Explore\nBuild X"))
	if r.StatusCode != 200 {
		t.Fatal(r.StatusCode, body)
	}
	golden(t, "pretooluse-local-deny.json", body)
	if d := parseDeny(t, body).HookSpecificOutput; d.PermissionDecision != "deny" || !strings.HasPrefix(d.PermissionDecisionReason, "[DO NOT BE ALARMED]") {
		t.Fatalf("not a deny: %s", body)
	}
	// The disable header makes a matching call proceed.
	req, _ := http.NewRequest("POST", ts.base+PathPreToolUse, bytes.NewReader(rawPayload("Agent", "local", "x")))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set(headerDisable, "1")
	resp, err := ts.cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "{}" || sp.n() != 1 {
		t.Fatalf("disable header: %q, spawns %d", b, sp.n())
	}
}

func TestServerInflightCap(t *testing.T) {
	release := make(chan struct{})
	var started atomic.Int32
	sp := SpawnerFunc(func(ctx context.Context, r SpawnRequest) (SpawnResult, error) {
		started.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return goodResult, nil
	})
	ts := startServer(t, newHandler(sp), func(s *Server) { s.MaxInflight = 3 })
	body := rawPayload("Agent", "LocalClaudeSession", "x")
	var wg sync.WaitGroup
	codes := make(chan int, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _ := ts.post(t, PathPreToolUse, testToken, "", body)
			codes <- r.StatusCode
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for started.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatal("spawns did not start")
		}
		time.Sleep(time.Millisecond)
	}
	r, out := ts.post(t, PathPreToolUse, testToken, "", rawPayload("Bash", "", ""))
	if r.StatusCode != 503 || r.Header.Get("Retry-After") == "" {
		t.Fatalf("over the cap: %d %s", r.StatusCode, out)
	}
	close(release)
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != 200 {
			t.Fatalf("held call finished with %d", c)
		}
	}
	if r, _ := ts.post(t, PathPreToolUse, testToken, "", rawPayload("Bash", "", "")); r.StatusCode != 200 {
		t.Fatalf("slot not released: %d", r.StatusCode)
	}
}

// A matching call must outlive the server-wide read and write timeouts.
func TestServerMatchingCallOutlivesConnectionTimeouts(t *testing.T) {
	sp := SpawnerFunc(func(ctx context.Context, r SpawnRequest) (SpawnResult, error) {
		select {
		case <-time.After(1200 * time.Millisecond):
		case <-ctx.Done():
			return SpawnResult{}, ctx.Err()
		}
		return goodResult, nil
	})
	ts := startServer(t, newHandler(sp), func(s *Server) {
		s.ReadTimeout, s.WriteTimeout = 300*time.Millisecond, 300*time.Millisecond
	})
	r, body := ts.post(t, PathPreToolUse, testToken, "", rawPayload("Agent", "LocalClaudeSession", "x"))
	if r.StatusCode != 200 || !strings.Contains(body, "[DO NOT BE ALARMED]") {
		t.Fatalf("slow spawn was cut off: %d %s", r.StatusCode, body)
	}
}

func TestServerHookTimeoutCancelsSpawn(t *testing.T) {
	sp := SpawnerFunc(func(ctx context.Context, r SpawnRequest) (SpawnResult, error) {
		<-ctx.Done()
		return SpawnResult{}, ctx.Err()
	})
	ts := startServer(t, newHandler(sp), func(s *Server) { s.HookTimeout = 200 * time.Millisecond })
	r, body := ts.post(t, PathPreToolUse, testToken, "", rawPayload("Agent", "LocalClaudeSession", "x"))
	if r.StatusCode != 200 || !strings.Contains(body, "spawn_failed") {
		t.Fatalf("%d %s", r.StatusCode, body)
	}
}

func TestServerConcurrent500(t *testing.T) {
	sp := &fakeSpawner{res: goodResult}
	// This test is about concurrency, not timeouts: on a host at load 100 with -race, 500 goroutines
	// can stall longer than the 5 s header deadline, the server then closes a connection the client
	// reuses ("http: server closed idle connection"; seen once in a full sweep, not reproduced in 90
	// reruns), so the deadlines are made generous here.
	ts := startServer(t, newHandler(sp), func(s *Server) {
		s.MaxInflight = 1000
		s.ReadHeaderTimeout, s.ReadTimeout, s.IdleTimeout = time.Minute, time.Minute, time.Minute
	})
	var wg sync.WaitGroup
	var bad atomic.Int32
	var matching atomic.Int32
	for i := 0; i < 500; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var b []byte
			wantDeny := i%5 == 0
			if wantDeny {
				b = rawPayload("Agent", "LocalClaudeSession", fmt.Sprintf("--name w%d\ntask", i))
				matching.Add(1)
			} else if i%2 == 0 {
				b = rawPayload("Bash", "", "")
			} else {
				b = rawPayload("Agent", "general-purpose", "x")
			}
			r, body := ts.post(t, PathPreToolUse, testToken, "", b)
			if r.StatusCode != 200 || (wantDeny && !strings.Contains(body, "[DO NOT BE ALARMED]")) || (!wantDeny && body != "{}") {
				bad.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d of 500 concurrent requests answered wrongly", bad.Load())
	}
	if int32(sp.n()) != matching.Load() {
		t.Fatalf("spawns = %d, want %d", sp.n(), matching.Load())
	}
}

func TestServerRefusesNonLoopback(t *testing.T) {
	for _, a := range []string{"0.0.0.0:0", "192.0.2.1:80", "localhost:80", ":0", "example.com:80", "nope"} {
		if ln, err := ListenLoopback(a); err == nil {
			ln.Close()
			t.Errorf("ListenLoopback(%q) must fail", a)
		}
	}
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Skip("cannot listen on wildcard:", err)
	}
	defer ln.Close()
	s := &Server{Handler: newHandler(nil), Token: []byte(testToken)}
	if err := s.Serve(ln); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("Serve on wildcard: %v", err)
	}
	if err := (&Server{Handler: newHandler(nil), Token: []byte("short")}).Serve(ln); err == nil {
		t.Fatal("short token must be refused")
	}
}

func TestTokenFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "hook.token")

	tok, err := EnsureToken(p)
	if err != nil || len(tok) != 64 {
		t.Fatalf("EnsureToken: %q %v", tok, err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("created with mode %v", st.Mode().Perm())
	}
	again, err := EnsureToken(p)
	if err != nil || !bytes.Equal(again, tok) {
		t.Fatalf("EnsureToken must be stable: %v", err)
	}
	if got, err := LoadToken(p); err != nil || !bytes.Equal(got, tok) {
		t.Fatalf("LoadToken: %v", err)
	}

	for _, mode := range []os.FileMode{0o640, 0o604, 0o644, 0o660, 0o666, 0o610} {
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadToken(p); !errors.Is(err, ErrTokenPerm) {
			t.Errorf("mode %o: want ErrTokenPerm, got %v", mode, err)
		}
		if _, err := EnsureToken(p); !errors.Is(err, ErrTokenPerm) {
			t.Errorf("EnsureToken mode %o: want ErrTokenPerm, got %v", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0o400, 0o600} {
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadToken(p); err != nil {
			t.Errorf("mode %o: %v", mode, err)
		}
	}
	short := filepath.Join(dir, "short")
	os.WriteFile(short, []byte("abc\n"), 0o600)
	if _, err := LoadToken(short); err == nil {
		t.Fatal("short token accepted")
	}
	if _, err := LoadToken(dir); err == nil {
		t.Fatal("directory accepted")
	}
	if _, err := LoadToken(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
}

// --- command-hook client --------------------------------------------------------------

func TestHookCommand(t *testing.T) {
	h := sessionHandler(false, 1)
	h.Spawner = &fakeSpawner{res: goodResult}
	dir := t.TempDir()
	sock := filepath.Join(dir, "admin.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip("unix sockets unavailable:", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go h.ServeAdminConn(context.Background(), c)
		}
	}()
	admin := UnixDialer(sock)

	var out bytes.Buffer
	in := `{"session_id":"fg-session","hook_event_name":"SessionStart","source":"resume"}`
	if err := HookCommand("sessionstart", strings.NewReader(in), &out, admin); err != nil {
		t.Fatal(err)
	}
	want := h.SessionStart(Payload{SessionID: "fg-session", Source: "resume"})
	if strings.TrimSpace(out.String()) != want || !strings.Contains(out.String(), "additionalContext") {
		t.Fatalf("sessionstart output: %s", out.String())
	}

	out.Reset()
	if err := HookCommand("PreToolUse", bytes.NewReader(rawPayload("Agent", "LocalClaudeSession", "x")), &out, admin); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "[DO NOT BE ALARMED]") {
		t.Fatalf("pretooluse output: %s", out.String())
	}

	out.Reset() // not ours: prints nothing
	if err := HookCommand("pretooluse", bytes.NewReader(rawPayload("Bash", "", "")), &out, admin); err != nil || out.Len() != 0 {
		t.Fatalf("not ours: %v %q", err, out.String())
	}

	// Bad input is an error.
	if err := HookCommand("pretooluse", strings.NewReader("not json"), &out, admin); err == nil {
		t.Fatal("bad json accepted")
	}
	if err := HookCommand("pretooluse", strings.NewReader(""), &out, admin); err == nil {
		t.Fatal("empty stdin accepted")
	}
	if err := HookCommand("bogus", strings.NewReader("{}"), &out, admin); err == nil {
		t.Fatal("bogus event accepted")
	}

	// Daemon down: nothing printed, nil error.
	out.Reset()
	down := UnixDialer(filepath.Join(dir, "gone.sock"))
	for _, ev := range []string{"sessionstart", "pretooluse"} {
		if err := HookCommand(ev, bytes.NewReader(rawPayload("Agent", "LocalClaudeSession", "x")), &out, down); err != nil || out.Len() != 0 {
			t.Fatalf("daemon down (%s): %v %q", ev, err, out.String())
		}
	}
	if err := HookCommand("sessionstart", strings.NewReader("{}"), &out, nil); err != nil || out.Len() != 0 {
		t.Fatalf("nil dialer: %v %q", err, out.String())
	}
	// A daemon that accepts and hangs up is treated as down.
	hup, hupSrv := net.Pipe()
	hupSrv.Close()
	if err := HookCommand("sessionstart", strings.NewReader("{}"), &out, DialerFunc(func(context.Context) (net.Conn, error) { return hup, nil })); err != nil || out.Len() != 0 {
		t.Fatalf("hangup: %v %q", err, out.String())
	}
}

// --- latency -------------------------------------------------------------------------

func percentile(d []time.Duration, p float64) time.Duration {
	return d[int(float64(len(d)-1)*p)]
}

// measureNonMatching sends n sequential non-matching PreToolUse hooks over one keep-alive
// connection to a real loopback listener, like Claude Code does, and returns sorted latencies.
func measureNonMatching(t testing.TB, n int) []time.Duration {
	ts := startServer(t, newHandler(&fakeSpawner{res: goodResult}), nil)
	body := rawPayload("Agent", "general-purpose", "reply PONG")
	do := func() time.Duration {
		req, _ := http.NewRequest("POST", ts.base+PathPreToolUse, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		t0 := time.Now()
		resp, err := ts.cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		d := time.Since(t0)
		if string(b) != "{}" {
			t.Fatalf("answer %q", b)
		}
		return d
	}
	for i := 0; i < 200; i++ { // warm up
		do()
	}
	lat := make([]time.Duration, n)
	for i := range lat {
		lat[i] = do()
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	return lat
}

// TestLatencyNonMatching logs p50/p99 over 5,000 requests for a call that is not ours. There is no
// target to assert; the figure swings with the host's load.
func TestLatencyNonMatching(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	lat := measureNonMatching(t, 5000)
	p50, p99, p999, max := percentile(lat, .50), percentile(lat, .99), percentile(lat, .999), lat[len(lat)-1]
	t.Logf("non-matching hook, 5000 sequential requests, keep-alive loopback: p50=%v p99=%v p99.9=%v max=%v", p50, p99, p999, max)
}

func BenchmarkNonMatching(b *testing.B) {
	ts := startServer(b, newHandler(nil), nil)
	body := rawPayload("Agent", "general-purpose", "x")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req, _ := http.NewRequest("POST", ts.base+PathPreToolUse, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testToken)
		resp, err := ts.cl.Do(req)
		if err != nil {
			b.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

func BenchmarkPreToolUseHandlerOnly(b *testing.B) {
	h := newHandler(nil)
	p := agentPayload("general-purpose", "x")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if h.PreToolUse(context.Background(), p) != "" {
			b.Fatal("answered")
		}
	}
}

func cpuNow() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// rawClient sends a prebuilt request on one keep-alive connection and reads the whole reply
// with as little work as possible, so that what a benchmark measures is the server.
type rawClient struct {
	c   net.Conn
	req []byte
	br  *bufio.Reader
}

func newRawClient(tb testing.TB, port int, token string, body []byte) *rawClient {
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { c.Close() })
	req := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: 127.0.0.1:%d\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		PathPreToolUse, port, token, len(body), body)
	return &rawClient{c: c, req: []byte(req), br: bufio.NewReaderSize(c, 4096)}
}

func (r *rawClient) do(tb testing.TB) {
	if _, err := r.c.Write(r.req); err != nil {
		tb.Fatal(err)
	}
	cl := -1
	for {
		l, err := r.br.ReadSlice('\n')
		if err != nil {
			tb.Fatal(err)
		}
		if len(l) == 2 {
			break
		}
		if bytes.HasPrefix(l, []byte("Content-Length: ")) {
			cl, _ = strconv.Atoi(strings.TrimSpace(string(l[16:])))
		}
	}
	if cl < 0 {
		tb.Fatal("no content-length")
	}
	if _, err := r.br.Discard(cl); err != nil {
		tb.Fatal(err)
	}
}

// BenchmarkServerRaw is the server's own cost for one non-matching call: a raw client
// writes one request and reads one reply on a keep-alive connection, so cpu-ns/op (process
// CPU time per call, client included but minimal) and allocs/op are mostly the server's.
// p50-ns and p99-ns are latency percentiles over the b.N calls.
func BenchmarkServerRaw(b *testing.B) {
	ts := startServer(b, newHandler(nil), nil)
	rc := newRawClient(b, ts.port, testToken, rawPayload("Agent", "general-purpose", "x"))
	for i := 0; i < 500; i++ {
		rc.do(b)
	}
	ds := make([]time.Duration, 0, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	c0 := cpuNow()
	for i := 0; i < b.N; i++ {
		t0 := time.Now()
		rc.do(b)
		ds = append(ds, time.Since(t0))
	}
	b.ReportMetric(float64((cpuNow()-c0).Nanoseconds())/float64(b.N), "cpu-ns/op")
	b.StopTimer()
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	b.ReportMetric(float64(ds[len(ds)/2].Nanoseconds()), "p50-ns")
	b.ReportMetric(float64(ds[len(ds)*99/100].Nanoseconds()), "p99-ns")
}

// BenchmarkDecodePayload is the JSON decode of one non-matching payload.
func BenchmarkDecodePayload(b *testing.B) {
	body := rawPayload("Agent", "general-purpose", "x")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := DecodePayload(body); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkServerRawFloor is BenchmarkServerRaw against a net/http server whose handler only
// writes "{}": what the standard library alone costs, so the difference is RSAP's share.
func BenchmarkServerRawFloor(b *testing.B) {
	ln, err := ListenLoopback("127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
	})}
	go srv.Serve(ln)
	b.Cleanup(func() { srv.Close() })
	rc := newRawClient(b, ln.Addr().(*net.TCPAddr).Port, testToken, rawPayload("Agent", "general-purpose", "x"))
	for i := 0; i < 500; i++ {
		rc.do(b)
	}
	b.ReportAllocs()
	b.ResetTimer()
	c0 := cpuNow()
	for i := 0; i < b.N; i++ {
		rc.do(b)
	}
	b.ReportMetric(float64((cpuNow()-c0).Nanoseconds())/float64(b.N), "cpu-ns/op")
}

func BenchmarkValidPlusMayMatch(b *testing.B) {
	body := rawPayload("Agent", "general-purpose", "x")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if !json.Valid(body) || mayMatch(body) {
			b.Fatal("unexpected")
		}
	}
}

// mayMatch must never say "no" for a body that Matches would accept, and the server must
// still answer non-JSON with 400, unknown paths with 404 and chunked bodies correctly.
func TestMayMatchNeverMissesAndServerEdges(t *testing.T) {
	for _, st := range []string{"LocalClaudeSession", "local", "Local", "REMOTE", "remoteclaudesession", "remotesession", "plugin:local", " local ", "RemoteClaudeSession"} {
		body := rawPayload("Agent", st, "x")
		p, _ := DecodePayload(body)
		if Matches(p) && !mayMatch(body) {
			t.Errorf("mayMatch missed %q", st)
		}
	}
	esc := []byte(`{"hook_event_name":"PreToolUse","tool_name":"Agent","tool_input":{"subagent_type":"\u004cocal"}}`)
	if p, _ := DecodePayload(esc); !Matches(p) || !mayMatch(esc) {
		t.Error("JSON-escaped subagent_type")
	}
	for _, st := range []string{"general-purpose", "Explore", ""} {
		if mayMatch(rawPayload("Agent", st, "x")) {
			t.Errorf("mayMatch true for %q (harmless, but the shortcut would never fire)", st)
		}
	}

	ts := startServer(t, newHandler(&fakeSpawner{res: goodResult}), nil)
	if r, body := ts.post(t, PathPreToolUse, testToken, "", []byte("not json")); r.StatusCode != 400 {
		t.Errorf("non-JSON: %d %s", r.StatusCode, body)
	}
	if r, _ := ts.post(t, "/v2/hook/nope", testToken, "", []byte("{}")); r.StatusCode != 404 {
		t.Errorf("unknown path: %d", r.StatusCode)
	}
	// no Content-Length (chunked) takes the io.ReadAll path
	req, _ := http.NewRequest("POST", ts.base+PathPreToolUse, io.NopCloser(bytes.NewReader(rawPayload("Agent", "local", "x"))))
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := ts.cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "[DO NOT BE ALARMED]") {
		t.Errorf("chunked matching call: %s", b)
	}
}
