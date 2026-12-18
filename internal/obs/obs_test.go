package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestHotPathAllocationFree(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounter("c_total", "c")
	g := r.NewGauge("g", "g")
	h := r.NewHistogram("h_seconds", "h")
	cv := r.NewCounterVec("cv_total", "cv", "result").With("ok")
	n := testing.AllocsPerRun(1000, func() {
		c.Inc()
		c.Add(2)
		g.Set(3)
		g.Add(-1)
		h.Observe(123 * time.Microsecond)
		cv.Inc()
	})
	if n != 0 {
		t.Fatalf("hot path allocates %.1f times per run", n)
	}
	var tr *Tracer
	if n := testing.AllocsPerRun(100, func() { tr.Emit(Event{Name: SpanIngress}) }); n != 0 {
		t.Fatalf("nil tracer allocates %.1f", n)
	}
}

func TestDisabledIsNoop(t *testing.T) {
	SetEnabled(false)
	defer SetEnabled(true)
	var c Counter
	var h Histogram
	c.Inc()
	h.Observe(time.Second)
	tr := NewTracer("m", nil, 8)
	tr.Emit(Event{Name: SpanIngress, TraceID: "x"})
	if c.Value() != 0 || h.Snapshot().Count != 0 || len(tr.Find("x")) != 0 {
		t.Fatal("disabled observability still recorded")
	}
}

func TestBuckets(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want int
	}{
		{0, 0}, {50 * time.Microsecond, 0}, {50*time.Microsecond + 1, 1}, {100 * time.Microsecond, 1},
		{101 * time.Microsecond, 2}, {time.Millisecond, 5}, {6553600 * time.Microsecond, 17},
		{6553601 * time.Microsecond, 18}, {10 * time.Second, 18}, {10*time.Second + 1, 19}, {time.Hour, 19},
	}
	for _, c := range cases {
		if got := bucketOf(c.d); got != c.want {
			t.Errorf("bucketOf(%v) = %d, want %d", c.d, got, c.want)
		}
		if c.want < len(HistogramBounds) && c.d.Seconds() > HistogramBounds[c.want]+1e-12 {
			t.Errorf("%v above its bucket bound %v", c.d, HistogramBounds[c.want])
		}
	}
	if HistogramBounds[0] != 50e-6 || HistogramBounds[len(HistogramBounds)-1] != 10 {
		t.Fatalf("bounds %v", HistogramBounds)
	}
}

func TestPrometheusText(t *testing.T) {
	r := NewRegistry()
	r.NewCounterVec("rsap_x_total", "X things.", "result").With(`a"b`).Add(3)
	h := r.NewHistogram("rsap_lat_seconds", "Latency.")
	h.Observe(75 * time.Microsecond)
	h.Observe(20 * time.Second)
	r.GaugeFunc("rsap_g", "G.", []string{"peer"}, func(e Emit) { e(1.5, "b1") })
	var buf bytes.Buffer
	if err := WriteText(&buf, r); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"# TYPE rsap_x_total counter\n", `rsap_x_total{result="a\"b"} 3` + "\n",
		"# TYPE rsap_lat_seconds histogram\n", `rsap_lat_seconds_bucket{le="5e-05"} 0`, `rsap_lat_seconds_bucket{le="0.0001"} 1`,
		`rsap_lat_seconds_bucket{le="10"} 1`, `rsap_lat_seconds_bucket{le="+Inf"} 2`, "rsap_lat_seconds_count 2\n",
		`rsap_g{peer="b1"} 1.5`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	line := regexp.MustCompile(`^(# (HELP|TYPE) .+|[a-z_]+(\{[^}]*\})? [-+0-9.eInfNa]+)$`)
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if !line.MatchString(l) {
			t.Errorf("not a valid exposition line: %q", l)
		}
	}
}

func TestTraceID(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	a, b := NewTraceID(), NewTraceID()
	if !re.MatchString(a) || a == b {
		t.Fatalf("bad trace ids %q %q", a, b)
	}
}

func TestTracerFindCorrelates(t *testing.T) {
	tr := NewTracer("a", nil, 4)
	tr.Emit(Event{Name: SpanIngress, TraceID: "t1", MsgID: "m1"})
	tr.Emit(Event{Name: SpanSpooled, MsgID: "m1"})
	tr.Emit(Event{Name: SpanIngress, TraceID: "t2", MsgID: "m2"})
	got := tr.Find("t1")
	if len(got) != 2 || got[0].Name != SpanIngress || got[1].Name != SpanSpooled {
		t.Fatalf("Find(t1) = %+v", got)
	}
	// ring wrap: the oldest events are dropped
	for i := 0; i < 4; i++ {
		tr.Emit(Event{Name: SpanAcked, MsgID: "m3"})
	}
	if len(tr.Find("t1")) != 0 || len(tr.Find("m3")) != 4 {
		t.Fatal("ring did not wrap")
	}
}

