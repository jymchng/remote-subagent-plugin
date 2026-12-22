package daemon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/discover"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/inventory"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// Observability of the daemon (PRD-18): the per-daemon metric families, the metrics endpoint,
// health, alerts, trace collection across machines, the `rsap top` snapshot and pprof.

// MetricsTokenFile is the bearer token a metrics endpoint bound beyond loopback requires.
func (c Config) MetricsTokenFile() string { return filepath.Join(c.Home, "metrics.token") }

// initObs builds the tracer and the per-daemon metric families. Called from New.
func (d *Daemon) initObs() {
	if d.cfg.LogControl == nil {
		d.cfg.LogControl = &obs.LogControl{}
	}
	d.tracer = obs.NewTracer(d.cfg.Machine, d.log, 0)
	d.metrics = obs.NewRegistry()
	d.routerLatency = d.metrics.NewHistogram("rsap_router_latency_seconds",
		"Time from a line reaching the daemon (peer socket or mesh) to the router's result: delivered into the session, or queued for another machine.")
	d.talkers = newTalkers(4096)
	r := d.metrics
	obs.RegisterRuntime(r)
	r.CounterFunc("rsap_router_messages_total", "Lines the router finished, by result.", []string{"result"}, func(e obs.Emit) {
		if d.Router == nil {
			return
		}
		s := d.Router.Stats()
		e(float64(s.Delivered), "delivered")
		e(float64(s.Queued), "queued")
		e(float64(s.UnknownDestination), "unknown_destination")
		e(float64(s.Unreachable), "unreachable")
		e(float64(s.TooLarge), "too_large")
		e(float64(s.Busy), "busy")
		e(float64(s.LoopDetected), "loop_detected")
		e(float64(s.Malformed), "malformed")
	})
	r.GaugeFunc("rsap_spool_depth", "Messages waiting in the outbound spool.", nil, func(e obs.Emit) {
		e(float64(d.spoolSummary().depth))
	})
	r.GaugeFunc("rsap_spool_bytes", "Bytes stored in the outbound spool.", nil, func(e obs.Emit) {
		e(float64(d.spoolSummary().bytes))
	})
	r.GaugeFunc("rsap_spool_oldest_age_seconds", "Age of the oldest message in the outbound spool (0 when empty).", nil, func(e obs.Emit) {
		e(d.spoolSummary().oldest.Seconds())
	})
	r.GaugeFunc("rsap_link_up", "1 when the link to the machine is up, 0 when it is down.", []string{"peer"}, func(e obs.Emit) {
		if d.Mesh == nil {
			return
		}
		for _, m := range d.Mesh.Machines() {
			if m.Self {
				continue
			}
			v := 0.0
			if m.Up {
				v = 1
			}
			e(v, m.Name)
		}
	})
	r.GaugeFunc("rsap_link_rtt_seconds", "Last direct probe round trip to the machine.", []string{"peer"}, func(e obs.Emit) {
		if d.Mesh == nil {
			return
		}
		for _, p := range d.Mesh.Peers() {
			if rtt := d.Mesh.RTT(p); rtt > 0 {
				e(rtt.Seconds(), p)
			}
		}
	})
	r.CounterFunc("rsap_link_bytes_total", "Bytes on the mesh links, by direction (present when the link layer counts bytes).", []string{"direction"}, func(e obs.Emit) {
		if d.Mesh == nil {
			return
		}
		_, _, bi, bo, ok := d.Mesh.LinkTraffic()
		if ok {
			e(float64(bi), "in")
			e(float64(bo), "out")
		}
	})
	r.CounterFunc("rsap_link_frames_total", "Frames on the mesh links, by direction.", []string{"direction"}, func(e obs.Emit) {
		if d.Mesh == nil {
			return
		}
		fi, fo, _, _, _ := d.Mesh.LinkTraffic()
		e(float64(fi), "in")
		e(float64(fo), "out")
	})
	r.GaugeFunc("rsap_link_queue_depth", "Frames waiting to be written on the mesh links, by traffic class.", []string{"class"}, func(e obs.Emit) {
		if d.Mesh == nil {
			return
		}
		q := d.Mesh.LinkQueues()
		for c := meshproto.Class(0); c < meshproto.NumClasses; c++ {
			e(float64(q[c]), c.String())
		}
	})
	r.GaugeFunc("rsap_mesh_members", "Machines this one knows, by SWIM state (itself included).", []string{"state"}, func(e obs.Emit) {
		if d.Mesh == nil {
			e(1, meshproto.MemberAlive)
			return
		}
		mc := d.Mesh.MemberCounts()
		for _, s := range []string{meshproto.MemberAlive, meshproto.MemberSuspect, meshproto.MemberDead, meshproto.MemberLeft} {
			e(float64(mc[s]), s)
		}
	})
	r.CounterFunc("rsap_mesh_suspicions_total", "Times this machine suspected a member after a failed probe.", nil, func(e obs.Emit) {
		if d.Mesh != nil {
			e(float64(d.Mesh.Suspicions()))
			return
		}
		e(0)
	})
	r.CounterFunc("rsap_mesh_deliveries_total", "Messages the owner acknowledged, by result.", []string{"result"}, func(e obs.Emit) {
		if d.Mesh == nil {
			return
		}
		st := d.Mesh.Stats()
		e(float64(st.Delivered.Load()-st.Duplicates.Load()), "delivered")
		e(float64(st.Duplicates.Load()), "duplicate")
	})
	r.CounterFunc("rsap_mesh_retries_total", "Delivery rounds toward a machine that made no progress.", nil, func(e obs.Emit) {
		if d.Mesh != nil {
			e(float64(d.Mesh.Stats().Retries.Load()))
			return
		}
		e(0)
	})
	r.CounterFunc("rsap_otel_spans_total", "Span events sent to otel.endpoint, by result (exported, failed, dropped).", []string{"result"}, func(e obs.Emit) {
		if d.otel == nil {
			return
		}
		e(float64(d.otel.Exported.Load()), "exported")
		e(float64(d.otel.Failed.Load()), "failed")
		e(float64(d.otel.Dropped.Load()), "dropped")
	})
	r.GaugeFunc("rsap_registry_entities", "Sessions in the registry, by role and status.", []string{"role", "status"}, func(e obs.Emit) {
		type k struct{ r, s string }
		n := map[k]int{}
		for _, x := range d.Registry.Snapshot().All() {
			n[k{string(x.Role), string(x.Status)}]++
		}
		keys := make([]k, 0, len(n))
		for kk := range n {
			keys = append(keys, kk)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i].r+keys[i].s < keys[j].r+keys[j].s })
		for _, kk := range keys {
			e(float64(n[kk]), kk.r, kk.s)
		}
	})
}

