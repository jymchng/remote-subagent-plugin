# PRD-18: Observability

## Summary

Structured logs, Prometheus metrics, trace IDs on every message and spawn, and a live
`rsap top`. An operator can answer "where did this message go and how long did each hop
take" without attaching a debugger.

## Motivation

A mesh of daemons moving messages between AI sessions is hard to debug after the fact.
Losing a message or a stuck spawn must be diagnosable from the machine's own telemetry.

## Requirements

- P18-R1. **Logs.** `log/slog`, JSON to `~/.rsap/log/rsapd.log` (rotated at 50 MiB, 5
  files), human text with `--foreground`. Fields: `ts, level, msg, machine, component,
  trace_id, msg_id, entity`. Levels settable at runtime (`rsap log-level debug`).
- P18-R2. **No content in logs.** Message bodies, prompts, tokens and keys are never
  logged. Sizes and IDs only. A `log_payloads` debug switch exists, is off, and prints a
  warning when enabled.
- P18-R3. **Metrics.** Prometheus text on `127.0.0.1:<metrics_port>/metrics` (default
  off, enable in config; bearer token if bound beyond loopback). Required series:
  - router: `rsap_router_messages_total{result}`, `rsap_router_latency_seconds` histogram;
  - spool: `rsap_spool_depth`, `rsap_spool_bytes`, `rsap_spool_oldest_age_seconds`,
    `rsap_spool_append_seconds`;
  - links: `rsap_link_up{peer}`, `rsap_link_rtt_seconds{peer}`, `rsap_link_bytes_total`,
    `rsap_link_queue_depth{class}`;
  - mesh: `rsap_mesh_members{state}`, `rsap_mesh_suspicions_total`;
  - registry: `rsap_registry_entities{role,status}`, `rsap_registry_lookup_seconds`;
  - spawn: `rsap_spawn_total{label,result}`, `rsap_spawn_seconds`, `rsap_spawn_inflight`;
  - hook: `rsap_hook_requests_total{event,decision}`, `rsap_hook_seconds`;
  - runtime: goroutines, GC pause, open fds.
- P18-R4. **Cardinality.** No per-entity or per-`msg_id` labels. Peer labels are
  bounded by machine count (≤ 50).
- P18-R5. **Tracing.** Each message and each spawn gets a `trace_id` (UUIDv7) at ingress,
  carried across hops in the envelope (PRD-06). Spans are logged as structured events,
  `ingress, spooled, link_sent, owner_recv, delivered, acked`, with monotonic timings.
  OpenTelemetry export is optional (`otel.endpoint`), disabled by default.
- P18-R6. **`rsap trace <msg_id|trace_id>`** collects the events for one message from the
  local log and from each peer touched (over `RPC`) and prints the hop timeline.
- P18-R7. **`rsap top`** is a TUI: members and RTT, link queues, spool depth per
  destination, message rate, spawn queue, top talkers. It refreshes at 1 Hz and costs
  < 1% CPU.
- P18-R8. **Health.** `GET /v2/healthz` returns 200 with component states, and 503 if the
  spool is unwritable, the mesh listener is down, or the certificate is expired.
- P18-R9. **Alerts as data.** `rsap status` flags: cert expiring in < 14 days, clock skew,
  spool oldest age > 5 min, unreachable machine with queued messages, Claude version
  outside the tested range.
- P18-R10. **pprof** on the admin UDS only (never TCP) for CPU, heap and goroutine
  profiles (`rsap debug pprof`).
- P18-R11. **Overhead budget.** All observability together costs < 3% of throughput in the
  PRD-19 benchmark.

## Design

`internal/obs` offers a tiny API (`obs.Event`, `obs.Counter`) that compiles to no-ops in
benchmarks that disable it. Histograms use fixed buckets (exponential from 50 µs to 10 s)
and lock-free atomic counters to keep the hot path allocation-free.

## Acceptance criteria

- A message crossing 2 machines yields a `rsap trace` timeline with all six events.
- Grep of a full e2e log and metrics dump finds no message body or token.
- `rsap top` renders against a 20-node simulated mesh without exceeding 1% CPU.
- Metric names match this list (golden test).

## Risks

- Tracing events on the hot path cost. Sampled in benchmarks (1/100) and always on for
  spawns and errors.

## Open questions

- Ship a ready Grafana dashboard JSON in `tools/`. Proposed, low priority.
