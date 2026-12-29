# shadowlane: architecture plan (Fable 5.2)

Written 2026-12-29, independently of `astra-plan.md`. Nothing here is built or measured. Items marked *unverified* are assumptions for the M0 spike.

## 1. Problem and non-goals

**Problem.** A team wants to change what serves its LLM traffic: a new model, a smaller quantization, a rewritten system prompt, different engine flags. Offline eval sets do not look like production traffic, and a canary exposes real users to the candidate. The safe test is to give the candidate real requests while users keep getting the stable answer, then answer three questions with numbers: is it worse, is it cheaper, is it slower.

**The thesis of this plan: mirroring is a commodity, the verdict is not.** Section 2 shows that sending a copy of a request to a second model is already a config flag in several gateways. What nobody ships as open source is the part after the copy: paired capture of both answers, a judge whose error is measured, a regression rate with a confidence interval, and a machine-readable decision a release gate can act on. shadowlane is built around that verdict. Its proxy is the default capture source, not the product.

**Non-goals.**

- Not an LLM gateway: no provider routing, fallback, key management, rate limiting, caching or budgets for user traffic.
- Not a canary controller. It never sends a candidate answer to a user and never shifts traffic. It produces a decision; something else (Argo Rollouts, a human) acts on it.
- Not an eval framework for hand-written datasets. Input is real traffic, live or recorded.
- Never executes tool calls, for either arm.
- No web application. The UI is a static HTML report and a Grafana dashboard.
- Not multi-tenant. One installation is one trust domain; a tenant tag exists only for filtering and opt-out.
- First release speaks only the OpenAI chat completions API (`POST /v1/chat/completions`). Everything else passes through uncaptured.

## 2. Prior art and gap

Checked by web search on 2026-12-29. Vendor pages are self-descriptions; I read the LiteLLM and Future AGI docs and the Envoy issue, and only search summaries for the rest.