type spoolSum struct {
	depth  int
	bytes  int64
	oldest time.Duration
}

func (d *Daemon) spoolSummary() spoolSum {
	if d.Spool == nil {
		return spoolSum{}
	}
	st := d.Spool.Stats()
	s := spoolSum{depth: st.TotalDepth, bytes: st.TotalBytes}
	for _, ds := range st.Dests {
		if ds.OldestAge > s.oldest {
			s.oldest = ds.OldestAge
		}
	}
	return s
}

// MetricsText is the Prometheus exposition of this daemon (process-wide and per-daemon families).
func (d *Daemon) MetricsText() []byte {
	var b bytes.Buffer
	_ = obs.WriteText(&b, obs.Default, d.metrics)
	return b.Bytes()
}

// MetricNames lists every metric family this daemon exports (the golden test compares it).
func (d *Daemon) MetricNames() []string {
	names := append(obs.Default.Names(), d.metrics.Names()...)
	sort.Strings(names)
	return names
}

// ---------------------------------------------------------------- metrics endpoint

// startMetrics serves /metrics when config.json enables it (P18-R3): loopback by default; a
// bearer token (RSAP_HOME/metrics.token) is required on any other address.
func (d *Daemon) startMetrics() error {
	c := d.cfg.Obs
	if c.MetricsPort == 0 {
		return nil
	}
	host := c.MetricsAddr
	if host == "" {
		host = "127.0.0.1"
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("metrics_addr %q is not an IP address", host)
	}
	var token []byte
	if !ip.IsLoopback() {
		t, err := hook.EnsureToken(d.cfg.MetricsTokenFile())
		if err != nil {
			return fmt.Errorf("metrics token: %w", err)
		}
		token = t
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(c.MetricsPort)))
	if err != nil {
		return fmt.Errorf("metrics listener: %w", err)
	}
	d.metricsLn = ln
	d.metricsSrv = &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { d.serveMetricsHTTP(w, r, token) }),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second,
		MaxHeaderBytes: 8 << 10,
	}
	d.goRun(func() { _ = d.metricsSrv.Serve(ln) })
	d.log.Info("metrics endpoint listening", "component", "obs", "addr", ln.Addr().String(), "bearer", token != nil)
	return nil
}

