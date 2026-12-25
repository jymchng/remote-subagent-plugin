package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"github.com/jymchng/remote-subagent-plugin/internal/config"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// Observability commands (PRD-18): log-level, trace, top, metrics, debug pprof, and the health
// and alert lines of `rsap status`.

// LogFile is RSAP_HOME/log/rsapd.log.
func LogFile() string { return filepath.Join(Home(), "log", "rsapd.log") }

// setupLogging builds the daemon logger (P18-R1): JSON to the rotated log file, or human text on
// stderr with --foreground; level and payload switch from config.json.
func setupLogging(cfg *daemon.Config, foreground bool, stderr io.Writer) (func(), error) {
	s := cfg.Settings
	if s == nil {
		s, _ = config.Load(cfg.Home)
		cfg.Settings = s
	}
	oc := obs.Config{
		LogLevel: s.String("log.level"), LogPayloads: s.Bool("log.payloads"),
		MetricsPort: int(s.Int("metrics.port")), MetricsAddr: s.String("metrics.addr"),
	}
	oc.OTel.Endpoint = s.String("otel.endpoint")
	ctl := &obs.LogControl{}
	if oc.LogLevel != "" {
		l, _ := obs.ParseLevel(oc.LogLevel)
		ctl.Level.Set(l)
	}
	closer := func() {}
	opts := obs.LogOptions{Machine: cfg.Machine, Control: ctl}
	if foreground {
		opts.Out = stderr
	} else {
		cfg.LogFile = filepath.Join(cfg.Home, "log", "rsapd.log")
		rf, err := obs.OpenRotating(cfg.LogFile, obs.LogMaxBytes, obs.LogFiles)
		if err != nil {
			return nil, fmt.Errorf("log file: %w", err)
		}
		opts.Out, opts.JSON = rf, true
		closer = func() { rf.Close() }
	}
	log, _ := obs.NewLogger(opts)
	if oc.LogPayloads {
		ctl.SetPayloads(true, log)
		fmt.Fprintln(stderr, "rsap serve: WARNING: log.payloads is on: message bodies and prompts will be logged")
	}
	cfg.Logger, cfg.LogControl, cfg.Obs = log, ctl, &oc
	return closer, nil
}

func printHealthAndAlerts(w io.Writer, st daemon.Status) {
	if st.LogLevel != "" {
		fmt.Fprintf(w, "log      %s level %s\n", LogFile(), st.LogLevel)
	}
	if st.MetricsAddr != "" {
		fmt.Fprintf(w, "metrics  http://%s/metrics\n", st.MetricsAddr)
	}
	if h := st.Health; h != nil {
		names := make([]string, 0, len(h.Components))
		for n := range h.Components {
			names = append(names, n)
		}
		sort.Strings(names)
		var parts []string
		for _, n := range names {
			parts = append(parts, n+"="+h.Components[n].State)
		}
		state := "ok"
		if !h.OK {
			state = "FAILING"
		}
		fmt.Fprintf(w, "health   %s (%s)\n", state, strings.Join(parts, " "))
		for _, n := range names {
			if c := h.Components[n]; !c.OK && c.Detail != "" {
				fmt.Fprintf(w, "         %s: %s\n", n, c.Detail)
			}
		}
	}
	for _, a := range st.Alerts {
		fmt.Fprintf(w, "ALERT    [%s] %s: %s\n", a.Severity, a.Code, a.Message)
	}
}

func cmdLogLevel(args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 {
		fmt.Fprintln(stderr, "usage: rsap log-level [debug|info|warn|error]")
		return ExitUsage
	}
	lvl := ""
	if len(args) == 1 {
		if _, err := obs.ParseLevel(args[0]); err != nil {
			fmt.Fprintln(stderr, "rsap log-level:", err)
			return ExitUsage
		}
		lvl = args[0]
	}
	var r struct {
		Level string `json:"level"`
		Error string `json:"error"`
	}
	if err := adminRPC(map[string]any{"op": "log-level", "level": lvl}, &r); err != nil {
		fmt.Fprintln(stderr, "rsap log-level: daemon not running (start it with `rsap up`)")
		return ExitNotRunning
	}
	if r.Error != "" {
		fmt.Fprintln(stderr, "rsap log-level:", r.Error)
		return ExitGeneric
	}
	fmt.Fprintln(stdout, r.Level)
	return ExitOK
}

