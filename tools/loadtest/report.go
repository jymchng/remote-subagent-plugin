package main

// `loadtest report results.json [bench.txt ...]`: the S3-S12 table of PRD-19 (P19-R11) from a
// load-test run and, optionally, `go test -bench` output (S7 from BenchmarkLookupP99, S9 from
// BenchmarkSpoolAppend1024 and BenchmarkFsync). -strict exits 1 when a measured value misses
// its target (the nightly job files an issue then).

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
)

type row struct {
	ID, Objective, Target, Measured string
	Pass                            *bool
}

func runReport(args []string) error {
	fs := newFlags("report")
	strict := fs.Bool("strict", false, "exit 1 when a target is missed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: loadtest report [-strict] results.json [bench.txt ...]")
	}
	b, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return err
	}
	var res map[string]json.RawMessage
	if err := json.Unmarshal(b, &res); err != nil {
		return err
	}
	bench := map[string]map[string]float64{}
	for _, f := range fs.Args()[1:] {
		readBench(f, bench)
	}
	rows := buildRows(res, bench)
	fmt.Println("| ID | Objective | Target | Measured | Verdict |")
	fmt.Println("|---|---|---|---|---|")
	missed := 0
	for _, r := range rows {
		v := "not measured"
		if r.Pass != nil {
			v = "met"
			if !*r.Pass {
				v = "**missed**"
				missed++
			}
		}
		fmt.Printf("| %s | %s | %s | %s | %s |\n", r.ID, r.Objective, r.Target, r.Measured, v)
	}
	if *strict && missed > 0 {
		return fmt.Errorf("%d target(s) missed", missed)
	}
	return nil
}

// readBench collects the metrics of benchmark lines: name (without -N) -> unit -> value (last wins).
func readBench(path string, out map[string]map[string]float64) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fl := strings.Fields(sc.Text())
		if len(fl) < 4 || !strings.HasPrefix(fl[0], "Benchmark") {
			continue
		}
		name := fl[0]
		if i := strings.LastIndexByte(name, '-'); i > 0 {
			name = name[:i]
		}
		m := out[name]
		if m == nil {
			m = map[string]float64{}
			out[name] = m
		}
		for i := 2; i+1 < len(fl); i += 2 {
			if v, err := strconv.ParseFloat(fl[i], 64); err == nil {
				m[fl[i+1]] = v
			}
		}
	}
}

func get(res map[string]json.RawMessage, key string, v any) bool {
	raw, ok := res[key]
	return ok && json.Unmarshal(raw, v) == nil
}

func pb(b bool) *bool { return &b }

