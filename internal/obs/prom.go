package obs

import (
	"bufio"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Emit reports one sample of a function-backed family at scrape time.
type Emit func(value float64, labelValues ...string)

type family struct {
	name, help, typ string
	labels          []string
	write           func(w *bufio.Writer, f *family)
}

// Registry is a set of metric families written in the Prometheus text format (version 0.0.4).
// Registering two families with the same name panics: names are fixed at startup.
type Registry struct {
	mu   sync.Mutex
	fams map[string]*family
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{fams: map[string]*family{}} }

// Default holds the process-wide families that packages declare at init (hook, registry lookups,
// spawns). Per-daemon state (spool, links, members) is sampled by a registry the daemon owns.
var Default = NewRegistry()

func (r *Registry) add(f *family) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.fams[f.name]; dup {
		panic("obs: metric registered twice: " + f.name)
	}
	r.fams[f.name] = f
}

// Names lists the family names, sorted (the golden test compares this).
func (r *Registry) Names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.fams))
	for n := range r.fams {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// NewCounter registers and returns an unlabelled counter.
func (r *Registry) NewCounter(name, help string) *Counter {
	c := new(Counter)
	r.add(&family{name: name, help: help, typ: "counter", write: func(w *bufio.Writer, f *family) {
		sample(w, f.name, nil, nil, float64(c.Value()))
	}})
	return c
}

// NewGauge registers and returns an unlabelled gauge.
func (r *Registry) NewGauge(name, help string) *Gauge {
	g := new(Gauge)
	r.add(&family{name: name, help: help, typ: "gauge", write: func(w *bufio.Writer, f *family) {
		sample(w, f.name, nil, nil, float64(g.Value()))
	}})
	return g
}

// NewHistogram registers and returns an unlabelled histogram of durations in seconds.
func (r *Registry) NewHistogram(name, help string) *Histogram {
	h := new(Histogram)
	r.add(&family{name: name, help: help, typ: "histogram", write: func(w *bufio.Writer, f *family) {
		writeHist(w, f.name, nil, nil, h.Snapshot())
	}})
	return h
}

// NewCounterVec registers a labelled counter family.
func (r *Registry) NewCounterVec(name, help string, labels ...string) *CounterVec {
	v := newVec[Counter](labels)
	r.add(&family{name: name, help: help, typ: "counter", labels: labels, write: func(w *bufio.Writer, f *family) {
		v.each(func(vals []string, c *Counter) { sample(w, f.name, f.labels, vals, float64(c.Value())) })
	}})
	return v
}

// NewGaugeVec registers a labelled gauge family.
func (r *Registry) NewGaugeVec(name, help string, labels ...string) *GaugeVec {
	v := newVec[Gauge](labels)
	r.add(&family{name: name, help: help, typ: "gauge", labels: labels, write: func(w *bufio.Writer, f *family) {
		v.each(func(vals []string, g *Gauge) { sample(w, f.name, f.labels, vals, float64(g.Value())) })
	}})
	return v
}

// NewHistogramVec registers a labelled histogram family.
func (r *Registry) NewHistogramVec(name, help string, labels ...string) *HistogramVec {
	v := newVec[Histogram](labels)
	r.add(&family{name: name, help: help, typ: "histogram", labels: labels, write: func(w *bufio.Writer, f *family) {
		v.each(func(vals []string, h *Histogram) { writeHist(w, f.name, f.labels, vals, h.Snapshot()) })
	}})
	return v
}

// GaugeFunc registers a gauge family whose samples fn produces at scrape time.
func (r *Registry) GaugeFunc(name, help string, labels []string, fn func(Emit)) {
	r.funcFamily(name, help, "gauge", labels, fn)
}

// CounterFunc registers a counter family whose samples fn produces at scrape time (for counters
// kept elsewhere, such as a package's Stats).
func (r *Registry) CounterFunc(name, help string, labels []string, fn func(Emit)) {
	r.funcFamily(name, help, "counter", labels, fn)
}

// HistogramFunc registers a histogram whose snapshot fn produces at scrape time.
func (r *Registry) HistogramFunc(name, help string, fn func() HistSnapshot) {
	r.add(&family{name: name, help: help, typ: "histogram", write: func(w *bufio.Writer, f *family) {
		writeHist(w, f.name, nil, nil, fn())
	}})
}

func (r *Registry) funcFamily(name, help, typ string, labels []string, fn func(Emit)) {
	r.add(&family{name: name, help: help, typ: typ, labels: labels, write: func(w *bufio.Writer, f *family) {
		fn(func(v float64, vals ...string) { sample(w, f.name, f.labels, vals, v) })
	}})
}

// WriteText writes every family of every registry given, sorted by name, in the Prometheus text
// format.
func WriteText(out io.Writer, regs ...*Registry) error {
	var fams []*family
	for _, r := range regs {
		r.mu.Lock()
		for _, f := range r.fams {
			fams = append(fams, f)
		}
		r.mu.Unlock()
	}
	sort.Slice(fams, func(i, j int) bool { return fams[i].name < fams[j].name })
	w := bufio.NewWriterSize(out, 32<<10)
	for _, f := range fams {
		w.WriteString("# HELP ")
		w.WriteString(f.name)
		w.WriteByte(' ')
		w.WriteString(escapeHelp(f.help))
		w.WriteString("\n# TYPE ")
		w.WriteString(f.name)
		w.WriteByte(' ')
		w.WriteString(f.typ)
		w.WriteByte('\n')
		f.write(w, f)
	}
	return w.Flush()
}

func sample(w *bufio.Writer, name string, labels, vals []string, v float64) {
	w.WriteString(name)
	writeLabels(w, labels, vals, "", "")
	w.WriteByte(' ')
	w.WriteString(formatFloat(v))
	w.WriteByte('\n')
}

func writeLabels(w *bufio.Writer, labels, vals []string, extraK, extraV string) {
	if len(labels) == 0 && extraK == "" {
		return
	}
	w.WriteByte('{')
	n := 0
	for i, l := range labels {
		v := ""
		if i < len(vals) {
			v = vals[i]
		}
		if n > 0 {
			w.WriteByte(',')
		}
		w.WriteString(l)
		w.WriteString(`="`)
		w.WriteString(escapeLabel(v))
		w.WriteByte('"')
		n++
	}
	if extraK != "" {
		if n > 0 {
			w.WriteByte(',')
		}
		w.WriteString(extraK)
		w.WriteString(`="`)
		w.WriteString(extraV)
		w.WriteByte('"')
	}
	w.WriteByte('}')
}

func writeHist(w *bufio.Writer, name string, labels, vals []string, s HistSnapshot) {
	var acc uint64
	for i, c := range s.Counts {
		acc += c
		le := "+Inf"
		if i < len(HistogramBounds) {
			le = formatFloat(HistogramBounds[i])
		}
		w.WriteString(name)
		w.WriteString("_bucket")
		writeLabels(w, labels, vals, "le", le)
		w.WriteByte(' ')
		w.WriteString(strconv.FormatUint(acc, 10))
		w.WriteByte('\n')
	}
	w.WriteString(name)
	w.WriteString("_sum")
	writeLabels(w, labels, vals, "", "")
	w.WriteByte(' ')
	w.WriteString(formatFloat(s.Sum.Seconds()))
	w.WriteByte('\n')
	w.WriteString(name)
	w.WriteString("_count")
	writeLabels(w, labels, vals, "", "")
	w.WriteByte(' ')
	w.WriteString(strconv.FormatUint(s.Count, 10))
	w.WriteByte('\n')
}

func formatFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

var labelEsc = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
var helpEsc = strings.NewReplacer(`\`, `\\`, "\n", `\n`)

func escapeLabel(s string) string { return labelEsc.Replace(s) }
func escapeHelp(s string) string  { return helpEsc.Replace(s) }