// startOTel exports span events to otel.endpoint when config.json names one (off by default).
func (d *Daemon) startOTel(ctx context.Context) error {
	ep := d.cfg.Obs.OTel.Endpoint
	if ep == "" {
		return nil
	}
	x, err := obs.NewOTLP(ep, d.cfg.Machine, d.log)
	if err != nil {
		return err
	}
	d.otel = x
	d.tracer.SetSink(x.Push)
	d.goRun(func() { x.Run(ctx) })
	d.log.Info("exporting span events", "component", "otel", "endpoint", ep)
	return nil
}

// MetricsAddr is the bound metrics address ("" when the endpoint is off).
func (d *Daemon) MetricsAddr() string {
	if d.metricsLn == nil {
		return ""
	}
	return d.metricsLn.Addr().String()
}

func (d *Daemon) serveMetricsHTTP(w http.ResponseWriter, r *http.Request, token []byte) {
	if token != nil {
		const prefix = "Bearer "
		got := r.Header.Get("Authorization")
		if !(len(got) > len(prefix) && strings.EqualFold(got[:len(prefix)], prefix) &&
			subtle.ConstantTimeCompare([]byte(got[len(prefix):]), token) == 1) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="rsap-metrics"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	if r.URL.Path != "/metrics" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write(d.MetricsText())
}

// ---------------------------------------------------------------- health (P18-R8)

// Component is one part of the daemon in a health answer.
type Component struct {
	OK     bool   `json:"ok"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

// Health is the body of GET /v2/healthz and of `rsap status --health`.
type Health struct {
	OK         bool                 `json:"ok"`
	Machine    string               `json:"machine"`
	Components map[string]Component `json:"components"`
}

// Health checks the components the daemon cannot work without. In a mesh: the spool must be
// writable, the mesh listener must accept connections and the certificate must not be expired.
func (d *Daemon) Health() Health {
	h := Health{OK: true, Machine: d.cfg.Machine, Components: map[string]Component{
		"admin": {OK: true, State: "ok"}, "hook": {OK: true, State: "ok"},
	}}
	set := func(name string, c Component) {
		h.Components[name] = c
		if !c.OK {
			h.OK = false
		}
	}
	if d.Mesh == nil {
		h.Components["mesh"] = Component{OK: true, State: "not_in_mesh"}
		return h
	}
	if err := probeWritable(d.spoolProbeDir()); err != nil {
		set("spool", Component{State: "unwritable", Detail: err.Error()})
	} else {
		set("spool", Component{OK: true, State: "ok"})
	}
	if d.Mesh.ListenerUp() {
		set("mesh_listener", Component{OK: true, State: "ok", Detail: d.Mesh.ListenAddr()})
	} else {
		set("mesh_listener", Component{State: "down", Detail: "the mesh listener does not accept connections"})
	}
	ends := d.Identity.NotAfter()
	if d.now().After(ends) {
		set("certificate", Component{State: "expired", Detail: "expired " + ends.UTC().Format(time.RFC3339)})
	} else {
		set("certificate", Component{OK: true, State: "ok", Detail: "expires " + ends.UTC().Format(time.RFC3339)})
	}
	return h
}

func (d *Daemon) now() time.Time {
	if d.clock != nil {
		return d.clock()
	}
	return time.Now()
}

func (d *Daemon) spoolProbeDir() string {
	if d.spoolProbe != "" {
		return d.spoolProbe
	}
	return d.cfg.SpoolDir()
}

// probeWritable creates, syncs and removes a small file in dir.
func probeWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".health-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_, werr := f.Write([]byte{'1'})
	serr := f.Sync()
	cerr := f.Close()
	_ = os.Remove(name)
	return errors.Join(werr, serr, cerr)
}

func (d *Daemon) healthJSON() (bool, []byte) {
	h := d.Health()
	b, _ := json.Marshal(h)
	return h.OK, b
}

// ---------------------------------------------------------------- alerts (P18-R9)

// Alert is a condition `rsap status` flags.
type Alert struct {
	Code     string `json:"code"`
	Severity string `json:"severity"` // warning | critical
	Message  string `json:"message"`
}

// Alert thresholds (PRD-18 P18-R9).
const (
	AlertCertWithin   = 14 * 24 * time.Hour
	AlertSpoolOldest  = 5 * time.Minute
	AlertClockSkew    = 30 * time.Second
	alertInvFreshness = 2 * time.Minute // only fresh inventory records say anything about a clock
)

// Alerts evaluates the alert conditions. claudeVer is the local `claude --version` ("" when not
// installed: no version alert, status reports the missing binary itself).
func (d *Daemon) Alerts(claudeVer string) []Alert {
	var out []Alert
	now := d.now()
	if d.Identity != nil {
		ends := d.Identity.NotAfter()
		switch left := ends.Sub(now); {
		case left <= 0:
			out = append(out, Alert{"cert_expired", "critical", "the mesh certificate expired " + ends.UTC().Format(time.RFC3339)})
		case left < AlertCertWithin:
			out = append(out, Alert{"cert_expiring", "warning", fmt.Sprintf("the mesh certificate expires in %s (%s)", left.Round(time.Hour), ends.UTC().Format(time.RFC3339))})
		}
	}
	if s := d.spoolSummary(); s.oldest > AlertSpoolOldest {
		out = append(out, Alert{"spool_oldest_age", "warning", fmt.Sprintf("the oldest queued message has waited %s (%d queued)", s.oldest.Round(time.Second), s.depth)})
	}
	if d.Mesh != nil {
		for _, m := range d.Mesh.Machines() {
			if !m.Self && !m.Up && m.Queued > 0 {
				out = append(out, Alert{"unreachable_with_queue", "warning", fmt.Sprintf("machine %s is unreachable with %d message(s) queued for it", m.Name, m.Queued)})
			}
			if m.Self {
				continue
			}
			if pi, ok := d.Mesh.PeerInventory(m.Name); ok && now.Sub(pi.At) < alertInvFreshness {
				var rec inventory.Record
				if json.Unmarshal(pi.JSON, &rec) == nil && rec.SampledAt > 0 {
					skew := pi.At.Sub(time.UnixMilli(rec.SampledAt))
					if skew > AlertClockSkew || skew < -AlertClockSkew {
						out = append(out, Alert{"clock_skew", "warning", fmt.Sprintf("machine %s's clock differs from this one by about %s", m.Name, skew.Round(time.Second))})
					}
				}
			}
		}
	}
	if claudeVer != "" {
		if in, ok := discover.InTestedRange(claudeVer); ok && !in {
			out = append(out, Alert{"claude_version", "warning", fmt.Sprintf("Claude Code %s is outside the tested range %s to %s", claudeVer, discover.TestedMin, discover.TestedMax)})
		}
	}
	return out
}

// ---------------------------------------------------------------- tracing (P18-R5, R6)

// TraceReply answers the "trace" admin op.
type TraceReply struct {
	Events  []obs.Event       `json:"events"`
	Asked   []string          `json:"asked,omitempty"`  // machines asked over RPC
	Errors  map[string]string `json:"errors,omitempty"` // machine -> why it did not answer
	Missing []string          `json:"missing,omitempty"`
}

// CollectTrace gathers the events of one message (by trace or msg ID) from this machine and from
// every machine its events name, asking each over the mesh.
func (d *Daemon) CollectTrace(ctx context.Context, id string) TraceReply {
	var r TraceReply
	evs := d.tracer.Find(id)
	if len(evs) == 0 {
		evs = d.traceFromLog(id)
	}
	if d.Mesh != nil {
		asked := map[string]bool{d.cfg.Machine: true}
		toAsk := func() []string {
			var out []string
			for _, e := range evs {
				for _, m := range []string{e.Machine, e.Peer, machineOfID(e.Entity)} {
					if m != "" && !asked[m] {
						asked[m] = true
						out = append(out, m)
					}
				}
			}
			return out
		}
		next := toAsk()
		if len(evs) == 0 { // nothing here: the message may have entered elsewhere; ask everyone
			for _, p := range d.Mesh.Peers() {
				if !asked[p] {
					asked[p] = true
					next = append(next, p)
				}
			}
		}
		for round := 0; round < 4 && len(next) > 0; round++ {
			ids := idsOf(evs, id)
			for _, m := range next {
				r.Asked = append(r.Asked, m)
				cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				got, err := d.Mesh.TraceQuery(cctx, m, ids)
				cancel()
				if err != nil {
					if r.Errors == nil {
						r.Errors = map[string]string{}
					}
					r.Errors[m] = err.Error()
					continue
				}
				evs = append(evs, got...)
			}
			evs = dedupEvents(evs)
			next = toAsk()
		}
	}
	want := map[string]bool{}
	for _, x := range idsOf(evs, id) {
		want[x] = true
	}
	r.Events = obs.Correlate(evs, want)
	have := map[string]bool{}
	for _, e := range r.Events {
		have[e.Name] = true
	}
	if len(r.Events) > 0 && have[obs.SpanSpooled] {
		for _, n := range obs.MessageSpans {
			if !have[n] {
				r.Missing = append(r.Missing, n)
			}
		}
	}
	return r
}

func machineOfID(id string) string {
	if i := strings.IndexByte(id, '/'); i > 0 {
		return id[:i]
	}
	return ""
}

func idsOf(evs []obs.Event, first string) []string {
	seen := map[string]bool{first: true}
	out := []string{first}
	for _, e := range evs {
		for _, x := range []string{e.TraceID, e.MsgID} {
			if x != "" && !seen[x] && len(out) < 64 {
				seen[x] = true
				out = append(out, x)
			}
		}
	}
	return out
}

func dedupEvents(evs []obs.Event) []obs.Event {
	type key struct {
		m, n, id string
		mono     int64
	}
	seen := map[key]bool{}
	out := evs[:0]
	for _, e := range evs {
		k := key{e.Machine, e.Name, e.TraceID + e.MsgID, e.MonoNS}
		if !seen[k] {
			seen[k] = true
			out = append(out, e)
		}
	}
	return out
}

// traceFromLog reads span events for id from the daemon's log files (when the ring no longer
// holds them and spans were logged, i.e. at debug level).
func (d *Daemon) traceFromLog(id string) []obs.Event {
	if d.cfg.LogFile == "" {
		return nil
	}
	var out []obs.Event
	for _, p := range obs.LogPaths(d.cfg.LogFile) {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			line := sc.Bytes()
			if !bytes.Contains(line, []byte(id)) || !bytes.Contains(line, []byte(`"msg":"span"`)) {
				continue
			}
			var rec struct {
				TS      time.Time `json:"ts"`
				Machine string    `json:"machine"`
				Event   string    `json:"event"`
				TraceID string    `json:"trace_id"`
				MsgID   string    `json:"msg_id"`
				Entity  string    `json:"entity"`
				Peer    string    `json:"peer"`
				Result  string    `json:"result"`
				Bytes   int       `json:"bytes"`
				MonoNS  int64     `json:"mono_ns"`
			}
			if json.Unmarshal(line, &rec) == nil {
				out = append(out, obs.Event{TS: rec.TS, MonoNS: rec.MonoNS, Machine: rec.Machine, Name: rec.Event,
					TraceID: rec.TraceID, MsgID: rec.MsgID, Entity: rec.Entity, Peer: rec.Peer, Result: rec.Result, Bytes: rec.Bytes})
			}
		}
		f.Close()
	}
	return out
}

// observeLine records one line the router finished for a peer socket: its latency, its
// destination as a talker, and, for a session on this machine, its ingress and delivered events.
func (d *Daemon) observeLine(t0 time.Time, dest string, line, res []byte) {
	if !obs.Enabled() {
		d.routerLatency.Since(t0)
		return
	}
	msgID := ""
	if sc, err := wire.Scan(line); err == nil {
		msgID = sc.MsgID()
	}
	d.observeResult(t0, dest, len(line), msgID, routerResult(res))
}

// observeResult is observeLine for a line that is no longer at hand.
func (d *Daemon) observeResult(t0 time.Time, dest string, size int, msgID, result string) {
	d.routerLatency.Since(t0)
	if !obs.Enabled() {
		return
	}
	d.talkers.add(dest)
	e, ok := d.Registry.Get(entity.ID(dest))
	if !ok || (e.Machine != "" && e.Machine != d.cfg.Machine) {
		return // another machine's session: the mesh traces it from its own ingress
	}
	trace := obs.NewTraceID()
	d.tracer.EmitAt(t0, obs.Event{Name: obs.SpanIngress, TraceID: trace, MsgID: msgID, Entity: dest, Bytes: size})
	d.tracer.Emit(obs.Event{Name: obs.SpanDelivered, TraceID: trace, MsgID: msgID, Entity: dest, Result: result})
}

// routerResult pulls "result" out of the router's JSON answer without decoding it all.
func routerResult(res []byte) string {
	const key = `"result":"`
	i := bytes.Index(res, []byte(key))
	if i < 0 {
		return ""
	}
	rest := res[i+len(key):]
	j := bytes.IndexByte(rest, '"')
	if j < 0 || j > 64 {
		return ""
	}
	return string(rest[:j])
}

// ---------------------------------------------------------------- top talkers

// talkers counts messages per entity (sent or received) for `rsap top`. It is not a metric
// (P18-R4 forbids entity labels); it is bounded and halves every count when full.
type talkers struct {
	mu  sync.Mutex
	n   map[string]uint64
	max int
}

func newTalkers(max int) *talkers { return &talkers{n: map[string]uint64{}, max: max} }

func (t *talkers) add(id string) {
	if t == nil || id == "" || !obs.Enabled() {
		return
	}
	t.mu.Lock()
	if _, ok := t.n[id]; !ok && len(t.n) >= t.max {
		for k, v := range t.n {
			if v /= 2; v == 0 {
				delete(t.n, k)
			} else {
				t.n[k] = v
			}
		}
	}
	t.n[id]++
	t.mu.Unlock()
}

// Talker is one row of the top talkers.
type Talker struct {
	Entity   string `json:"entity"`
	Messages uint64 `json:"messages"`
}

func (t *talkers) top(k int) []Talker {
	t.mu.Lock()
	out := make([]Talker, 0, len(t.n))
	for id, n := range t.n {
		out = append(out, Talker{id, n})
	}
	t.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Messages != out[j].Messages {
			return out[i].Messages > out[j].Messages
		}
		return out[i].Entity < out[j].Entity
	})
	if len(out) > k {
		out = out[:k]
	}
	return out
}

