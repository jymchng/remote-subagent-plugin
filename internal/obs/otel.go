package obs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// OpenTelemetry export (P18-R5, optional and off by default): span events are sent as
// zero-length spans in OTLP/HTTP JSON to otel.endpoint. Export never blocks the hot path: events
// go through a bounded channel and are dropped (and counted) when the exporter falls behind.

// OTLP exports span events to an OTLP/HTTP traces endpoint.
type OTLP struct {
	url      string
	machine  string
	client   *http.Client
	ch       chan Event
	log      *slog.Logger
	Dropped  atomic.Uint64
	Exported atomic.Uint64
	Failed   atomic.Uint64
	batch    int
	every    time.Duration
}

// NewOTLP prepares an exporter for endpoint ("http://host:4318" or a full ".../v1/traces" URL).
func NewOTLP(endpoint, machine string, log *slog.Logger) (*OTLP, error) {
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		return nil, fmt.Errorf("otel.endpoint %q must start with http:// or https://", endpoint)
	}
	u := strings.TrimRight(endpoint, "/")
	if !strings.HasSuffix(u, "/v1/traces") {
		u += "/v1/traces"
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &OTLP{url: u, machine: machine, client: &http.Client{Timeout: 10 * time.Second},
		ch: make(chan Event, 4096), log: log.With("component", "otel"), batch: 512, every: 2 * time.Second}, nil
}

// Push queues one event; it never blocks.
func (o *OTLP) Push(ev Event) {
	select {
	case o.ch <- ev:
	default:
		o.Dropped.Add(1)
	}
}

// Run sends batches until ctx ends, then flushes what is queued.
func (o *OTLP) Run(ctx context.Context) {
	t := time.NewTicker(o.every)
	defer t.Stop()
	var buf []Event
	flush := func() {
		if len(buf) == 0 {
			return
		}
		if err := o.send(buf); err != nil {
			o.Failed.Add(uint64(len(buf)))
			o.log.Warn("span export failed", "events", len(buf), "err", err)
		} else {
			o.Exported.Add(uint64(len(buf)))
		}
		buf = buf[:0]
	}
	for {
		select {
		case <-ctx.Done():
			for {
				select {
				case ev := <-o.ch:
					buf = append(buf, ev)
				default:
					flush()
					return
				}
			}
		case ev := <-o.ch:
			buf = append(buf, ev)
			if len(buf) >= o.batch {
				flush()
			}
		case <-t.C:
			flush()
		}
	}
}

type otlpKV struct {
	Key   string            `json:"key"`
	Value map[string]string `json:"value"`
}

func kv(k, v string) otlpKV { return otlpKV{Key: k, Value: map[string]string{"stringValue": v}} }

func ikv(k string, v int64) otlpKV {
	return otlpKV{Key: k, Value: map[string]string{"intValue": strconv.FormatInt(v, 10)}}
}

type otlpSpan struct {
	TraceID    string   `json:"traceId"`
	SpanID     string   `json:"spanId"`
	Name       string   `json:"name"`
	Kind       int      `json:"kind"`
	Start      string   `json:"startTimeUnixNano"`
	End        string   `json:"endTimeUnixNano"`
	Attributes []otlpKV `json:"attributes"`
}

// traceHex turns a UUID trace ID into the 32 hex digits OTLP wants; "" when it is not one.
func traceHex(id string) string {
	h := strings.ReplaceAll(id, "-", "")
	if len(h) != 32 {
		return ""
	}
	if _, err := hex.DecodeString(h); err != nil {
		return ""
	}
	return h
}

func (o *OTLP) send(evs []Event) error {
	spans := make([]otlpSpan, 0, len(evs))
	for _, e := range evs {
		tid := traceHex(e.TraceID)
		if tid == "" {
			continue
		}
		var sid [8]byte
		_, _ = rand.Read(sid[:])
		ts := strconv.FormatInt(e.TS.UnixNano(), 10)
		attrs := []otlpKV{kv("rsap.machine", e.Machine)}
		for _, a := range [][2]string{{"rsap.msg_id", e.MsgID}, {"rsap.entity", e.Entity}, {"rsap.peer", e.Peer}, {"rsap.result", e.Result}} {
			if a[1] != "" {
				attrs = append(attrs, kv(a[0], a[1]))
			}
		}
		if e.Bytes > 0 {
			attrs = append(attrs, ikv("rsap.bytes", int64(e.Bytes)))
		}
		spans = append(spans, otlpSpan{TraceID: tid, SpanID: hex.EncodeToString(sid[:]), Name: e.Name, Kind: 1, Start: ts, End: ts, Attributes: attrs})
	}
	if len(spans) == 0 {
		return nil
	}
	body := map[string]any{"resourceSpans": []any{map[string]any{
		"resource":   map[string]any{"attributes": []otlpKV{kv("service.name", "rsap"), kv("service.instance.id", o.machine)}},
		"scopeSpans": []any{map[string]any{"scope": map[string]string{"name": "rsap"}, "spans": spans}},
	}}}
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp, err := o.client.Post(o.url, "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s answered %s", o.url, resp.Status)
	}
	return nil
}
