package obs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLoadConfig(t *testing.T) {
	home := t.TempDir()
	if c, err := LoadConfig(home); err != nil || c != (Config{}) {
		t.Errorf("without a file: %+v %v, want the defaults", c, err)
	}
	for text, want := range map[string]string{
		`{"log_level":"debug","metrics_port":9100,"otel":{"endpoint":"http://x"}}`: "",
		`{`:                      "config.json: ",
		`{"log_level":"loud"}`:   `unknown log level "loud"`,
		`{"metrics_port":70000}`: "metrics_port 70000 out of range",
		`{"metrics_port":-1}`:    "metrics_port -1 out of range",
	} {
		if err := os.WriteFile(ConfigFile(home), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadConfig(home)
		if want == "" && (err != nil || c.LogLevel != "debug" || c.MetricsPort != 9100 || c.OTel.Endpoint != "http://x") ||
			want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %+v %v", text, c, err)
		}
	}
	_ = os.Remove(ConfigFile(home))
	if err := os.Mkdir(ConfigFile(home), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(home); err == nil {
		t.Error("a config.json that cannot be read is taken as missing")
	}
	for s, want := range map[string]slog.Level{"debug": slog.LevelDebug, " WARN ": slog.LevelWarn, "error": slog.LevelError} {
		if l, err := ParseLevel(s); err != nil || l != want {
			t.Errorf("%q: %v %v", s, l, err)
		}
	}
}

// The text of labelled families, as a Prometheus server reads it.
func TestLabelledFamilies(t *testing.T) {
	r := NewRegistry()
	g := r.NewGaugeVec("g", "two\nlines", "machine", "state")
	g.With("b", `quo"te\`).Set(3)
	g.With("a", "up").Set(-1)
	g.With("a", "up").Add(-1)
	h := r.NewHistogramVec("h_seconds", "h", "op")
	h.With("ls").Observe(time.Hour)
	h.With("ls").Observe(-time.Second) // a clock that went back counts as no time
	r.NewCounter("c_total", "c").Add(5)
	r.NewGauge("plain", "p").Set(7)
	r.GaugeFunc("odd", "o", []string{"k"}, func(e Emit) { e(math.Inf(1), "up"); e(math.Inf(-1), "down"); e(math.NaN()) })
	var b strings.Builder
	if err := WriteText(&b, r); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"# HELP g two\\nlines\n# TYPE g gauge\ng{machine=\"a\",state=\"up\"} -2\ng{machine=\"b\",state=\"quo\\\"te\\\\\"} 3\n",
		"# TYPE h_seconds histogram\n", "h_seconds_bucket{op=\"ls\",le=\"+Inf\"} 2\n", "h_seconds_bucket{op=\"ls\",le=\"10\"} 1\n", "h_seconds_sum{op=\"ls\"} 3600\n", "h_seconds_count{op=\"ls\"} 2\n",
		"c_total 5\n", "plain 7\n", "odd{k=\"up\"} +Inf\nodd{k=\"down\"} -Inf\nodd{k=\"\"} NaN\n",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("not in the text: %q\n%s", want, b.String())
		}
	}
	if got := r.Names(); !slices.Equal(got, []string{"c_total", "g", "h_seconds", "odd", "plain"}) {
		t.Errorf("names %v", got)
	}
	var seen []string
	g.Each(func(v []string, c *Gauge) { seen = append(seen, strings.Join(v, "/")) })
	if !slices.Equal(seen, []string{"a/up", `b/quo"te\`}) {
		t.Errorf("children %q", seen)
	}
	defer func() {
		if recover() == nil {
			t.Error("a name can be registered twice")
		}
	}()
	r.NewGauge("plain", "again")
}

func TestQuantile(t *testing.T) {
	var h Histogram
	if q := h.Snapshot().Quantile(.5); q != 0 {
		t.Errorf("of nothing: %v", q)
	}
	for range 98 {
		h.Observe(time.Millisecond)
	}
	h.Observe(5 * time.Second)
	h.Observe(time.Minute)
	s := h.Snapshot()
	if q := s.Quantile(.5); q < .001 || q > .002 {
		t.Errorf("p50 %v s, want the bound just above 1 ms", q)
	}
	if q := s.Quantile(0); q < .001 || q > .002 {
		t.Errorf("p0 %v s", q)
	}
	if q := s.Quantile(.99); q < 5 || q > 10 {
		t.Errorf("p99 %v s, want the bound above 5 s", q)
	}
	if q := s.Quantile(1); !math.IsInf(q, 1) {
		t.Errorf("p100 %v, want the overflow bucket", q)
	}
}

func TestSpawnStarted(t *testing.T) {
	ok, bad, n := SpawnTotal.With("remote", "ok"), SpawnTotal.With("remote", "timeout"), SpawnSeconds.Snapshot().Count
	ok0, bad0, in := ok.Value(), bad.Value(), SpawnInflight.Value()
	a, b := SpawnStarted("REMOTE"), SpawnStarted("Remote")
	if SpawnInflight.Value() != in+2 {
		t.Errorf("in flight: %d", SpawnInflight.Value()-in)
	}
	a("")
	b("timeout")
	if ok.Value() != ok0+1 || bad.Value() != bad0+1 || SpawnInflight.Value() != in || SpawnSeconds.Snapshot().Count != n+2 {
		t.Error("a finished spawn is not counted once")
	}
}

func TestGCPauses(t *testing.T) {
	before := GCPauses()
	runtime.GC()
	after := GCPauses()
	var sum uint64
	for _, c := range after.Counts {
		sum += c
	}
	if after.Count <= before.Count || sum != after.Count || after.Sum <= 0 {
		t.Errorf("before a collection %d pauses, after it %d (%d in buckets, %v)", before.Count, after.Count, sum, after.Sum)
	}
	if readUint("/no/such:metric") != 0 {
		t.Error("an unknown runtime metric has a value")
	}
}

func TestTracerRing(t *testing.T) {
	var log bytes.Buffer
	l, ctl := NewLogger(LogOptions{Machine: "m", Out: &log})
	tr := NewTracer("m", l, 4)
	var sunk []string
	tr.SetSink(func(e Event) { sunk = append(sunk, e.MsgID) })
	names := func(evs []Event) (s string) {
		for _, e := range evs {
			s += e.MsgID
		}
		return s
	}
	tr.Emit(Event{Name: SpanIngress, MsgID: "a"})
	tr.Emit(Event{Name: SpanIngress, MsgID: "b"})
	if got := names(tr.Recent(10)); got != "ab" {
		t.Errorf("recent, ring not full: %q", got)
	}
	if log.Len() != 0 {
		t.Errorf("a message that goes well is logged at info: %s", log.String())
	}
	tr.SetSink(nil)
	tr.Emit(Event{Name: SpanDelivered, MsgID: "c", Result: "unknown_address"})
	if s := log.String(); !strings.Contains(s, "msg_id=c") || !strings.Contains(s, "result=unknown_address") || !strings.Contains(s, "component=trace") {
		t.Errorf("a failure is not logged at info: %q", s)
	}
	for _, id := range []string{"d", "e", "f"} {
		tr.Emit(Event{Name: SpanIngress, MsgID: id})
	}
	if got := names(tr.Recent(10)); got != "cdef" {
		t.Errorf("recent, ring full: %q", got)
	}
	if got := names(tr.Recent(3)); got != "def" {
		t.Errorf("the last 3: %q", got)
	}
	if strings.Join(sunk, "") != "ab" {
		t.Errorf("the sink got %v", sunk)
	}
	ctl.Level.Set(slog.LevelDebug)
	tr.Emit(Event{Name: SpanIngress, MsgID: "g"})
	if !strings.Contains(log.String(), "msg_id=g") {
		t.Error("nothing at debug")
	}
	var none *Tracer
	if none.Recent(1) != nil || none.Find("a") != nil || tr.Find() != nil {
		t.Error("no tracer, or no ID, finds events")
	}
	if len(NewTracer("m", nil, 0).ring) != DefaultRing {
		t.Error("the default size is not used")
	}
	if c, cancel := tr.Subscribe(0); cap(c) == 0 {
		t.Error("a watcher without a buffer would lose every event")
	} else {
		_, other := tr.Subscribe(1)
		cancel()
		if tr.SubscriberCount() != 1 {
			t.Errorf("%d watchers after one of two left", tr.SubscriberCount())
		}
		other()
	}
	// events of two machines go by the clock, those of one machine in its own order
	t0 := time.Now()
	evs := []Event{{MsgID: "3", Machine: "b", TS: t0.Add(2)}, {MsgID: "2", Machine: "a", TS: t0, MonoNS: 9}, {MsgID: "1", Machine: "a", TS: t0.Add(1), MonoNS: 8}}
	SortEvents(evs)
	if got := names(evs); got != "123" {
		t.Errorf("sorted %q", got)
	}
	if id := TraceFrom(WithTrace(context.Background(), "t1")); id != "t1" || TraceFrom(context.Background()) != "" {
		t.Errorf("the trace of a context: %q", id)
	}
}

type secret struct{}

func (secret) String() string { return "12345" }

func TestLogText(t *testing.T) {
	var out bytes.Buffer
	l, _ := NewLogger(LogOptions{Machine: "m", Out: &out})
	l.With("component", "mesh").WithGroup("g").Info("hello", "text", secret{}, "body", []byte("1234567"), "reply", []int{1, 2}, "token", 12345678, "n", 1)
	s := out.String()
	for _, w := range []string{"machine=m", "component=mesh", `g.text="[redacted 5 bytes]"`, `g.body="[redacted 7 bytes]"`, `g.token="[redacted 8 bytes]"`, "g.n=1"} {
		if !strings.Contains(s, w) {
			t.Errorf("%q is not in %s", w, s)
		}
	}
	if strings.Contains(s, "12345") || strings.Contains(s, "component=rsapd") {
		t.Errorf("a secret, or a second component: %s", s)
	}
}

func TestRotationTrouble(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	path := filepath.Join(dir, "x.log")
	r, err := OpenRotating(path, 10, 1)
	if err != nil {
		t.Fatal(err)
	}
	write := func(s string) error { t.Helper(); _, err := r.Write([]byte(s)); return err }
	if err := errors.Join(write("12345678"), write("abc")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "abc" || len(LogPaths(path)) != 1 {
		t.Errorf("with one file: %q, %v", b, LogPaths(path))
	}
	// the directory is gone for a moment, just when the file has to rotate: later lines are logged again
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	if write("1234567890") == nil {
		t.Error("a rotation without the directory succeeded")
	}
	if err := os.Rename(dir+".away", dir); err != nil {
		t.Fatal(err)
	}
	if err := write("back"); err != nil {
		t.Errorf("the log stays dead after one failed rotation: %v", err)
	}
	if err := errors.Join(r.Close(), r.Close()); err != nil {
		t.Error(err)
	}
	if err := write("x"); !errors.Is(err, os.ErrClosed) {
		t.Errorf("a write after Close: %v", err)
	}
	if d, err := OpenRotating(path, 0, 0); err != nil || d.max != LogMaxBytes || d.files != LogFiles {
		t.Errorf("the defaults: %+v %v", d, err)
	} else {
		d.Close()
	}
	if _, err := OpenRotating(filepath.Join(path, "sub", "x"), 0, 0); err == nil {
		t.Error("a file as directory is no error")
	}
	if _, err := OpenRotating(dir, 0, 0); err == nil {
		t.Error("a directory as log file is no error")
	}
}

func TestOTLPTrouble(t *testing.T) {
	if _, err := NewOTLP("localhost:4318", "m", nil); err == nil {
		t.Error("an endpoint without a scheme is accepted")
	}
	calls := make(chan int, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls <- 1; w.WriteHeader(500) }))
	defer srv.Close()
	o, err := NewOTLP(srv.URL+"/v1/traces/", "m", nil)
	if err != nil {
		t.Fatal(err)
	}
	o.every = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { o.Run(ctx); close(done) }()
	o.Push(Event{Name: SpanIngress, TraceID: NewTraceID(), TS: time.Now()})
	<-calls // by the clock, long before a full batch
	cancel()
	<-done
	if o.Failed.Load() != 1 || o.Exported.Load() != 0 {
		t.Errorf("an error of the collector: %d failed, %d exported", o.Failed.Load(), o.Exported.Load())
	}
	// without a trace ID there is no span to send
	if err := o.send([]Event{{TraceID: ""}, {TraceID: strings.Repeat("z", 32)}}); err != nil || len(calls) != 0 {
		t.Errorf("events without a trace: %v", err)
	}
	srv.Close()
	if err := o.send([]Event{{TraceID: NewTraceID()}}); err == nil {
		t.Error("a collector that is gone is no error")
	}
	// nobody reads: Push never blocks
	for range cap(o.ch) + 3 {
		o.Push(Event{})
	}
	if o.Dropped.Load() != 3 {
		t.Errorf("%d dropped, want 3", o.Dropped.Load())
	}
}

func TestOpenFDs(t *testing.T) {
	before := OpenFDs()
	for range 50 {
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
	}
	if n := OpenFDs(); before <= 0 || n < before+40 {
		t.Errorf("open files: %d, and %d after opening 50", before, n)
	}
}