func cmdMetrics(args []string, stdout, stderr io.Writer) int {
	var r struct {
		Text string `json:"text"`
	}
	if err := adminRPC(map[string]any{"op": "metrics"}, &r); err != nil {
		fmt.Fprintln(stderr, "rsap metrics: daemon not running (start it with `rsap up`)")
		return ExitNotRunning
	}
	fmt.Fprint(stdout, r.Text)
	return ExitOK
}

func cmdTrace(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("trace", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "machine-readable output")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"json": true})); err != nil {
		return ExitUsage
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: rsap trace <msg_id|trace_id> [--json]")
		return ExitUsage
	}
	var r daemon.TraceReply
	if err := adminRPCTimeout(map[string]any{"op": "trace", "id": fs.Arg(0)}, &r, 60*time.Second); err != nil {
		fmt.Fprintln(stderr, "rsap trace: daemon not running (start it with `rsap up`)")
		return ExitNotRunning
	}
	if *asJSON {
		b, _ := json.Marshal(r)
		fmt.Fprintln(stdout, string(b))
	} else {
		printTimeline(stdout, fs.Arg(0), r)
	}
	if len(r.Events) == 0 {
		return ExitNotFound
	}
	return ExitOK
}

// printTimeline prints one line per event: the offset from the first event in wall time (machines'
// clocks may differ) and, for consecutive events on one machine, the exact monotonic step.
func printTimeline(w io.Writer, id string, r daemon.TraceReply) {
	if len(r.Events) == 0 {
		fmt.Fprintf(w, "no events for %s (they are kept in memory, the last %d per machine; spans reach the log file at debug level)\n", id, obs.DefaultRing)
		for m, e := range r.Errors {
			fmt.Fprintf(w, "  %s did not answer: %s\n", m, e)
		}
		return
	}
	first := r.Events[0]
	fmt.Fprintf(w, "trace %s  msg %s\n", firstNonEmptyStr(eventsTrace(r.Events)), firstNonEmptyStr(eventsMsg(r.Events)))
	fmt.Fprintf(w, "%-10s %-10s %-12s %-10s %-12s %-14s %s\n", "+WALL", "+STEP", "MACHINE", "EVENT", "PEER", "RESULT", "DETAIL")
	lastMono := map[string]int64{}
	for _, e := range r.Events {
		step := "-"
		if p, ok := lastMono[e.Machine]; ok {
			step = fmtDur(time.Duration(e.MonoNS - p))
		}
		lastMono[e.Machine] = e.MonoNS
		detail := ""
		if e.Entity != "" {
			detail = "to " + e.Entity
		}
		if e.Bytes > 0 {
			detail += fmt.Sprintf(" %dB", e.Bytes)
		}
		fmt.Fprintf(w, "%-10s %-10s %-12s %-10s %-12s %-14s %s\n", fmtDur(e.TS.Sub(first.TS)), step, e.Machine, e.Name,
			dash(e.Peer), dash(e.Result), strings.TrimSpace(detail))
	}
	last := r.Events[len(r.Events)-1]
	fmt.Fprintf(w, "total %s across %d machine(s)\n", fmtDur(last.TS.Sub(first.TS)), len(lastMono))
	if len(r.Missing) > 0 {
		fmt.Fprintf(w, "missing events: %s\n", strings.Join(r.Missing, ", "))
	}
	for m, e := range r.Errors {
		fmt.Fprintf(w, "%s did not answer: %s\n", m, e)
	}
}

func eventsTrace(evs []obs.Event) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.TraceID)
	}
	return out
}

func eventsMsg(evs []obs.Event) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.MsgID)
	}
	return out
}