// ---------------------------------------------------------------- rsap top (P18-R7)

// TopDest is the spool depth toward one destination.
type TopDest struct {
	Dest     string `json:"dest"`
	Depth    int    `json:"depth"`
	OldestMS int64  `json:"oldest_ms"`
}

// TopMember is one machine in `rsap top`.
type TopMember struct {
	Name   string  `json:"name"`
	Self   bool    `json:"self,omitempty"`
	Up     bool    `json:"up"`
	Health string  `json:"health,omitempty"`
	RTTms  float64 `json:"rtt_ms"`
	Queued int     `json:"queued"`
}

// TopReply is one `rsap top` frame. Counters are totals; the CLI turns them into rates.
type TopReply struct {
	Machine       string         `json:"machine"`
	TakenAt       time.Time      `json:"taken_at"`
	Members       []TopMember    `json:"members"`
	LinkQueues    map[string]int `json:"link_queues"`
	SpoolDepth    int            `json:"spool_depth"`
	SpoolBytes    int64          `json:"spool_bytes"`
	SpoolDests    []TopDest      `json:"spool_dests"`
	RouterTotal   int64          `json:"router_total"` // lines the router finished
	RouterFailed  int64          `json:"router_failed"`
	SpawnInflight int64          `json:"spawn_inflight"`
	SpawnTotal    uint64         `json:"spawn_total"`
	Sessions      int            `json:"sessions"`
	Talkers       []Talker       `json:"talkers"`
	LatencyP50ms  float64        `json:"latency_p50_ms"`
	LatencyP99ms  float64        `json:"latency_p99_ms"`
}