| Project | What it has | What it lacks for this job |
|---|---|---|
| LiteLLM `silent_model` | Mirrors each request to one or more silent models in the background, including streamed chat completions (v1.103+). Results go to logging callbacks (Langfuse, S3, Prometheus) tagged `is_silent_experiment` | No sampling rate in the docs, no pairing or comparison, no judge, no statistics. Judging is "write your own callback" |
| Portkey | `mirror` routing strategy; mirror response logged separately (third-party description, *unverified* in Portkey's own docs) | Scoring engine and statistics are left to the user |
| TrueFoundry | Blog posts describe shadow mode with an optional judge | Commercial platform; the feature is not in the public gateway docs I found (*unverified*) |
| Future AGI Agent Command Center | `routing.mirror` with sampling and stored results | Non-streamed requests only; no judge on the mirror; stores no cost; no replay |
| Envoy Gateway / Gateway API | `HTTPRequestMirrorFilter` | The mirror response is discarded by design, so there is nothing to compare |
| Envoy AI Gateway | Issue #2137 (open since 2026-05, PR #2205 open, marked stale 2026-12-24) proposes `mirrors` on `AIGatewayRouteRule` | Not released; same discard problem |
| Alibaba ACK, Tencent, Snowflake, Together AI | Managed shadow/mirror features | Cloud-specific or hosted |
| Fireworks Eval Protocol | Open-source offline replay of Langfuse traces to a challenger, pairwise judge in both orders | Offline only; win rates without confidence intervals; no latency or cost comparison; no gate output |
| OpenRouter cookbook | A replay script with a blind judge and a cost column | A script, not a system |
| Diffy, GoReplay | Classic HTTP shadow/replay with response diffing | Byte or field diffs are meaningless for non-deterministic text |

**The gap, stated honestly.** Mirroring exists everywhere, and offline replay with a pairwise judge exists once (Eval Protocol). The open gap is narrow and specific:

1. **A closed loop in one self-hosted tool:** capture, pair, judge, statistics, decision. Today that is a gateway plus a logging stack plus a notebook.
2. **A verdict with error bars:** regression rate with a confidence interval, judge agreement on a labelled set, a measured noise floor, and a three-state decision (pass, fail, inconclusive).
3. **Streaming-faithful measurement of both arms** (TTFT, tokens per second) under comparable conditions.
4. **Explicit safety for tool calls and PII**, which the gateway features do not describe.
5. **A gate-ready export.** Nothing found emits a decision document that Argo Rollouts can consume.

**What could close the gap.** LiteLLM adding a judge callback and a report would cover most of points 1 and 2 for LiteLLM users. The defence is to stay source-agnostic: in v0.2 shadowlane ingests pairs produced by LiteLLM or any other mirror and still owns the verdict. If that happens before v0.1, the right move is to ship the analysis plane as the product and demote the proxy to an example.

## 3. Components

Two planes, two images. Go where latency matters, Python where the eval and statistics libraries live.

```mermaid
flowchart LR
  U[Client] -->|/v1/chat/completions| P[proxy · Go]
  P -->|stream passthrough| S[Stable LLM]
  S --> P --> U
  P -. async, bounded, drop on full .-> Q[(NATS JetStream)]
  R[replay · Go Job] -->|paced jobs| Q
  Q --> W[worker · Go]
  W -->|own credentials, never user's| C[Candidate LLM]
  W -->|redact, then write| CH[(ClickHouse)]
  R -->|read stored requests| CH
  J[judge · Python] -->|read pairs, write verdicts| CH
  J -->|redacted text only| JM[Judge LLM]
  A[analysis API + report · Python] --> CH
  A --> O1[report.html / report.json]
  A --> O2[decision.json / metrics]
  O2 --> G[Release gate, e.g. Argo Rollouts]
  CH --> GF[Grafana]
```

| Component | Language | Role |
|---|---|---|
| `proxy` | Go | Inline reverse proxy. Passes requests and SSE streams through untouched, tees bytes into a bounded buffer, hands a capture record to an in-memory queue. No synchronous I/O other than the stable upstream |
| `worker` | Go | Consumes jobs, calls the candidate with the same body (plus configured overrides), measures TTFT and usage, redacts, writes both arms to ClickHouse |
| `replay` | Go (Job) | Reads stored requests (ClickHouse or JSONL), publishes them as jobs with pacing and budgets |
| `judge` | Python | Deterministic checks, then pairwise LLM judge on what is left. Writes verdicts |
| `analysis` | Python | Statistics, report (HTML and JSON), decision document, small read-only HTTP API |
| `mockllm` | Go | Deterministic fake OpenAI server with fault injection. Used by tests, benchmarks and the fast demo |

Go pieces are one binary with subcommands (`shadowlane proxy|worker|replay|bench|mockllm`). Python pieces are one package (`shadowlane-analysis judge|calibrate|report|serve`), managed with `uv`.

## 4. Data flow

### 4.1 Shadow mode

1. Client calls the proxy. The proxy reads the request body (capped, default 1 MiB), decides by deterministic hash of the request ID whether this request is sampled for each matching experiment, and forwards it to the stable upstream unchanged.
2. The stable response is copied to the client with immediate flush. The same bytes are appended to a per-request capture buffer (a memcpy). The proxy records time of first byte, first content token and last byte.
3. When the response ends, the proxy builds a capture record (request body, raw stable response bytes, timings, allow-listed headers) and offers it to a bounded in-memory channel. If the channel is full the record is dropped and a counter increments. The user request is already finished.
4. A publisher goroutine sends records to the JetStream stream `SHADOW`. This stream uses memory storage, a short max age (15 min) and discards old messages, so raw prompts never touch disk and a backlog sheds itself (*discard semantics unverified*).
5. A worker takes the job, parses the stable SSE bytes into a message, calls the candidate with the same `stream` flag, reads to the end under a timeout and byte cap, and parses the candidate response the same way.
6. The worker redacts request and both responses with one placeholder mapping, then writes `requests` and two `responses` rows to ClickHouse.
7. The judge polls for pairs without a verdict under the current judge configuration, runs checks, calls the judge model where needed, writes `verdicts`.
8. The analysis service recomputes the report and decision for each active experiment on an interval and serves them.

The candidate is called *after* the stable response completes, not concurrently. Quality comparison does not need concurrency, and it lets one worker pool and one queue serve both modes. The cost is that shadow-mode latency compares stable under production load with candidate under shadow load. The report says so, and replay with both arms is the mode for latency claims.

### 4.2 Replay mode

1. `shadowlane replay --experiment X --from ... --to ...` selects stored requests, prints a dry-run estimate (requests, tokens, candidate cost, judge cost) and stops unless `--yes` or within budget.
2. It publishes jobs to the stream `REPLAY` (file storage, no discard, durable) with pacing: `asap`, fixed rate, or original inter-arrival times scaled by a factor.
3. Arms: `candidate` compares the new answer with the recorded stable answer. `both` re-runs stable too, so both answers come from the same stored prompt under the same load. `both` is the default when the stored prompts are redacted (section 8) and is required for latency claims.
4. From there the flow is steps 5 to 8 of shadow mode. A replay is a bounded **run**; a shadow experiment is an open-ended run cut into windows.

Replay with `stable` as both arms is an **A/A run**. It measures how often the judge reports a regression when nothing changed. Every report shows this noise floor next to the candidate's rate.

## 5. Tech stack choices

| Choice | Reason | Rejected |
|---|---|---|
| Standalone Go reverse proxy | Full control over SSE flushing and capture; one static binary; no Envoy needed for the kind demo. The hot path is `httputil.ReverseProxy` plus a tee | **Envoy ext_proc first:** streamed body processing modes are intricate, the demo would need Envoy Gateway, and the author's `streamguard` already demonstrates ext_proc. Planned as a v0.2 capture adapter sharing the same capture package. **Gateway API mirror filter:** discards the mirror response, and a mirror target never sees the stable answer |
| NATS JetStream between proxy and worker | Decouples candidate slowness from user-facing pods; gives backpressure, rate limiting and lag as a metric; replay reuses the same consumer path. One small binary | **Goroutines in the proxy calling the candidate:** fewest parts, but a slow CPU candidate piles work into the pods that serve users. **Kafka/Redpanda:** too heavy for kind and for one maintainer |
| ClickHouse for traces, results, reports | TTL is retention policy as DDL; quantile functions for latency; Grafana data source; append-only writes fit the model. Verdicts and reports are new rows, never updates | **Postgres:** fine at demo scale, weaker for percentile queries over millions of rows and no native TTL. **Parquet on S3 + DuckDB:** attractive for replay archives, deferred to v0.2 as an export target |
| Judge polls ClickHouse, no second queue | The store is the source of truth. Re-judging old pairs with a new rubric or judge model is a new `judge_run` over the same rows, with no candidate calls | A `JUDGE` stream: one more thing that can disagree with the store |
| Python for judge, statistics, report | scipy/statsmodels give correct intervals and tests for free; the eval ecosystem is Python; LLMOps hiring managers expect it | All-Go: one toolchain, but hand-rolled statistics is a credibility risk |
| llama.cpp server for the demo | OpenAI-compatible, streams, runs GGUF quantizations on CPU. Quantization A vs B of one model is a real change with a real quality and speed difference | vLLM-CPU: slower to start and heavier in kind. Works as any OpenAI-compatible endpoint, not the default |

## 6. API and config surface

**No operator in v0.1.** An experiment is a YAML document with a Kubernetes-style schema, mounted from a ConfigMap and reloaded on change. In v0.2 the same schema becomes a real CRD with status conditions. The operator is commodity work; the four to eight weeks go to capture, judge and statistics, which are the parts that differentiate.

```yaml
apiVersion: shadowlane.dev/v1alpha1
kind: Experiment
metadata:
  name: qwen-q4-vs-q8
spec:
  mode: shadow                       # shadow | replay
  match:
    route: chat                      # a route defined in the proxy config
    models: ["qwen-stable"]
  candidate:
    url: http://llama-candidate:8080
    model: qwen-q4                   # rewrites the model field
    overrides: {}                    # JSON merge patch on the body: system prompt, params
    credentialsSecretRef: {name: candidate-api-key}
    timeout: 60s
    external: false                  # true is required to send traffic outside the cluster
  sampling: {rate: 0.2}
  limits: {maxConcurrency: 4, maxRequestsPerMinute: 60, maxTokensPerDay: 2000000, maxSamples: 5000}
  capture:
    mode: opt-out                    # opt-out | opt-in
    optOutHeader: x-shadowlane-optout
    maxBodyBytes: 1048576
    redaction: {enabled: true, detectors: [email, phone, card, iban, ip, secret, jwt]}
    retention: {payloads: 168h, metadata: 2160h}
  replay:
    arms: both                       # candidate | both
    pacing: {mode: original, speed: 2.0}
  judge:
    endpointSecretRef: {name: judge-endpoint}
    model: judge-model
    order: swap-confirm              # randomized | swap-confirm | both
    sampleRate: 1.0
    budgetUsd: 5
  policy:
    maxRegressionRate: 0.05
    confidence: 0.95
    minSamples: 500
    maxP95TtftIncreaseMs: 100
    maxCostIncreasePct: 0
  pricing:
    stable: {inputPerMTok: 0.20, outputPerMTok: 0.20}
    candidate: {inputPerMTok: 0.15, outputPerMTok: 0.15}
```

The proxy has a separate static config (listen address, routes and stable upstreams, buffer sizes, NATS URL). The stable upstream belongs to the data path, not to an experiment.

**Read-only HTTP API (analysis service):**

| Route | Returns |
|---|---|
| `GET /v1/experiments` | Names, modes, current decision status |
| `GET /v1/experiments/{name}/decision` | Decision document (below) |
| `GET /v1/experiments/{name}/report` | Full report JSON; `report.html` for the page |
| `GET /v1/experiments/{name}/pairs?outcome=candidate_worse` | Drill-down rows |

**Decision document** (JSON Schema published in `api/`, versioned; this is the contract for the release gate):

```json
{
  "apiVersion": "shadowlane.dev/v1alpha1",
  "kind": "Decision",
  "experiment": "qwen-q4-vs-q8",
  "runId": "01JG...",
  "mode": "replay",
  "window": {"from": "2026-12-28T00:00:00Z", "to": "2026-12-29T00:00:00Z"},
  "samples": {"captured": 10000, "paired": 9950, "judged": 9950, "excluded": {"stable_incomplete": 31, "candidate_error": 19}},
  "quality": {
    "regressionRate": {"estimate": 0.031, "ciLow": 0.028, "ciHigh": 0.035, "method": "wilson", "confidence": 0.95},
    "improvementRate": {"estimate": 0.027},
    "noiseFloor": {"estimate": 0.011, "source": "aa-run 01JF..."},
    "netLossPValue": 0.21
  },
  "latency": {"ttftMs": {"p95": {"stable": 310, "candidate": 350, "delta": 40, "ci": [22, 61]}}},
  "cost": {"deltaPct": -22.0, "basis": "price-table"},
  "judge": {"model": "judge-model", "promptHash": "sha256:...", "goldenKappa": 0.82, "positionFlipRate": 0.06, "costUsd": 3.90},
  "decision": {"status": "pass", "reasons": [], "samplesNeeded": 0}
}
```

`status` is `pass`, `fail` or `inconclusive`. Argo Rollouts can read this today through its `web` metric provider with a JSONPath, with no plugin (*unverified against the current Argo Rollouts version*). The same values are exported as Prometheus gauges.

## 7. Streaming and tool calls

### 7.1 Streaming

- **Stable path is byte-transparent.** The proxy does not parse, reorder or inject anything into the stream. SSE parsing happens in the worker, off the request path.
- **Timing.** The proxy timestamps response headers, each chunk boundary it sees, and the end. The worker derives TTFT as the time of the first chunk carrying non-empty content or a tool-call delta. The candidate call uses the same definition.
- **Usage.** The proxy does not add `stream_options.include_usage` to the user's request by default, because it adds a final chunk some clients mishandle. If the stable stream carries no usage, token counts are estimated and flagged `usage_estimated`. The candidate call always asks for usage.
- **Assembly.** Content deltas are concatenated; tool-call deltas are assembled by index; `finish_reason` is kept.
- **Client disconnects.** A stream cut by the client is stored with `complete=false` and excluded from quality comparison. Its request can still be replayed.
- **Limits.** Capture stops at a byte cap and marks the record truncated. The stream to the user is never cut by capture.

### 7.2 Tool calls

The rule: **shadowlane compares tool calls as data and never executes one.**

- The candidate receives the same `messages` array the stable model received, including earlier tool results that the real application produced. Its answer is one model turn. If that turn is a tool call, it is stored and compared; nothing runs it.
- **Deterministic comparison first:** same call or text mode, same function names in the same order, arguments valid against the JSON Schema in `tools`, arguments equal after canonicalization. Equal calls are a tie without a judge call. Different arguments go to the judge with a tool-specific rubric.
- **The remaining risk is a candidate endpoint that is itself an agent** and executes tools server-side. Three guards: requests carrying server-side tool types are not mirrored; the worker's NetworkPolicy allows egress only to the candidate Service, NATS and ClickHouse; the chart ships an optional egress-deny NetworkPolicy for the candidate pods.
- **Limit, stated in the report:** each turn is judged given the *stable* conversation history. That is a valid single-step comparison and not an end-to-end agent trajectory comparison.
- **v0.2:** recorded-tool replay. If the candidate makes the same call the trace recorded, feed back the recorded result and continue; if it makes a different call, stop and mark the trajectory diverged.
- The user's `Authorization` header is never forwarded to the candidate and never stored. Headers are captured by allow-list.

## 8. PII and security model

Stored prompts are the most sensitive dataset this tool creates. The model is built on one tension: **the candidate needs the original prompt to give a comparable answer, but long-lived storage should not hold it.**

| Stage | Holds | Control |
|---|---|---|
| Proxy memory | Raw request and response | Bounded buffers; nothing logged |
| `SHADOW` stream | Raw, for minutes | Memory storage, 15 min max age, TLS and NATS auth |
| Worker to candidate | Raw | Candidate must be in-cluster unless `external: true` |
| ClickHouse | **Redacted** request and both responses | Redaction before write; TTL on payload columns (default 7 days) and on metadata (90 days) |
| Judge model | Redacted text | Reads only from the store, so it cannot see raw text by construction |
| Report | Redacted excerpts | `--no-payloads` produces a shareable report with numbers only |

- **Redaction (v0.1):** regex and checksum detectors for email, phone, card (Luhn), IBAN, IP, JWT and common secret formats. One mapping per pair, so the same value becomes the same placeholder (`<EMAIL_1>`) in the request and both answers and the judge can still follow references. This catches structured identifiers and not names or addresses, and the docs say so. NER-based detection (Presidio) is a v0.2 plugin.
- **Replay of redacted prompts** runs both arms by default, since the recorded stable answer saw the raw prompt and the candidate would not.
- **Faithful replay of raw prompts (v0.2):** an optional raw vault with envelope encryption (KMS or Vault transit) and a retention of hours, deleted by dropping the key.
- **Opt-out and opt-in:** per request by header, per route or tenant in config. An opted-out request is proxied with metrics only.
- **Erasure:** delete by tenant tag or hashed user ID (`shadowlane forget`, v0.2; documented SQL in v0.1).
- **Access:** separate ClickHouse users for worker (insert), judge (read pairs, insert verdicts) and Grafana (views without payload columns).
- **Secrets:** Kubernetes Secrets by reference only (`existingSecret`), with an External Secrets Operator and Vault example. No keys in experiment specs.
- **Network:** default-deny NetworkPolicies in the chart for every component.
- **Judge prompt injection:** candidate text can try to instruct the judge. Outputs are delimited and the verdict is structured, deterministic checks are unaffected, and the residual risk is listed.
- **Supply chain:** distroless non-root images, read-only root filesystem, cosign signatures, SBOM, `govulncheck` and Trivy in CI.

## 9. Judge and statistics

### 9.1 Judge pipeline

1. **Tier 0, deterministic, on every pair, free.** Candidate error or timeout; `finish_reason` differences; empty output; JSON validity and schema conformance when `response_format` is set; tool-call comparison (7.2); normalized exact match. Outcomes: hard regression, tie, or "needs judge".
2. **Tier 1, pairwise LLM judge.** Sees the conversation and two answers labelled A and B. Order is assigned by a hash of the pair ID, so it is random but reproducible. Returns JSON: winner (A, B, tie), severity (minor, major), category, one-sentence reason. Temperature 0. The rubric is a versioned file; its hash is stored with every verdict.
3. **Position bias.** Default `swap-confirm`: every non-tie verdict is re-judged with the order swapped, and counts only if both agree; otherwise the pair is `disputed`. This spends the second call only where a verdict matters and is symmetric between wins and losses. `both` judges every pair twice; `randomized` judges once.
4. **A regression** is a tier-0 hard regression or a confirmed "candidate worse" at or above the configured severity.

### 9.2 Measuring the judge

- **Golden set.** A labelled set of pairs in the repository (about 150, built from seeded degradations: truncation, wrong fact, wrong language, broken format, refusal) plus any the user adds. `calibrate` reports agreement, Cohen's kappa, and the judge's false-positive and false-negative rates for the regression class.
- **Position flip rate:** the share of swap-confirm pairs where the verdict changed with order.
- **Noise floor:** the regression rate of an A/A run (4.2).
- **Seeded-regression recovery:** `mockllm` degrades a known share of candidate answers; the pipeline must recover that share within its interval. This is an end-to-end test in CI and a published number.
- All four appear in every report. A report without them is not trustworthy and the tool should not let the user forget that.

### 9.3 Statistics

- **Regression rate:** Wilson score interval. Excess over the noise floor: difference of proportions with a Newcombe interval.
- **Direction:** exact binomial test on confirmed wins against confirmed losses (ties dropped), which answers "is the candidate worse more often than it is better".
- **Decision:** non-inferiority. `pass` if the interval's upper bound is at or below `maxRegressionRate` and the latency and cost limits hold. `fail` if the lower bound is above it or a limit is clearly broken. Otherwise `inconclusive`, with the number of additional samples needed for the interval to clear the threshold.
- **Sample size up front:** n ≈ z²·p(1−p)/d². For an expected 3% rate and ±1 point at 95%, about 1,100 judged pairs. The replay dry run prints this.
- **Peeking.** Re-evaluating a growing sample until it passes inflates false passes. v0.1 decides on fixed windows of at least `minSamples`. Sequential methods (confidence sequences) are v0.2.
- **Latency:** p50/p95/p99 of TTFT, total time and tokens per second per arm; paired bootstrap interval on the difference.
- **Cost:** tokens times a per-model price table. For self-hosted models this is a modelled figure and is labelled as such.
- **Strata:** by route, tenant tag, tool use and input-length bucket, with a warning when the overall result hides a stratum that fails.

### 9.4 Cost control

Sampling rate; worker concurrency and requests per minute; tokens per day on the candidate; judge budget in dollars with a hard stop (`BudgetExhausted`); judge sample rate; tier 0 removing identical pairs before any judge call; exact-duplicate requests judged once and weighted; `maxSamples`; replay dry-run estimate.

## 10. Observability

- **Prometheus metrics.** Proxy: requests, added latency histogram, capture drops by reason, in-flight, publish failures. Worker: jobs, lag (now minus capture time), candidate errors, tokens, budget left. Judge: verdicts by outcome, cost, parse failures. Experiment gauges: regression rate with bounds, samples, decision status.
- **OpenTelemetry traces.** The proxy continues an incoming `traceparent`. The worker's candidate span is a span *link* to the original trace, not a child, so production traces are not polluted. Spans use the GenAI semantic conventions (*their stability status is unverified*).
- **Logs:** structured JSON, never bodies.
- **Grafana:** one dashboard shipped in the chart (mirror health, experiment status, cost), using Prometheus and ClickHouse.
- **Export for the gate:** decision JSON over HTTP, the same values as metrics, report JSON as an artifact.

## 11. Deployment

- **Helm chart** `charts/shadowlane`: proxy (2 replicas, PDB, topology spread), worker, judge, analysis, optional `mockllm`. NATS and ClickHouse as optional dependencies, off for bring-your-own. ServiceMonitor, dashboard ConfigMap, NetworkPolicies, `existingSecret` everywhere.
- **kind demo:** `make demo` creates a cluster, installs the chart with `values-demo.yaml`, starts two llama.cpp servers and a traffic generator. Three tiers: `make demo-mock` (about a minute, no model download, what CI runs), `make demo` (small GGUF, a few minutes), `make demo-full` (larger sample, the published numbers).
- **Terragrunt on EKS:** `deploy/terraform/modules/shadowlane` (namespace, Helm release, IRSA for a report bucket) and `deploy/terragrunt/live/dev/{vpc,eks,addons,shadowlane}` on the community VPC and EKS modules. CPU node group by default, optional GPU group variable. An Argo CD `Application` as the GitOps alternative to the Helm release. `make eks-up` and `make eks-down`, with an estimated daily cost in the README.

## 12. Repository layout

```text
cmd/shadowlane/        proxy | worker | replay | bench | mockllm
internal/              proxy, sse, capture, queue, candidate, redact, store, replay, config, telemetry
api/v1alpha1/          Experiment types, decision and report JSON Schemas
analysis/              Python package: checks, judge, stats, report, api; golden/; tests/
charts/shadowlane/     chart, values-demo.yaml, dashboards/
deploy/                kind/, terraform/modules/, terragrunt/live/, argocd/
demo/                  traffic generator, prompt corpus, model pins
examples/              argo-rollouts/ AnalysisTemplate, external-secrets/
test/                  e2e/, chaos/
docs/                  plans/, decisions.md, threat-model.md, statistics.md, benchmarks/
```

## 13. Scope

### 13.1 v0.1 in eight weeks, with a four-week cut

| Week | Deliverable | Exit test |
|---|---|---|
| 0 (3 days) | Spike: llama.cpp SSE, usage and tool-call format; JetStream discard behaviour; ClickHouse footprint in kind; demo model pins | Assumptions in this plan confirmed or changed |
| 1 | Proxy passthrough with SSE capture; `mockllm`; `bench` | Overhead number: added p99 TTFT with capture on, against direct |
| 2 | NATS publish, worker, candidate call, ClickHouse schema, redaction | Chaos test: kill NATS, candidate and ClickHouse under load; zero failed user requests |
| 3 | Tier-0 checks, pairwise judge, golden set, `calibrate` | Kappa and flip rate reported on the golden set |
| 4 | Statistics, HTML and JSON report, decision; `make demo` on kind | **Four-week cut: shadow mode demo end to end** |
| 5 | Replay with pacing, budgets and dry run; A/A run; seeded-regression recovery | Pipeline recovers a seeded 5% regression within its interval |
| 6 | Chart hardening, dashboard, OTel traces, decision endpoint, Argo Rollouts example | `helm install` on a clean cluster passes e2e |
| 7 | Terragrunt EKS path; full demo run on EKS | Published numbers with the commands to reproduce them |
| 8 | Docs, threat model, recorded demo, signed release | v0.1.0 tagged |

### 13.2 v0.2 and later

`Experiment` as a CRD with a controller; ext_proc capture adapter; ingest of pairs from LiteLLM and OTel traces; recorded-tool trajectory replay; raw vault with envelope encryption; Presidio detector; sequential testing; judge-error-corrected rates; `/v1/responses` and Anthropic Messages APIs; Parquet export; several candidates per experiment.

## 14. The README demo

```console
$ make demo
kind cluster up · chart installed · stable=qwen Q8 · candidate=qwen Q4
sending 300 requests through the proxy (20% contain synthetic PII, 15% use tools)...

$ make chaos            # kills the candidate and NATS while traffic runs
user-facing errors: 0 · added p99 TTFT: 0.4 ms · mirror drops: 37 (counted, not hidden)

$ make report
shadowlane report · qwen-q4-vs-q8 · 300 requests mirrored, 296 paired
  quality   3.4% regressions (95% CI 1.9–6.1%) · noise floor 1.0% · 2.7% improvements
  judge     kappa 0.81 on golden set · position flips 6%
  cost      −22% · latency p95 TTFT +40 ms (CI +12…+71)
  decision  INCONCLUSIVE: need ~420 more samples to clear the 5% limit

$ make replay           # replays the stored traffic at 2x until the interval is decisive
  decision  PASS
$ open report.html      # click a regression: prompt, both answers, judge reasoning, redactions shown
```

The numbers above are illustrative. The demo is strongest when it shows three things a gateway flag does not: users are unaffected when the mirror breaks, the tool admits when it does not know yet, and every regression can be opened and read.

## 15. Risks

| Risk | Mitigation |
|---|---|
| A gateway adds judging and the gap closes | Source-agnostic verdict layer; ingest adapters in v0.2; say so in the README |
| Judge is wrong or biased | Deterministic checks first, swap-confirm, golden-set agreement, noise floor, all shown in the report |
| Small CPU judge is weak in the offline demo | Any OpenAI-compatible judge by env var; published numbers use a strong judge; the golden-set score makes the weakness visible |
| Scope for one person | No operator, no UI, one API, one queue, one store in v0.1; four-week cut defined |
| CPU demo is slow | Mock tier for CI and impatient readers; recorded full run |
| Inline proxy is a new failure point | Byte-transparent path, two replicas, chaos test on every PR; ext_proc adapter later for teams that will not add a hop |
| Prompt store leaks | Redaction on by default, TTL, no raw text on disk, payload-free views for dashboards |
| Shadow latency is misread | Report labels load conditions; replay with both arms for latency claims |
| Repeated looks inflate passes | Fixed windows in v0.1, sequential tests in v0.2 |
| OpenAI API moves to `/v1/responses` | Parser isolated in one package; second API in v0.2 |

## 16. Skills it demonstrates

Go networking under a latency budget (reverse proxy, SSE, backpressure, load shedding); Kubernetes packaging and hardening (Helm, NetworkPolicy, PDB, kind, EKS); Terraform and Terragrunt; GitOps with Argo CD and a release-gate integration; NATS JetStream and ClickHouse data modelling; OpenTelemetry and Prometheus for LLM workloads; LLM evaluation with measured judge error; applied statistics for release decisions; privacy and threat modelling; LLM cost engineering; signed, reproducible releases.

## 17. Open points I am least sure of

1. Python for the analysis plane against all-Go.
2. No operator in v0.1.
3. Calling the candidate after the stable response instead of concurrently.
4. Redacting before storage, which makes faithful replay of raw prompts a v0.2 feature.
5. The related gate project: an eval-gated rollout gate that is not built yet. A model-weights supply-chain gate is a different project. The decision contract here is written for the rollout gate.
