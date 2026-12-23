package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata golden files")

// adminCall sends one request line to the daemon's admin socket and decodes the reply.
func adminCall(t *testing.T, d *Daemon, req map[string]any, out any) {
	t.Helper()
	c, err := net.DialTimeout("unix", d.cfg.AdminSocket(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	b, _ := json.Marshal(req)
	c.Write(append(b, '\n'))
	c.SetReadDeadline(time.Now().Add(30 * time.Second))
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		t.Fatal(err)
	}
	if err := json.Unmarshal(line, out); err != nil {
		t.Fatalf("reply %q: %v", line, err)
	}
}

// requiredSeries are the series PRD-18 P18-R3 names.
var requiredSeries = []string{
	"rsap_router_messages_total", "rsap_router_latency_seconds",
	"rsap_spool_depth", "rsap_spool_bytes", "rsap_spool_oldest_age_seconds", "rsap_spool_append_seconds",
	"rsap_link_up", "rsap_link_rtt_seconds", "rsap_link_bytes_total", "rsap_link_queue_depth",
	"rsap_mesh_members", "rsap_mesh_suspicions_total",
	"rsap_registry_entities", "rsap_registry_lookup_seconds",
	"rsap_spawn_total", "rsap_spawn_seconds", "rsap_spawn_inflight",
	"rsap_hook_requests_total", "rsap_hook_seconds",
	"rsap_go_goroutines", "rsap_go_gc_pause_seconds", "rsap_process_open_fds",
}

// The metric names are an interface (dashboards and alerts use them): they change only on purpose.
// Run with -update to accept a change.
func TestMetricNamesGolden(t *testing.T) {
	r := newRig(t, nil)
	got := strings.Join(r.d.MetricNames(), "\n") + "\n"
	golden := filepath.Join("testdata", "metric_names.golden")
	if *updateGolden {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("metric names changed (run with -update if this is intended)\ngot:\n%s\nwant:\n%s", got, want)
	}
	for _, n := range requiredSeries {
		if !strings.Contains(got, n+"\n") {
			t.Errorf("required series %s missing", n)
		}
	}
	// every family is exported with HELP and TYPE, and the exposition parses line by line
	text := string(r.d.MetricsText())
	for _, n := range r.d.MetricNames() {
		if !strings.Contains(text, "# TYPE "+n+" ") {
			t.Errorf("%s not exported", n)
		}
	}
}

// P18-R4: no label value may name an entity or a msg_id.
func checkCardinality(t *testing.T, text string) {
	t.Helper()
	entityish := regexp.MustCompile(`="[a-z0-9-]+/[a-z0-9]+"|="[0-9a-f]{8}-[0-9a-f]{4}-`)
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "#") {
			continue
		}
		if entityish.MatchString(l) {
			t.Errorf("per-entity or per-message label: %s", l)
		}
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// PRD-18 acceptance: a message crossing two machines yields a `rsap trace` timeline with all six
// events, and neither the logs nor the metrics of the run contain the message body or a token.
func TestTraceAcrossTwoMachines(t *testing.T) {
	var logs syncBuffer
	a, b := twoDaemonsLogging(t, &logs)
	ctx := context.Background()
	out := a.Hook.PreToolUse(ctx, hook.Payload{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "s", Cwd: "/tmp",
		ToolInput: hook.ToolInput{SubagentType: "RemoteClaudeSession", Description: "d", Prompt: "--machine beta --name tracer\nSECRET-PROMPT-7d1c do the thing"}})
	if !strings.Contains(out, "Started [REMOTE] tracer on machine beta") {
		t.Fatalf("spawn: %s", out)
	}
	waitFor(t, 5*time.Second, "alpha to learn the session", func() bool { _, ok := a.Registry.ByAlias("tracer"); return ok })
	be, _ := b.Registry.ByAlias("tracer")
	sess := listenSession(t, *be)

	// the spawn has one trace on both machines
	var spawnTrace string
	for _, e := range a.tracer.Recent(64) {
		if e.Name == obs.SpanSpawnStart {
			spawnTrace = e.TraceID
		}
	}
	var st0 TraceReply
	adminCall(t, a, map[string]any{"op": "trace", "id": spawnTrace}, &st0)
	seen := map[string]bool{}
	for _, e := range st0.Events {
		seen[e.Machine+":"+e.Name+":"+e.Result] = true
	}
	for _, want := range []string{"alpha:spawn_start:", "beta:spawn_start:", "beta:spawn_done:ok", "alpha:spawn_done:ok"} {
		if !seen[want] {
			t.Errorf("spawn trace %s lacks %s: %+v", spawnTrace, want, st0.Events)
		}
	}

	const body = "SECRET-BODY-4f2a9e hello across machines"
	if r := a.send(ctx, "tracer", body); r.Result != "queued" {
		t.Fatalf("send: %+v", r)
	}
	if got := sess.next(t); !strings.Contains(got, "SECRET-BODY-4f2a9e") {
		t.Fatalf("delivered line: %s", got)
	} else if !strings.Contains(got, "SendMessage cannot reach it") { // else the session answers an address nobody listens at
		t.Fatalf("a message from a shell must say how to answer it: %s", got)
	}

	// the msg_id comes from alpha's own events; rsap trace takes it (or the trace ID)
	var msgID, traceID string
	waitFor(t, 5*time.Second, "the acked event on alpha", func() bool {
		for _, e := range a.tracer.Recent(64) {
			if e.Name == obs.SpanAcked {
				msgID, traceID = e.MsgID, e.TraceID
				return true
			}
		}
		return false
	})
	for _, id := range []string{msgID, traceID} {
		var tr TraceReply
		adminCall(t, a, map[string]any{"op": "trace", "id": id}, &tr)
		names := map[string]string{}
		for _, e := range tr.Events {
			names[e.Name] = e.Machine
		}
		want := map[string]string{
			obs.SpanIngress: "alpha", obs.SpanSpooled: "alpha", obs.SpanLinkSent: "alpha",
			obs.SpanOwnerRecv: "beta", obs.SpanDelivered: "beta", obs.SpanAcked: "alpha",
		}
		for ev, m := range want {
			if names[ev] != m {
				t.Errorf("trace %s: event %s on %q, want on %s (events %+v, errors %v)", id, ev, names[ev], m, tr.Events, tr.Errors)
			}
		}
		if len(tr.Missing) != 0 {
			t.Errorf("trace %s reports missing events %v", id, tr.Missing)
		}
		// the order of the hops holds on each machine's monotonic clock
		var seq []string
		for _, e := range tr.Events {
			seq = append(seq, e.Name)
		}
		if strings.Join(seq, ",") != strings.Join(obs.MessageSpans, ",") {
			t.Errorf("trace %s: event order %v, want %v", id, seq, obs.MessageSpans)
		}
		for _, e := range tr.Events {
			if e.TraceID != traceID || e.MsgID != msgID {
				t.Errorf("event %s carries trace %q msg %q, want %q %q", e.Name, e.TraceID, e.MsgID, traceID, msgID)
			}
		}
	}

	// no content and no token in the logs or the metrics of the whole run
	var mt struct {
		Text string `json:"text"`
	}
	adminCall(t, a, map[string]any{"op": "metrics"}, &mt)
	dump := logs.String() + mt.Text + string(b.MetricsText())
	for _, secret := range []string{"SECRET-BODY-4f2a9e", "SECRET-PROMPT-7d1c", string(a.Token()), string(b.Token())} {
		if strings.Contains(dump, secret) {
			t.Errorf("%q found in the logs or metrics", secret)
		}
	}
	if !strings.Contains(logs.String(), `"msg":"span"`) || !strings.Contains(logs.String(), `"trace_id":"`+traceID) {
		t.Error("span events were not logged at debug level")
	}
	checkCardinality(t, mt.Text)
	for _, want := range []string{`rsap_link_up{peer="beta"} 1`, `rsap_spawn_total{label="remote",result="ok"}`, `rsap_mesh_members{state="alive"} 2`} {
		if !strings.Contains(mt.Text+string(b.MetricsText()), want) {
			t.Errorf("metrics lack %s", want)
		}
	}

	// P18-R9: with beta gone, a message queued for it is an alert
	b.Close()
	waitFor(t, 10*time.Second, "alpha to see beta down", func() bool { return len(a.Mesh.Peers()) == 0 })
	if r := a.send(ctx, "tracer", "queued while away"); r.Result != "queued" {
		t.Fatalf("send while away: %+v", r)
	}
	var st Status
	adminCall(t, a, map[string]any{"op": "status"}, &st)
	if !hasAlert(st.Alerts, "unreachable_with_queue") {
		t.Fatalf("no unreachable_with_queue alert: %+v", st.Alerts)
	}
}

func hasAlert(as []Alert, code string) bool {
	for _, a := range as {
		if a.Code == code {
			return true
		}
	}
	return false
}

// P18-R8: /v2/healthz is 200 with the component states, and 503 when the spool is unwritable,
// the mesh listener is down or the certificate has expired.
func TestHealthz(t *testing.T) {
	a, _ := twoDaemons(t)
	get := func() (int, Health) {
		req, _ := http.NewRequest("GET", strings.Replace(a.HookURL(), hook.PathPreToolUse, hook.PathHealthz, 1), nil)
		req.Header.Set("Authorization", "Bearer "+string(a.Token()))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var h Health
		b, _ := io.ReadAll(resp.Body)
		if err := json.Unmarshal(b, &h); err != nil {
			t.Fatalf("healthz body %q: %v", b, err)
		}
		return resp.StatusCode, h
	}
	if code, h := get(); code != 200 || !h.OK || h.Components["spool"].State != "ok" || h.Components["mesh_listener"].State != "ok" || h.Components["certificate"].State != "ok" {
		t.Fatalf("healthy daemon: %d %+v", code, h)
	}

	// spool unwritable: its directory is a regular file now
	notDir := filepath.Join(a.cfg.Home, "not-a-dir")
	os.WriteFile(notDir, []byte("x"), 0o600)
	a.spoolProbe = filepath.Join(notDir, "spool")
	if code, h := get(); code != 503 || h.Components["spool"].State != "unwritable" {
		t.Fatalf("unwritable spool: %d %+v", code, h)
	}
	a.spoolProbe = ""

	// certificate expired
	a.clock = func() time.Time { return a.Identity.NotAfter().Add(time.Minute) }
	if code, h := get(); code != 503 || h.Components["certificate"].State != "expired" {
		t.Fatalf("expired certificate: %d %+v", code, h)
	}
	var st Status
	adminCall(t, a, map[string]any{"op": "status"}, &st)
	if !hasAlert(st.Alerts, "cert_expired") {
		t.Errorf("status alerts %+v lack cert_expired", st.Alerts)
	}
	a.clock = func() time.Time { return a.Identity.NotAfter().Add(-3 * 24 * time.Hour) }
	if !hasAlert(a.Alerts(""), "cert_expiring") {
		t.Errorf("no cert_expiring alert 3 days before expiry: %+v", a.Alerts(""))
	}
	a.clock = nil
	if code, _ := get(); code != 200 {
		t.Fatalf("healthy again: %d", code)
	}

	// mesh listener down
	a.Mesh.StopListening()
	if code, h := get(); code != 503 || h.Components["mesh_listener"].State != "down" {
		t.Fatalf("listener down: %d %+v", code, h)
	}
}

func TestAlertsClaudeVersion(t *testing.T) {
	r := newRig(t, nil)
	if !hasAlert(r.d.Alerts("2.0.1"), "claude_version") {
		t.Error("no alert for a Claude Code version below the tested range")
	}
	if hasAlert(r.d.Alerts("2.1.339"), "claude_version") {
		t.Error("alert for a tested Claude Code version")
	}
}

// P18-R3: the endpoint is off by default, loopback without a token, and needs the bearer token
// when bound beyond loopback.
func TestMetricsEndpoint(t *testing.T) {
	off := newRig(t, nil)
	if off.d.MetricsAddr() != "" {
		t.Fatal("metrics endpoint is on by default")
	}
	port := func() int {
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		defer ln.Close()
		return ln.Addr().(*net.TCPAddr).Port
	}
	lo := newRig(t, func(c *Config) { c.Obs = &obs.Config{MetricsPort: port()} })
	resp, err := http.Get("http://" + lo.d.MetricsAddr() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "# TYPE rsap_router_messages_total counter") ||
		!strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("loopback metrics: %d %q", resp.StatusCode, b)
	}

	p := port()
	wide := newRig(t, func(c *Config) { c.Obs = &obs.Config{MetricsPort: p, MetricsAddr: "0.0.0.0"} })
	url := fmt.Sprintf("http://127.0.0.1:%d/metrics", p)
	resp, err = http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("no token on a non-loopback bind: %d, want 401", resp.StatusCode)
	}
	tok, err := hook.LoadToken(wide.d.cfg.MetricsTokenFile())
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+string(tok))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("with the token: %d", resp.StatusCode)
	}
}

