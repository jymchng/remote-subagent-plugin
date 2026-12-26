package main

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestHistogram(t *testing.T) {
	// The value reported for a bucket is never below a time in it, and at most 25% above it (one part in eight of a
	// power of two; more only for the few microseconds where buckets are whole numbers).
	last := -1
	for _, us := range []int64{0, 1, 2, 3, 7, 8, 9, 100, 1000, 1023, 1024, 65_000, 1_000_000, 500_000_000} {
		b := bucketOf(us)
		if b < last {
			t.Errorf("bucket of %d us is %d, below the bucket of a shorter time (%d)", us, b, last)
		}
		last = b
		if v := bucketValue(b); us > 0 && (v <= float64(us) || v > 1.25*float64(us)) {
			t.Errorf("%d us counts as %.1f us", us, v)
		}
	}
	if b := bucketOf(math.MaxInt64); b != 41*8-1 {
		t.Errorf("a huge time is in bucket %d, not the last one", b)
	}

	h := newHistogram()
	if h.snap().pct(.99) != 0 {
		t.Error("an empty histogram has a quantile")
	}
	for i := 1; i <= 100; i++ {
		h.add(time.Duration(i) * time.Millisecond)
	}
	s := h.snap()
	if s.N != 100 || s.MaxUS != 100_000 {
		t.Errorf("n %d, max %d us", s.N, s.MaxUS)
	}
	for _, q := range []struct{ p, lo, hi float64 }{{0, 1000, 1125}, {.5, 50_000, 56_250}, {.99, 99_000, 100_000}, {1, 100_000, 100_000}} {
		if v := s.pct(q.p); v < q.lo || v > q.hi {
			t.Errorf("p%.0f = %.0f us, want %.0f to %.0f", q.p*100, v, q.lo, q.hi)
		}
	}
	// two machines' figures: the merge is that of all their samples
	o := newHistogram()
	for i := 0; i < 300; i++ {
		o.add(time.Second)
	}
	var sum histSnap
	sum.merge(s)
	sum.merge(o.snap())
	if sum.N != 400 || sum.MaxUS != 1_000_000 || sum.pct(.5) != 1_000_000 || sum.pct(.2) > 100_000 {
		t.Errorf("merged: n %d max %d p50 %.0f p20 %.0f", sum.N, sum.MaxUS, sum.pct(.5), sum.pct(.2))
	}
	// it travels as JSON between the session hosts and the orchestrator
	b, _ := json.Marshal(sum)
	var back histSnap
	if err := json.Unmarshal(b, &back); err != nil || back.pct(.5) != sum.pct(.5) {
		t.Errorf("after JSON: %v %v", back, err)
	}
	h.reset()
	if s := h.snap(); s.N != 0 || s.MaxUS != 0 || len(s.Counts) != 0 {
		t.Errorf("after reset: %+v", s)
	}
}

const goodRun = `{"config":{"Machines":50,"Sessions":200},"setup.sessions_total":10000,
 "latency":{"received":10,"latency_p50_ms":6,"latency_p99_ms":9,"shaped_one_way_ms":5,"p99_overhead_over_one_way_ms":4,"offered_msgs_per_s":20},
 "chatter":{"received_msgs_per_s":120000},"fanin":{"received_msgs_per_s":500},
 "churn":{"rejoin_convergence_seconds":[1.5,2.5]},"partition":{"heal_convergence_seconds":3.25},
 "idle":{"entities_per_registry":10000,"footprint":{"max_rss_mib":100,"max_cpu_percent":0.5}},
 "startup":{"start_to_ready_seconds":[0.2,0.4]},"spawn":{"rsap_overhead_p50_ms":10,"rsap_overhead_p99_ms":50}}`

const benchText = `goos: linux
BenchmarkLookupP99-8   	1000	 120 ns/op	 450 p99-ns	 0 allocs/op
BenchmarkSpoolAppend1024/max-8  	1000	 120 ns/op	 50000 appends/s
BenchmarkSpoolAppend1024/paced10k-8  	1000	 120 ns/op	 9000 p99-us
BenchmarkFsync-8 	100	 3000 p99-us
Benchmark
ok done
`

// verdicts maps each ID of a report to its verdict.
func verdicts(report string) map[string]string {
	v := map[string]string{}
	for _, l := range strings.Split(report, "\n") {
		if f := strings.Split(l, "|"); len(f) == 7 && strings.HasPrefix(strings.TrimSpace(f[1]), "S") {
			v[strings.TrimSpace(f[1])] = strings.TrimSpace(f[5])
		}
	}
	return v
}