// Top takes one snapshot for `rsap top`.
func (d *Daemon) Top() TopReply {
	r := TopReply{Machine: d.cfg.Machine, TakenAt: time.Now(), LinkQueues: map[string]int{}}
	if d.Mesh != nil {
		for _, m := range d.Mesh.Machines() {
			r.Members = append(r.Members, TopMember{Name: m.Name, Self: m.Self, Up: m.Up, Health: m.Health,
				RTTms: float64(m.RTTMicros) / 1000, Queued: m.Queued})
		}
		q := d.Mesh.LinkQueues()
		for c := meshproto.Class(0); c < meshproto.NumClasses; c++ {
			r.LinkQueues[c.String()] = q[c]
		}
	} else {
		r.Members = []TopMember{{Name: d.cfg.Machine, Self: true, Up: true}}
	}
	if d.Spool != nil {
		st := d.Spool.Stats()
		r.SpoolDepth, r.SpoolBytes = st.TotalDepth, st.TotalBytes
		for dest, ds := range st.Dests {
			if ds.Depth > 0 {
				r.SpoolDests = append(r.SpoolDests, TopDest{Dest: string(dest), Depth: ds.Depth, OldestMS: ds.OldestAge.Milliseconds()})
			}
		}
		sort.Slice(r.SpoolDests, func(i, j int) bool {
			if r.SpoolDests[i].Depth != r.SpoolDests[j].Depth {
				return r.SpoolDests[i].Depth > r.SpoolDests[j].Depth
			}
			return r.SpoolDests[i].Dest < r.SpoolDests[j].Dest
		})
		if len(r.SpoolDests) > 10 {
			r.SpoolDests = r.SpoolDests[:10]
		}
	}
	s := d.Router.Stats()
	r.RouterTotal = s.Delivered + s.Queued + s.UnknownDestination + s.Unreachable + s.TooLarge + s.Busy + s.LoopDetected + s.Malformed
	r.RouterFailed = r.RouterTotal - s.Delivered - s.Queued
	r.SpawnInflight = obs.SpawnInflight.Value()
	obs.SpawnTotal.Each(func(_ []string, c *obs.Counter) { r.SpawnTotal += c.Value() })
	all := d.Registry.Snapshot().All()
	for _, e := range all {
		if e.Role != entity.RoleExt {
			r.Sessions++
		}
	}
	r.Talkers = d.talkers.top(8)
	h := d.routerLatency.Snapshot()
	r.LatencyP50ms, r.LatencyP99ms = h.Quantile(.5)*1000, h.Quantile(.99)*1000
	return r
}