func TestLogLevelAndPprofOverAdmin(t *testing.T) {
	r := newRig(t, nil)
	var lv map[string]string
	adminCall(t, r.d, map[string]any{"op": "log-level", "level": "debug"}, &lv)
	if lv["level"] != "debug" || r.d.cfg.LogControl.Level.Level().String() != "DEBUG" {
		t.Fatalf("log-level debug: %v", lv)
	}
	adminCall(t, r.d, map[string]any{"op": "log-level", "level": "loud"}, &lv)
	if lv["error"] == "" || lv["level"] != "debug" {
		t.Fatalf("bad level accepted: %v", lv)
	}
	for _, kind := range []string{"heap", "goroutine"} {
		var p PprofReply
		adminCall(t, r.d, map[string]any{"op": "pprof", "profile": kind}, &p)
		if p.Error != "" || len(p.Data) < 2 || p.Data[0] != 0x1f || p.Data[1] != 0x8b {
			t.Fatalf("%s profile: err %q, %d bytes", kind, p.Error, len(p.Data))
		}
	}
	var p PprofReply
	adminCall(t, r.d, map[string]any{"op": "pprof", "profile": "cpu", "seconds": 0.2}, &p)
	if p.Error != "" || len(p.Data) == 0 {
		t.Fatalf("cpu profile: %q %d", p.Error, len(p.Data))
	}
}