func TestReport(t *testing.T) {
	report := func(results string, args ...string) (string, error) {
		var err error
		out := stdoutOf(t, func() {
			err = runReport(append([]string{"-strict", writeTemp(t, "results.json", results)}, args...))
		})
		return out, err
	}
	out, err := report(goodRun, writeTemp(t, "bench.txt", benchText), "/nosuch/bench.txt")
	if err != nil {
		t.Errorf("a run that meets every target: %v", err)
	}
	for id, v := range verdicts(out) {
		if v != "met" {
			t.Errorf("%s: %s", id, v)
		}
	}
	for _, w := range []string{"4.0 ms (p50 1.0 ms, 20 msg/s offered, shaped one-way 5.0 ms)", "10000 (50 machines x 200)", "120000 msg/s delivered",
		"450 ns, 0 allocs", "3.2 s (worst rejoin or heal)", "50000 appends/s; p99 9.0 ms at 10k/s vs fsync p99 3.0 ms", "100 MiB RSS, 0.5% CPU",
		"0.40 s worst of 2", "p50 10 ms, p99 50 ms"} {
		if !strings.Contains(out, w) {
			t.Errorf("the report does not say %q:\n%s", w, out)
		}
	}

	// every figure on the wrong side of its target
	bad := strings.NewReplacer(`way_ms":4`, `way_ms":14`, "120000", "90000", "3.25", "-1", `max_rss_mib":100`, `max_rss_mib":200`, "0.4]", "1.4]", `p99_ms":50`, `p99_ms":150`).Replace(goodRun)
	out, err = report(bad, writeTemp(t, "bench.txt", strings.NewReplacer("450", "1450", "50000", "5000").Replace(benchText)))
	if err == nil || err.Error() != "8 target(s) missed" {
		t.Errorf("a bad run with -strict: %v\n%s", err, out)
	}
	for id, v := range verdicts(out) {
		if want := map[bool]string{true: "met", false: "**missed**"}[id == "S4" || id == "S5"]; v != want {
			t.Errorf("bad run, %s: %s, want %s", id, v, want)
		}
	}

	// a small run is not a miss of the targets that are about scale, and what did not run is said so
	out, err = report(`{"config":{"Machines":3,"Sessions":20},"setup.sessions_total":60,"chatter":{"received_msgs_per_s":100000},"idle":{"entities_per_registry":60,"footprint":{"max_rss_mib":900}}}`)
	if err != nil {
		t.Errorf("a small run: %v", err)
	}
	v := verdicts(out)
	for _, id := range []string{"S3", "S4", "S5", "S7", "S8", "S9", "S10"} {
		if v[id] != "not measured" {
			t.Errorf("small run, %s: %q", id, v[id])
		}
	}
	if _, ok := v["S11"]; ok || v["S6"] != "met" {
		t.Errorf("small run: %v", v)
	}

	if err := runReport([]string{"/nosuch"}); err == nil {
		t.Error("a missing results file is no error")
	}
	if _, err := report("not json"); err == nil {
		t.Error("a broken results file is no error")
	}
	if err := runReport([]string{"-nosuch"}); err == nil {
		t.Error("an unknown flag was accepted")
	}
}

func TestSoakVerdict(t *testing.T) {
	run := func(rss func(i int) float64, gor func(i int) int) map[string]any {
		var ss []soakSample
		for i := 0; i < 100; i++ {
			ss = append(ss, soakSample{At: float64(i) / 10, RSSMiB: rss(i), Goroutines: gor(i), Sent: int64(i), Received: int64(i)})
		}
		return soakVerdict(ss)
	}
	flat, steady := func(int) float64 { return 200 }, func(int) int { return 50 }
	if v := run(flat, steady); v["pass"] != true || v["received"] != int64(99) || v["hours"] != 9.9 {
		t.Errorf("a flat soak: %v", v)
	}
	if v := run(func(i int) float64 { return 200 + float64(i) }, steady); v["pass"] != false || v["rss_drift_percent"].(float64) < 30 {
		t.Errorf("growing memory passes: %v", v)
	}
	if v := run(flat, func(i int) int { return 50 + i }); v["pass"] != false || v["goroutines_late_max"] != 149 {
		t.Errorf("growing goroutines pass: %v", v)
	}
	// memory that only grows while the daemon warms up is no leak
	if v := run(func(i int) float64 { return 100 + 10*float64(min(i, 10)) }, steady); v["pass"] != true {
		t.Errorf("warm-up counts as growth: %v", v)
	}
	if v := soakVerdict(make([]soakSample, 19)); v["verdict"] != "too few samples" {
		t.Errorf("19 samples: %v", v)
	}
}