func firstNonEmptyStr(ss []string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return "-"
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func fmtDur(d time.Duration) string {
	switch {
	case d < 0:
		return "-" + fmtDur(-d)
	case d < time.Millisecond:
		return fmt.Sprintf("%dµs", d.Microseconds())
	case d < time.Second:
		return fmt.Sprintf("%.2fms", float64(d)/float64(time.Millisecond))
	default:
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
}

// reorderFlags moves known flags before positional arguments so `rsap trace ID --json` works.
func reorderFlags(args []string, boolFlags map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if !boolFlags[name] && !strings.Contains(name, "=") && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}

// ---------------------------------------------------------------- rsap top (P18-R7)

func cmdTop(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("top", flag.ContinueOnError)
	fs.SetOutput(stderr)
	once := fs.Bool("once", false, "print one frame and exit")
	interval := fs.Duration("interval", time.Second, "refresh period")
	frames := fs.Int("n", 0, "stop after N frames (0: until interrupted)")
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	if *interval < 100*time.Millisecond {
		*interval = 100 * time.Millisecond
	}
	if *once {
		*frames = 1
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	tty := isTerminalOut(stdout)
	if tty && *frames != 1 {
		fmt.Fprint(stdout, "\x1b[?25l") // hide the cursor
		defer fmt.Fprint(stdout, "\x1b[?25h")
	}
	var prev *daemon.TopReply
	t := time.NewTicker(*interval)
	defer t.Stop()
	for n := 0; *frames == 0 || n < *frames; n++ {
		var r daemon.TopReply
		if err := adminRPC(map[string]any{"op": "top"}, &r); err != nil {
			fmt.Fprintln(stderr, "rsap top: daemon not running (start it with `rsap up`)")
			return ExitNotRunning
		}
		frame := renderTop(&r, prev, tty)
		if tty && *frames != 1 {
			fmt.Fprint(stdout, "\x1b[H\x1b[2J") // home, clear
		}
		fmt.Fprint(stdout, frame)
		prev = &r
		if *frames != 0 && n+1 >= *frames {
			break
		}
		select {
		case <-sig:
			return ExitOK
		case <-t.C:
		}
	}
	return ExitOK
}

// isTerminalOut is a variable so tests can fake it.
var isTerminalOut = func(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// sessionText is what a session said, for w: with control characters made visible on a terminal, unchanged for a script.
func sessionText(w io.Writer, text string) string {
	if isTerminalOut(w) {
		return spawn.Printable(text)
	}
	return text
}

// renderTop draws one frame; prev (nil on the first) turns counters into rates.
func renderTop(r, prev *daemon.TopReply, color bool) string {
	var b strings.Builder
	bold := func(s string) string {
		if color {
			return "\x1b[1m" + s + "\x1b[0m"
		}
		return s
	}
	red := func(s string) string {
		if color {
			return "\x1b[31m" + s + "\x1b[0m"
		}
		return s
	}
	rate, frate, spawnRate := "-", "-", "-"
	if prev != nil {
		if dt := r.TakenAt.Sub(prev.TakenAt).Seconds(); dt > 0 {
			rate = fmt.Sprintf("%.1f/s", float64(r.RouterTotal-prev.RouterTotal)/dt)
			frate = fmt.Sprintf("%.1f/s", float64(r.RouterFailed-prev.RouterFailed)/dt)
			spawnRate = fmt.Sprintf("%.2f/s", float64(r.SpawnTotal-prev.SpawnTotal)/dt)
		}
	}
	fmt.Fprintf(&b, "%s  %s  sessions %d  %s\n", bold("rsap top"), r.Machine, r.Sessions, r.TakenAt.Format("15:04:05"))
	fmt.Fprintf(&b, "messages %s (failed %s)  latency p50 %.2fms p99 %.2fms  spool %d msgs %s  spawns in flight %d (%s)\n\n",
		rate, frate, r.LatencyP50ms, r.LatencyP99ms, r.SpoolDepth, humanSize(r.SpoolBytes), r.SpawnInflight, spawnRate)
	fmt.Fprintf(&b, "%s\n", bold(fmt.Sprintf("%-20s %-8s %-8s %9s %7s", "MACHINE", "LINK", "HEALTH", "RTT", "QUEUED")))
	for _, m := range r.Members {
		link := "up"
		if m.Self {
			link = "self"
		} else if !m.Up {
			link = red("down")
		}
		rtt := "-"
		if m.RTTms > 0 {
			rtt = fmt.Sprintf("%.2fms", m.RTTms)
		}
		health := m.Health
		if health == "" {
			health = "alive"
		}
		fmt.Fprintf(&b, "%-20s %-8s %-8s %9s %7d\n", m.Name, link, health, rtt, m.Queued)
	}
	if len(r.LinkQueues) > 0 {
		classes := make([]string, 0, len(r.LinkQueues))
		for c := range r.LinkQueues {
			classes = append(classes, c)
		}
		sort.Strings(classes)
		var parts []string
		for _, c := range classes {
			parts = append(parts, fmt.Sprintf("%s %d", c, r.LinkQueues[c]))
		}
		fmt.Fprintf(&b, "\nlink queues: %s\n", strings.Join(parts, "  "))
	}
	if len(r.SpoolDests) > 0 {
		fmt.Fprintf(&b, "\n%s\n", bold(fmt.Sprintf("%-40s %7s %10s", "SPOOL DESTINATION", "DEPTH", "OLDEST")))
		for _, d := range r.SpoolDests {
			fmt.Fprintf(&b, "%-40s %7d %10s\n", d.Dest, d.Depth, fmtDur(time.Duration(d.OldestMS)*time.Millisecond))
		}
	}
	if len(r.Talkers) > 0 {
		fmt.Fprintf(&b, "\n%s\n", bold(fmt.Sprintf("%-40s %10s", "TOP TALKERS", "MESSAGES")))
		for _, t := range r.Talkers {
			fmt.Fprintf(&b, "%-40s %10d\n", t.Entity, t.Messages)
		}
	}
	return b.String()
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1fGiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1fMiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fKiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%dB", n)
}

// ---------------------------------------------------------------- rsap debug pprof (P18-R10)

func cmdDebug(args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 || args[0] != "pprof" {
		fmt.Fprintln(stderr, "usage: rsap debug pprof cpu|heap|goroutine|allocs|block|mutex [--seconds N] [-o FILE]")
		return ExitUsage
	}
	fs := flag.NewFlagSet("debug pprof", flag.ContinueOnError)
	fs.SetOutput(stderr)
	secs := fs.Float64("seconds", 10, "CPU profile duration")
	out := fs.String("o", "", "output file (default rsap-<profile>-<time>.pprof)")
	if err := fs.Parse(reorderFlags(args[1:], nil)); err != nil {
		return ExitUsage
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: rsap debug pprof cpu|heap|goroutine|allocs|block|mutex [--seconds N] [-o FILE]")
		return ExitUsage
	}
	kind := fs.Arg(0)
	timeout := 30 * time.Second
	if kind == "cpu" {
		timeout += time.Duration(*secs * float64(time.Second))
	}
	var r daemon.PprofReply
	if err := adminRPCTimeout(map[string]any{"op": "pprof", "profile": kind, "seconds": *secs}, &r, timeout); err != nil {
		fmt.Fprintln(stderr, "rsap debug pprof: daemon not running (start it with `rsap up`)")
		return ExitNotRunning
	}
	if r.Error != "" {
		fmt.Fprintln(stderr, "rsap debug pprof:", r.Error)
		return ExitUsage
	}
	path := *out
	if path == "" {
		path = fmt.Sprintf("rsap-%s-%s.pprof", kind, time.Now().Format("20060102-150405"))
	}
	if err := os.WriteFile(path, r.Data, 0o600); err != nil {
		fmt.Fprintln(stderr, "rsap debug pprof:", err)
		return ExitGeneric
	}
	fmt.Fprintf(stdout, "wrote %s (%d bytes); open it with `go tool pprof %s`\n", path, len(r.Data), path)
	return ExitOK
}
