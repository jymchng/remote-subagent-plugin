# Wave 4: observability (PRD-18)

What was built, mapped to the requirements, and what was measured on 2026-12-18. The development host
is shared and was heavily loaded (load average 12 to 27 on 8 cores), so its timings are indicative.

| Requirement | Where | Evidence |
|---|---|---|
| P18-R1 metrics core | `internal/obs`: counters, gauges, fixed-bucket histograms (50 µs to 10 s), Prometheus text | `BenchmarkCounterInc` 81 ns, `BenchmarkHistogramObserve` 201 ns, both 0 allocs/op |
| P18-R2 logs | JSON log `~/.rsap/log/rsapd.log`, rotation 50 MiB x 5, redaction; `log_payloads` warns | `TestTraceAcrossTwoMachines` greps logs and metrics of a two-machine run for the body and the tokens: none |
| P18-R3, R4 metrics endpoint and series | `rsap metrics`; `metrics_port`/`metrics_addr` in `config.json`, loopback, bearer token beyond it | `TestMetricNamesGolden` (`internal/daemon/testdata/metric_names.golden`), cardinality check |
| P18-R5, R6 tracing, `rsap trace` | trace ID in the deliver frame and the spawn RPC; events collected from peers over RPC; optional OTLP/HTTP | `TestTraceAcrossTwoMachines`: all six events of a message crossing two real daemons |
| P18-R7 `rsap top` | 1 Hz, plain ANSI | `TestTopTwentyNodesUnderOnePercentCPU`: 20-machine frames, 0.23 to 0.25% CPU |
| P18-R8 health | `/v2/healthz` 503 for an unwritable spool, a dead mesh listener, an expired certificate | `TestHealthz`; the expired case also on real daemons (`internal/faults`, `TestExpiredCertificate`) |
| P18-R9 alerts | alerts as data in `rsap status` | `cert_expired` shown by a real daemon in the fault tests |
| P18-R10 pprof | admin socket only, `rsap debug pprof` | CLI test |
| P18-R11 overhead < 3% | `RSAP_OBS_OFF=1` turns it off in `BenchmarkPeerMessage` | **Not verified here.** CPU per message varied from 0.68 to 1.9 ms between runs in both modes on the loaded host, far more than 3%. The work added per message: `BenchmarkObserveLine` (one local line: latency, talker, two span events) and `BenchmarkMeshSpans` (the six spans of a remote message, 9.6 µs, 1 alloc). To be measured on a quiet host with the PRD-19 load test. |

Integration fix: `TestTopTwentyNodesUnderOnePercentCPU` failed twice in CI because the fake daemon
stamped frames with the real clock, so the message rate came out as 998.3/s instead of 1000.0/s; the
fake now advances its clock exactly 1 s a frame.