func buildRows(res map[string]json.RawMessage, bench map[string]map[string]float64) []row {
	var cfg runConfig
	get(res, "config", &cfg)
	var rows []row

	var lat loadResult
	if get(res, "latency", &lat) && lat.Received > 0 {
		rows = append(rows, row{"S3", "Cross-machine message overhead over RTT (p99)", "< 10 ms",
			fmt.Sprintf("%.1f ms (p50 %.1f ms, %0.f msg/s offered, shaped one-way %.1f ms)", lat.P99Overhead, lat.P50ms-lat.ShapeOneWay, lat.Offered, lat.ShapeOneWay),
			pb(lat.P99Overhead < 10)})
	} else {
		rows = append(rows, row{ID: "S3", Objective: "Cross-machine message overhead over RTT (p99)", Target: "< 10 ms", Measured: "-"})
	}
	var total int
	get(res, "setup.sessions_total", &total)
	// S4 and S5 are the scale of the run: met when the run reached it, else "not measured" at
	// that scale (a smaller run is not a miss of the daemon).
	var s4, s5 *bool
	if total >= 10000 {
		s4 = pb(true)
	}
	if cfg.Machines >= 50 {
		s5 = pb(true)
	}
	rows = append(rows, row{"S4", "Concurrent sessions in the mesh", "10,000", fmt.Sprintf("%d (%d machines x %d), all registered on every machine", total, cfg.Machines, cfg.Sessions), s4})
	rows = append(rows, row{"S5", "Machines in the mesh", "50", strconv.Itoa(cfg.Machines), s5})
	best := 0.0
	for _, k := range []string{"chatter", "fanin"} {
		var r loadResult
		if get(res, k, &r) && r.Throughput > best {
			best = r.Throughput
		}
	}
	rows = append(rows, row{"S6", "Aggregate message throughput", "100,000 msg/s", fmt.Sprintf("%.0f msg/s delivered", best), pb(best >= 100000)})
	if m := bench["BenchmarkLookupP99"]; m != nil {
		rows = append(rows, row{"S7", "Registry lookup (p99)", "< 1 us, 0 allocs", fmt.Sprintf("%.0f ns, %.0f allocs", m["p99-ns"], m["allocs/op"]), pb(m["p99-ns"] < 1000 && m["allocs/op"] == 0)})
	} else {
		rows = append(rows, row{ID: "S7", Objective: "Registry lookup (p99)", Target: "< 1 us, 0 allocs", Measured: "-"})
	}
	conv := -1.0
	var churn struct {
		Conv []float64 `json:"rejoin_convergence_seconds"`
	}
	if get(res, "churn", &churn) {
		for _, c := range churn.Conv {
			conv = math.Max(conv, c)
		}
	}
	var part struct {
		Heal float64 `json:"heal_convergence_seconds"`
	}
	if get(res, "partition", &part) {
		if part.Heal < 0 {
			conv = math.Inf(1)
		} else {
			conv = math.Max(conv, part.Heal)
		}
	}
	if conv >= 0 {
		rows = append(rows, row{"S8", "Membership convergence after join or failure", "<= 5 s", fmt.Sprintf("%.1f s (worst rejoin or heal)", conv), pb(conv <= 5)})
	} else {
		rows = append(rows, row{ID: "S8", Objective: "Membership convergence after join or failure", Target: "<= 5 s", Measured: "-"})
	}
	if m := bench["BenchmarkSpoolAppend1024/max"]; m != nil {
		meas := fmt.Sprintf("%.0f appends/s", m["appends/s"])
		pass := m["appends/s"] >= 10000
		if f := bench["BenchmarkFsync"]; f != nil {
			if p := bench["BenchmarkSpoolAppend1024/paced10k"]; p != nil {
				meas += fmt.Sprintf("; p99 %.1f ms at 10k/s vs fsync p99 %.1f ms", p["p99-us"]/1000, f["p99-us"]/1000)
				pass = pass && p["p99-us"] <= 4*f["p99-us"]
			}
		}
		rows = append(rows, row{"S9", "Spool appends, 1,024 in flight", ">= 10k/s; p99 <= 4 x fsync p99", meas, pb(pass)})
	} else {
		rows = append(rows, row{ID: "S9", Objective: "Spool appends, 1,024 in flight", Target: ">= 10k/s; p99 <= 4 x fsync p99", Measured: "-"})
	}
	var idle struct {
		N  int       `json:"entities_per_registry"`
		FP footprint `json:"footprint"`
	}
	if get(res, "idle", &idle) {
		rows = append(rows, row{"S10", "Daemon idle footprint (10k entities)", "< 150 MiB RSS, < 1% CPU",
			fmt.Sprintf("%.0f MiB RSS, %.1f%% CPU (max daemon, %d entities)", idle.FP.MaxRSSMiB, idle.FP.MaxCPUPct, idle.N),
			s10(idle.N, idle.FP)})
	}
	var st struct {
		S []float64 `json:"start_to_ready_seconds"`
	}
	if get(res, "startup", &st) && len(st.S) > 0 {
		w := 0.0
		for _, x := range st.S {
			w = math.Max(w, x)
		}
		rows = append(rows, row{"S11", "Daemon start to ready", "< 1 s", fmt.Sprintf("%.2f s worst of %d", w, len(st.S)), pb(w < 1)})
	}
	var sp map[string]any
	if get(res, "spawn", &sp) {
		p50, _ := sp["rsap_overhead_p50_ms"].(float64)
		p99, _ := sp["rsap_overhead_p99_ms"].(float64)
		rows = append(rows, row{"S12", "Spawn overhead added by RSAP (excl. claude --bg)", "< 100 ms",
			fmt.Sprintf("p50 %.0f ms, p99 %.0f ms", p50, p99), pb(p99 < 100)})
	}
	return rows
}

// s10 judges the idle footprint only at the target's scale (10,000 entities).
func s10(n int, fp footprint) *bool {
	if n < 10000 {
		return nil
	}
	return pb(fp.MaxRSSMiB < 150 && fp.MaxCPUPct < 1)
}