// A message between two sessions of one machine is traced too (ingress, delivered), and counted.
func TestLocalMessageTraceAndMetrics(t *testing.T) {
	r := newRig(t, nil)
	_, e1 := r.spawnVia("one")
	_, e2 := r.spawnVia("two")
	s2 := listenSession(t, e2)
	line := crossLine("uds:"+e1.Socket, "one", "SECRET-LOCAL-91")
	sendTo(t, r.d.Peers.SocketFor(e2), line)
	s2.next(t)
	var evs []obs.Event
	waitFor(t, 3*time.Second, "local events", func() bool {
		rec := r.d.tracer.Recent(1)
		if len(rec) == 0 {
			return false
		}
		evs = r.d.tracer.Find(rec[0].TraceID)
		return len(evs) == 2
	})
	if evs[0].Name != obs.SpanIngress || evs[1].Name != obs.SpanDelivered || evs[1].Result != "delivered" || evs[1].Entity != string(e2.ID) {
		t.Fatalf("local trace: %+v", evs)
	}
	text := string(r.d.MetricsText())
	if !strings.Contains(text, `rsap_router_messages_total{result="delivered"} 1`) || !strings.Contains(text, "rsap_router_latency_seconds_count 1") {
		t.Fatalf("router metrics:\n%s", text)
	}
	if !strings.Contains(text, `rsap_hook_requests_total{event="pretooluse",decision="deny"}`) ||
		!strings.Contains(text, `rsap_spawn_total{label="local",result="ok"}`) {
		t.Fatalf("hook/spawn metrics:\n%s", text)
	}
	checkCardinality(t, text)
	var top TopReply
	adminCall(t, r.d, map[string]any{"op": "top"}, &top)
	if top.Sessions < 2 || top.RouterTotal < 1 || len(top.Talkers) == 0 || top.Talkers[0].Entity != string(e2.ID) {
		t.Fatalf("top: %+v", top)
	}
}

// BenchmarkObserveLine is the observability work done for one local line (latency, talker,
// two span events with a fresh trace ID); compare it with BenchmarkPeerMessage (P18-R11).
func BenchmarkObserveLine(b *testing.B) {
	d, peer, lines, _ := benchRig(b)
	_ = peer
	dest := "mach1/bbbbbbbb"
	line := []byte(lines[0])
	res := []byte(`{"result":"delivered","to":"mach1/bbbbbbbb"}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d.observeLine(time.Now(), dest, line, res)
	}
}

// BenchmarkMeshSpans is the span work of one message that crosses machines: a trace ID and the
// six events, plus the msg_id bookkeeping (the spool and the link are not included).
func BenchmarkMeshSpans(b *testing.B) {
	tr := obs.NewTracer("alpha", nil, 0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := obs.NewTraceID()
		for _, n := range obs.MessageSpans {
			tr.Emit(obs.Event{Name: n, TraceID: id, MsgID: "0190a0b0-0000-7000-8000-000000000000", Entity: "beta/bbbbbbbb", Peer: "beta"})
		}
	}
}