// ---------------------------------------------------------------- pprof (P18-R10)

// MaxPprofSeconds bounds a CPU profile taken over the admin socket.
const MaxPprofSeconds = 120

// Profile takes a pprof profile: cpu (for seconds), heap, allocs, goroutine, block or mutex. It is
// served on the admin socket only, never over TCP.
func (d *Daemon) Profile(ctx context.Context, kind string, seconds float64) ([]byte, error) {
	var b bytes.Buffer
	switch kind {
	case "cpu":
		if seconds <= 0 {
			seconds = 10
		}
		if seconds > MaxPprofSeconds {
			seconds = MaxPprofSeconds
		}
		if err := pprof.StartCPUProfile(&b); err != nil {
			return nil, err
		}
		select {
		case <-time.After(time.Duration(seconds * float64(time.Second))):
		case <-ctx.Done():
		}
		pprof.StopCPUProfile()
	case "heap", "allocs", "goroutine", "block", "mutex", "threadcreate":
		p := pprof.Lookup(kind)
		if p == nil {
			return nil, fmt.Errorf("no %s profile", kind)
		}
		if err := p.WriteTo(&b, 0); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown profile %q (want cpu, heap, allocs, goroutine, block, mutex)", kind)
	}
	return b.Bytes(), nil
}

// ---------------------------------------------------------------- log level

// SetLogLevel changes the level at runtime (`rsap log-level`); "" only reports it.
func (d *Daemon) SetLogLevel(s string) (string, error) {
	ctl := d.cfg.LogControl
	if s != "" {
		l, err := obs.ParseLevel(s)
		if err != nil {
			return strings.ToLower(ctl.Level.Level().String()), err
		}
		old := ctl.Level.Level()
		ctl.Level.Set(l)
		if old != l {
			d.log.Log(context.Background(), slog.LevelWarn, "log level changed", "component", "obs", "from", old.String(), "to", l.String())
		}
	}
	return strings.ToLower(ctl.Level.Level().String()), nil
}
