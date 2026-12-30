# Observability

Shadow Lane exposes Prometheus metrics on the admin port of the proxy and the worker, and can send OpenTelemetry spans to a collector. Neither carries prompt or answer text. The JSON report stays the authority on a run: metrics and spans are for watching the system, and spans may be sampled out.

## Metrics

Both processes serve `/metrics` on the admin port (`:9090` in the chart), next to `/healthz` and `/readyz`. Set `serviceMonitor.enabled` for a Prometheus Operator `PodMonitor` on that port.

| Metric | Type | Labels | From |
|---|---|---|---|
| `shadowlane_capture_events_total` | counter | `event`, `size_bucket` | proxy |
| `shadowlane_capture_slots_active` | gauge | | proxy |
| `shadowlane_member_outcomes_total` | counter | `outcome`, `reason` | worker |
| `shadowlane_inference_calls_total` | counter | `role`, `result` | worker |
| `shadowlane_inference_duration_seconds` | histogram | `role` | worker |
| `shadowlane_candidate_ttft_seconds` | histogram | | worker |
| `shadowlane_queue_delay_seconds` | histogram | | worker |
| `shadowlane_lease_lost_total` | counter | | worker |
| `shadowlane_build_info` | gauge | `version` | both |

Every label has a fixed set of values. Run names, trace IDs and model names are never labels.

`shadowlane_capture_events_total` is the capture funnel. Its `event` label takes the same names the report uses: `incoming`, `sampled`, `handed_off`, `stored`, `admitted`, and one name per reason a request was not captured.

## Dashboard

[`charts/shadowlane/dashboards/shadowlane.json`](../charts/shadowlane/dashboards/shadowlane.json) is a Grafana dashboard over the metrics above: the capture funnel and its losses for the proxy, and outcomes, calls, latency and queue delay for the worker. Set `dashboard.enabled` and the chart ships it as a ConfigMap with the label `grafana_dashboard: "1"`, which the Grafana sidecar of kube-prometheus-stack loads. Without the sidecar, import the file by hand.

![The dashboard in Grafana during the local demo](img/grafana-dashboard.png)

The picture is from `make demo-local` on one machine, scraped every 2 seconds: 200 requests in a few seconds, then the worker carrying the runs to the end. "Requests not captured" is flat at zero because that demo loses nothing.

- It reads Prometheus only. The plan also named PostgreSQL panels for per-run progress, and those are not built: use `shadowlane status` and the report.
- It shows the system, not a run's result. Regression rates and intervals are in the report.
- Every query was run against Prometheus 3 with data from the demo, and the dashboard was opened in Grafana 13.4. It has not been loaded through the sidecar in a cluster.
- A test fails when the dashboard names a metric the code no longer declares.

## Traces

Tracing is off until the process finds an OTLP endpoint in its environment. With the chart:

```yaml
tracing:
  endpoint: http://otel-collector.observability:4318   # OTLP over HTTP
  sampler: parentbased_traceidratio
  samplerArg: "0.1"
networkPolicy:
  tracingEgressTo:
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: observability}}
```

Outside the chart, set `OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`. Headers, timeouts and the sampler come from the standard `OTEL_*` variables. The service names are `shadowlane-proxy` and `shadowlane-worker`, and `OTEL_SERVICE_NAME` overrides them.

### Spans

| Span | Made by | Parent | Links to |
|---|---|---|---|
| `shadowlane.capture` | proxy, in the capture pool | none | the caller's span, when the request had a `traceparent` header |
| `shadowlane.member` | worker, once per attempt to carry a run member forward | none | the capture span of the member's trace |
| `chat <model>` | worker, one per candidate or judge call | `shadowlane.member` | |

- **Serving traces gain no spans.** The capture span starts a trace of its own and links to the caller's span. It does not join the caller's trace, and the proxy does not change the `traceparent` header it forwards to the stable model.
- **The capture span is made after the response has ended**, in the background pool, so tracing adds nothing to the serving path. Its start time is the arrival of the request.
- **Only requests that reached the capture pool have a capture span.** Requests that were not sampled, found no free slot or ended early are counted in the metrics and the report, and have no span.
- **A capture span's identity is derived from the trace ID**, as a hash. The worker computes the same identity to link to it, so the database stores no span identifiers.
- **Candidate and judge calls carry `traceparent`**, so a model server that traces its requests continues the worker's trace.
- A full export queue drops spans. It never blocks the proxy or the worker.

### Attributes

| Attribute | On | Value |
|---|---|---|
| `shadowlane.trace.id` | capture, member | The trace ID, the one a report's drill-down shows |
| `shadowlane.capture.result` | capture | The funnel event: `stored`, `store_error`, `circuit_open`, or the reason the capture was excluded |
| `shadowlane.capture.admitted_runs` | capture | How many open runs admitted the trace |
| `shadowlane.route` | capture | The configured route alias |
| `shadowlane.run.id`, `shadowlane.run.name` | member | The run |
| `shadowlane.outcome`, `shadowlane.reason` | member | The terminal outcome, on the attempt that reached one |
| `shadowlane.role` | call | `candidate` or `judge` |
| `gen_ai.operation.name` | call | `chat` |
| `gen_ai.request.model` | capture, call | The model name in the request |
| `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens` | call | Token counts, when the server reported them |
| `error.type` | call | The error class of a failed call |

The `gen_ai.*` names follow the OpenTelemetry GenAI semantic conventions, which are still in development. They are defined in one file, [`internal/telemetry/telemetry.go`](../internal/telemetry/telemetry.go).

### What was checked

- An end-to-end test records every span of a shadow run and checks the links, the parents, the attribute allow-list and that no attribute carries prompt text.
- A test receives the export over OTLP/HTTP on a local server.
- `make demo-local` was run once with an OTLP receiver on the same machine. It received 200 capture spans, one per request, and the worker's member and call spans.
- No tracing backend was used. The spans have not been looked at in Tempo, Jaeger or a vendor's UI, and the latency benchmark was not repeated with tracing on.