func TestLoggerFieldsAndRedaction(t *testing.T) {
	var buf bytes.Buffer
	log, ctl := NewLogger(LogOptions{Machine: "m1", Out: &buf, JSON: true})
	log.Info("hello", "text", "SECRET-BODY", "prompt", "SECRET-PROMPT", "msg_id", "id1")
	log.With("component", "mesh").Info("x", "token", []byte("SECRET-TOKEN"))
	log.Debug("hidden")
	ctl.Level.Set(slog.LevelDebug)
	log.Debug("shown")
	out := buf.String()
	if strings.Contains(out, "SECRET") {
		t.Fatalf("content leaked into the log:\n%s", out)
	}
	if strings.Contains(out, "hidden") || !strings.Contains(out, "shown") {
		t.Fatalf("level change not applied:\n%s", out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"ts", "level", "msg", "machine", "component", "msg_id"} {
		if _, ok := first[k]; !ok {
			t.Errorf("field %q missing in %s", k, lines[0])
		}
	}
	if first["text"] != "[redacted 11 bytes]" {
		t.Errorf("text = %v", first["text"])
	}
	if strings.Count(lines[1], `"component"`) != 1 {
		t.Errorf("component duplicated: %s", lines[1])
	}

	buf.Reset()
	ctl.SetPayloads(true, log)
	log.Info("now", "text", "VISIBLE")
	if !strings.Contains(buf.String(), "log_payloads is ON") || !strings.Contains(buf.String(), "VISIBLE") {
		t.Fatalf("payload switch: %s", buf.String())
	}
}

func TestRotation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "rsapd.log")
	r, err := OpenRotating(p, 100, 3)
	if err != nil {
		t.Fatal(err)
	}
	line := bytes.Repeat([]byte("x"), 39)
	line = append(line, '\n')
	for i := 0; i < 20; i++ {
		if _, err := r.Write(line); err != nil {
			t.Fatal(err)
		}
	}
	r.Close()
	paths := LogPaths(p)
	if len(paths) != 3 {
		t.Fatalf("want 3 files, got %v", paths)
	}
	for _, q := range paths {
		st, _ := os.Stat(q)
		if st.Size() > 100 {
			t.Errorf("%s is %d bytes, over the limit", q, st.Size())
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %o", q, st.Mode().Perm())
		}
	}
}

func TestRuntimeSeries(t *testing.T) {
	r := NewRegistry()
	RegisterRuntime(r)
	var buf bytes.Buffer
	_ = WriteText(&buf, r)
	for _, n := range []string{"rsap_go_goroutines ", "rsap_go_gc_pause_seconds_count", "rsap_process_open_fds "} {
		if !strings.Contains(buf.String(), n) {
			t.Errorf("missing %s", n)
		}
	}
	if OpenFDs() <= 0 {
		t.Errorf("OpenFDs = %d", OpenFDs())
	}
}

func BenchmarkCounterInc(b *testing.B) {
	var c Counter
	for i := 0; i < b.N; i++ {
		c.Inc()
	}
}

func BenchmarkHistogramObserve(b *testing.B) {
	var h Histogram
	for i := 0; i < b.N; i++ {
		h.Observe(time.Duration(i))
	}
}

func BenchmarkTracerEmit(b *testing.B) {
	tr := NewTracer("m", nil, 0)
	for i := 0; i < b.N; i++ {
		tr.Emit(Event{Name: SpanIngress, TraceID: "t", MsgID: "m"})
	}
}

func TestOTLPExport(t *testing.T) {
	got := make(chan []byte, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/traces" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("request %s %s", r.URL.Path, r.Header.Get("Content-Type"))
		}
		b, _ := io.ReadAll(r.Body)
		got <- b
	}))
	defer srv.Close()
	x, err := NewOTLP(srv.URL, "alpha", nil)
	if err != nil {
		t.Fatal(err)
	}
	x.every = 20 * time.Millisecond
	tr := NewTracer("alpha", nil, 16)
	tr.SetSink(x.Push)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { x.Run(ctx); close(done) }()
	id := NewTraceID()
	tr.Emit(Event{Name: SpanIngress, TraceID: id, MsgID: "m1", Bytes: 9})
	tr.Emit(Event{Name: SpanSpooled}) // no trace ID: not exportable, skipped
	var body []byte
	select {
	case body = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("nothing exported")
	}
	cancel()
	<-done
	s := string(body)
	for _, want := range []string{`"traceId":"` + strings.ReplaceAll(id, "-", "") + `"`, `"name":"ingress"`, `"rsap.msg_id"`, `"service.name"`, `"intValue":"9"`} {
		if !strings.Contains(s, want) {
			t.Errorf("export lacks %s: %s", want, s)
		}
	}
	if strings.Contains(s, `"name":"spooled"`) || x.Exported.Load() != 2 {
		t.Errorf("exported %d: %s", x.Exported.Load(), s)
	}
	if _, err := NewOTLP("collector:4318", "a", nil); err == nil {
		t.Error("an endpoint without a scheme was accepted")
	}
}
