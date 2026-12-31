# shadowlane: architecture

> This document is the plan. [README.md](README.md#what-is-built-and-what-is-not) lists what v0.1 contains today and where it differs: payloads stored as text, prices declared inline in the run spec, and tracing that differs from section 10: the capture span links to the caller's span and does not join its trace, and there is no run summary event ([docs/observability.md](docs/observability.md)). The Terraform module exists and has not been applied to an AWS account.

Written 2026-12-29 from two independent plans, [`docs/plans/fable-plan.md`](docs/plans/fable-plan.md) (Claude Fable 5.2) and [`docs/plans/astra-plan.md`](docs/plans/astra-plan.md) (GPT-6.3 Astra). Every point where they disagreed is recorded in [`docs/decisions.md`](docs/decisions.md). Nothing here is built or measured. Every performance figure is a target, and every example result is invented. Section 18 lists what was not verified.

## 1. Problem and non-goals

**Problem.** A team wants to change what serves its LLM traffic: a new model, a smaller quantization, a rewritten system prompt, different engine flags. Offline eval sets do not look like production traffic, and a canary exposes real users to the candidate. shadowlane gives the candidate real requests while users keep getting the stable answer, then answers three questions with numbers: which requests got worse and how often, what the change saves, and what it costs in latency.

**The serving promise.** A client receives only the stable upstream's response or a proxy error. Nothing produced by the candidate, the judge, the store or telemetry can reach a client or make a client wait.

A literal "zero added latency" claim for an inline proxy is not testable. The promise is narrower and is tested: the serving path never waits for capture capacity, storage, the candidate, the judge or telemetry delivery; the work on the serving path is bounded; and the measured cost of the extra hop is published, including under failure (section 14).

**Non-goals for v0.1.**

- Not an LLM gateway: no provider translation, backend selection, fallback, key management, rate limiting or caching for user traffic.
- Not a canary controller. It never serves a candidate answer and never shifts traffic. It has no Kubernetes promotion permissions.
- Not an agent runtime. It never executes a tool call. The unit of comparison is one model call with its recorded history, so a better next message does not prove a better end-to-end agent.
- Not a general model benchmark or an eval framework for hand-written datasets. Results describe one workload under one rubric.
- No web application, no operator, no custom resource, no public write API.
- No multi-tenancy. One installation serves one trust domain.
- One API: OpenAI-compatible `POST /v1/chat/completions`, one text choice, client-side function tools. No Responses API, Anthropic Messages API or multimodal input.

## 2. Prior art and gap

Checked on 2026-12-29 by web search and by reading the pages named below. These are documented capabilities; nothing was installed or run.

| Project | What it does | What it does not do (as documented) |
|---|---|---|
| [LiteLLM Lens, model optimizations](https://docs.litellm.ai/docs/proxy/lens/model-optimizations) | Shadow mode replays the final model call of sampled traces after completion, scores the original and candidate answers with the same judge and rubric, compares cost and duration, and recommends using a 95% normal-approximation lower bound. Also has live and offline modes | Requires LiteLLM as the gateway. The page does not mention TTFT, judge calibration, position bias, redaction, a dollar budget, or any export beyond CSV. Licence not stated on the page |
| [LiteLLM `silent_model`](https://docs.litellm.ai/docs/traffic_mirroring) | Mirrors each request to silent models in the background, including streamed chat completions; results go to logging callbacks | No pairing, judge or statistics |
| [EvalShift CLI](https://github.com/evalshift/evalshift-cli) (19 stars, Apache-2.0, Python) | Offline replay of captured prompts on current and candidate models, tool-call checks, pairwise judge, paired tests with 95% intervals, a policy gate with an exit code and `report.json` | Capture is through an application SDK. No live shadowing or serving-path component |
| [Fireworks Eval Protocol](https://fireworks.ai/blog/traces-are-all-you-need) | Offline replay of Langfuse traces with a pairwise judge in both orders | Win rates without intervals; no latency or cost |
| TrueFoundry | [Blog posts](https://www.truefoundry.com/blog/agent-gateway-series-part-7-of-7-agent-devops-ci-cd-evals-and-canary-deployments) describe shadow duplication with an optional judge | Commercial; the packaged feature boundary was not verified |
| Portkey | [Log replay](https://portkey.ai/docs/product/observability/logs) reopens one request in a playground. A `mirror` routing strategy is described by a third party only | Manual replay; automatic paired scoring not found |
| Future AGI Agent Command Center | [`routing.mirror`](https://docs.futureagi.com/docs/command-center/features/shadow-experiments) with sampling and stored results | Non-streamed requests only; no judge on the mirror; no replay |
| Envoy Gateway, Envoy AI Gateway | [`HTTPRequestMirrorFilter`](https://gateway.envoyproxy.io/docs/tasks/traffic/http-request-mirroring/); an open proposal ([issue #2137](https://github.com/envoyproxy/ai-gateway/issues/2137), stale since 2026-12-24) for mirrors on AI routes | The mirror response is discarded, so there is nothing to compare |
| Alibaba ACK, Tencent, Snowflake, Together AI | Managed shadow or mirror features | Cloud-specific or hosted |

**The gap is small, and the README must say so.** Mirroring is a config flag in several gateways. LiteLLM Lens already does shadow replay with a judge and a cost and latency comparison. EvalShift already does offline replay with a pairwise judge, statistics and a CI gate. A team on LiteLLM should try Lens first. A team that can add an SDK to its application and only needs offline migration tests should try EvalShift first.

What is left for shadowlane is a platform-engineering niche:

1. **Capture with no SDK and no gateway migration.** A small proxy that sits in front of any OpenAI-compatible endpoint, including self-hosted vLLM or llama.cpp, and is deployed like any other Kubernetes workload.
2. **Evidence about the mirror itself.** A published fault matrix showing what the extra hop costs at the client and that killing the store or the candidate does not touch users.
3. **A verdict that shows its own error.** A capture funnel with every lost or excluded call counted, judge agreement on labelled pairs, order sensitivity, a measured noise floor, and an interval on the regression rate.
4. **Streaming-faithful latency** (TTFT) measured the same way on both arms.
5. **A stated privacy and tool-safety model.**
6. **A versioned report contract** that a separate release gate can consume.

No claim that competitors cannot do these. The claim is that this combination, self-hosted and inspectable, was not found in one open-source tool.

**Contribute-or-build check (week 1).** Run Lens and EvalShift on the demo fixtures. If Lens turns out to be open source and covers points 2 to 4, the better project is a set of contributions there plus the report contract, and this plan should be revisited before week 2.

## 3. Components

One Go module, one image, two long-running roles, one PostgreSQL database. Models are external HTTP services.

```mermaid
flowchart LR
  U[Client application] -->|POST /v1/chat/completions| P[proxy]
  P -->|request unchanged| S[Stable LLM]
  S -->|JSON or SSE| P
  P -->|stable response only| U
  P -. non-blocking handoff, drop on full .-> CP[capture pool<br/>parse, sanitize]
  CP -->|sanitized trace + work item,<br/>one transaction| DB[(PostgreSQL)]
  CLI[CLI or Job<br/>open, close, replay, report] --> DB
  DB <-->|leases, budget reservations, results| W[worker]
  W -->|own credential,<br/>one inference call| C[Candidate LLM]
  W -->|blind A/B, both orders| J[Judge LLM]
  CLI --> R[report.json + report.html]
  R -. content-free artifact .-> G[Release gate<br/>separate project]
  P -.-> O[Prometheus, optional OTLP]
  W -.-> O
```

| Component | Role |
|---|---|
| `proxy` | Inline reverse proxy. Forwards requests and streams byte for byte. Copies bytes already flowing through it into preallocated slots. A fixed background pool in the same process parses, sanitizes and persists captures |
| `worker` | Claims work with a lease, calls the candidate, runs deterministic checks, calls the judge, records outcomes. It has no client socket and no route to the stable serving path |
| CLI (`shadowlane`) | `validate`, `migrate`, `open`, `close`, `replay`, `status`, `cancel`, `report`, `inspect`, `purge`. Runs from a workstation with database access or as a Kubernetes Job |
| `fixture` | Deterministic OpenAI-compatible server with scripted streams and injected faults. Used by tests, the benchmark and the default demo |
| PostgreSQL | Traces, runs, work queue, budget ledger, results. The only stateful dependency |

## 4. Data flow

Capture and evaluation are separate. The proxy captures sampled traffic whether or not an experiment exists. A **run** is a frozen experiment: one candidate, one judge configuration, one budget, one set of member traces. Shadow mode and replay mode differ only in how members are chosen, and they share the worker, the scoring and the report.

### 4.1 Shadow mode

```mermaid
sequenceDiagram
  participant U as Client
  participant P as proxy
  participant S as Stable
  participant DB as PostgreSQL
  participant W as worker
  participant C as Candidate
  U->>P: chat completion
  P->>S: same bytes
  S-->>P: SSE chunks
  P-->>U: same chunks, flushed
  Note over P: copy into slot, no waiting
  P-)DB: after the response ends, sanitized trace and work item if a run is open
  W->>DB: claim, reserve budget
  W->>C: rebuilt request
  C-->>W: answer
  W->>DB: sanitized answer, checks, judge results
```

1. The proxy checks route policy and the opt-out header before taking any capture resource. It assigns a random opaque trace ID and samples by hashing that ID with a recorded seed. Prompt contents and client-supplied IDs never influence selection.
2. It forwards to stable immediately. For a sampled request it tries to take a preallocated slot without waiting and copies request bytes, response bytes and arrival timestamps into it. If no slot is free, or a byte cap is hit, capture is abandoned and counted; forwarding continues.
3. When the response ends, the slot is offered to the capture pool on a non-blocking channel. If the pool is saturated the copy is dropped and counted. A client disconnect cancels the stable call and is counted as a partial stream.
4. The capture pool reconstructs the request and answer from the bytes, sanitizes them (section 8), and writes the trace. If a shadow run is open and the trace matches it (stable revision, policy, fidelity), the run membership and work item are inserted in the same transaction. The pool has its own small connection pool, short timeouts and a circuit breaker. There is no disk spool: a crash before commit loses the capture, and the counter shows it.
5. The worker claims the work item, builds a fresh request for the candidate, reserves budget, makes one call, stores the sanitized answer, and scores the pair (section 9).

The candidate is called after the stable response completes, never concurrently. That keeps the failure model simple and avoids paying for calls the client abandoned. The price is that the two arms do not run under the same load, and the report says so next to every latency figure.

A run is opened with `shadowlane open`. The capture pool reads the list of open runs from PostgreSQL on a timer, off the serving path, so opening or closing a run needs no proxy restart. `close` stops admission atomically and lets admitted work drain. The run's deadline is enforced even if nobody closes it. A run is **sealed** when every member has reached a terminal state, and a sealed run is never changed.

### 4.2 Replay mode

1. `shadowlane replay --dry-run` selects complete, unexpired traces of one stable revision and capture policy over a half-open UTC window, optionally filtered by route, stream mode or label. It ranks them by a seeded hash of the trace ID and takes the requested limit, so the sample is not simply the earliest requests.
2. The dry run writes a manifest: ordered trace IDs, input digests, cohort counts, exclusions, expected calls, worst-case spend, the sample size needed for the requested precision, and a plan digest. It sends no inference calls.
3. `shadowlane replay --plan <digest>` applies that plan once. Applying it again returns the same run. If a member has expired or an endpoint alias has changed since the dry run, the plan is rejected. Missing members are never silently replaced.
4. The worker reuses the stored stable answer, timings and usage. It changes only the declared treatment: model, first system message, decoding settings. Quantization and engine flags are properties of a separately deployed candidate server.
5. Scoring and reporting are identical to shadow mode. Replay cannot reproduce the original batching, cache state or load, and historical timings are labelled as such.

**A/A runs.** A run whose candidate is the stable model itself measures how often the pipeline reports a regression when nothing changed. That figure is the **noise floor**, and reports show it next to the candidate's rate. An A/A run must target evaluation capacity, not the replica serving users.

### 4.3 State and failure boundaries

| Table | Holds |
|---|---|
| `traces`, `trace_payloads` | Opaque ID, capture time, expiry, route, stable and policy revisions, fidelity (`exact` or `transformed`), size bucket, timings, usage; sanitized request and stable answer in a separate table partitioned by day, so retention is a partition drop |
| `runs`, `run_members` | Frozen settings and their digest, seed, manifest digest, ordered members, terminal reason per member. A unique key on run and trace prevents duplicate pairs |
| `work` | Stage, due time, lease owner, fencing token, lease expiry. Claimed with `FOR UPDATE SKIP LOCKED` in a short transaction that ends before any HTTP call |
| `attempts`, `budget_ledger` | Reservation, dispatch mark, usage, outcome per stage and judge order |
| `answers`, `verdicts` | Sanitized candidate answer and timings; deterministic and judge outcomes with reason codes |

- Dispatch is marked durably before the HTTP call. A lease that expires before dispatch can be reclaimed. After a dispatch that may have been billed and left no durable answer, the attempt is marked `unknown`, its reservation is kept, and it is not resent. This loses a comparison across a crash and avoids pretending to have exactly-once billing over HTTP.
- Scoring resumes from a committed candidate answer without generating it again.
- Backlog is bounded by a member cap and a deadline per run. Work that cannot finish becomes an explicit expired or cancelled outcome.
- Evaluation has its own CPU limits, connection pools and provider quotas. A model server shared between stable and candidate can still slow users down no matter how asynchronous the proxy is, so latency claims require separate inference capacity.

## 5. Tech stack

| Choice | Reason | Rejected |
|---|---|---|
| Go standard HTTP stack with `httputil.ReverseProxy` | Full control of flushing, deadlines, cancellation and memory in one process. A tiny forwarding surface | **Envoy ext_proc first:** adds a deployment and a body-processing protocol before the first demo; the author's `streamguard` already demonstrates ext_proc. **Gateway API mirror filter:** discards the mirror response and never sees the stable answer |
| Go for worker, judge, statistics and report | The judge is HTTP calls plus strict JSON validation; the statistics are closed-form intervals, an exact binomial test and a bootstrap. One toolchain, one image, one CI pipeline | **Python analysis service:** duplicates serialization, credentials, packaging and tracing. To keep the credibility of a reference implementation, the Go statistics are tested against golden values generated by a pinned SciPy script in `tools/` |
| PostgreSQL (pgx, plain SQL migrations, JSONB payloads) as store and queue | A trace and its work item commit together; budget reservations, deduplication and leases live in the same transactions; one database to run; RDS gives the AWS path a managed target; Grafana reads it without a plugin | **NATS JetStream + ClickHouse:** two more systems, and delivery reconciliation and retention work, before any measured bottleneck. **SQLite:** separate pods cannot share writes |
| Static HTML and JSON from one report model | A run can be reviewed offline and archived by CI. No server means no extra authentication surface | A report API or dashboard service |
| llama.cpp server for the real-model demo | OpenAI-compatible, streams, runs GGUF quantizations on CPU. Two quantizations of one model are a realistic change with a real quality and speed difference | vLLM on CPU: heavier to start in kind. It works as any OpenAI-compatible endpoint |

**When to add the rejected pieces.** A broker, if capture loss persists with a healthy database and batching does not fix it. An analytical store, if reporting measurably interferes with writes. Both sit behind the `store` package boundary.

## 6. Configuration, CLI and contracts

There is no CRD and no controller in v0.1. Configuration is versioned YAML, validated against a published JSON Schema plus semantic checks. Unknown keys, invalid probabilities, unbounded paid runs, inline credentials and ambiguous endpoints are rejected. The documents use Kubernetes-style `apiVersion` and `kind` so the run document can become a real custom resource in v0.2 without a schema change.

**Deployment config** (ConfigMap; changing it rolls the pods):

```yaml
apiVersion: shadowlane.dev/v1alpha1      # group domain is a placeholder
kind: Config
serving:
  stable:
    baseURL: http://llama-stable:8080
    revision: qwen2.5-0.5b-instruct-q8_0   # declared by the operator
  timeouts: {connect: 2s, responseHeader: 30s, streamIdle: 60s}
  passthroughOtherPaths: true              # /v1/models, /v1/embeddings: forwarded, never captured
  injectStreamUsage: false                 # see section 7.1
capture:
  enabled: false                           # off until the operator turns it on
  sampleFraction: 0.2
  samplingSeed: 20261229
  optOutHeader: X-Shadowlane-Opt-Out
  slots: {count: 64, requestBytes: 65536, responseBytes: 262144}
  policyRevision: p1
  mask: [email, phone, card, iban, ip, jwt]
  dropOn: [secret]
  retention: {payloads: 168h, aggregates: 720h}
endpoints:                                 # aliases; runs never contain URLs or keys
  candidate-q4: {baseURL: http://llama-candidate:8080, credentialFile: "", external: false}
  judge:        {baseURL: http://judge:8080, credentialFile: /secrets/judge/key, external: false}
```

**Run spec** (given to `shadowlane open` or `shadowlane replay`; frozen with a digest when the run starts):

```yaml
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: qwen-q4-vs-q8}
spec:
  mode: shadow                             # shadow | replay
  source: {from: "2026-12-28T00:00:00Z", to: "2026-12-29T00:00:00Z", limit: 2000}   # replay only
  candidate:
    endpoint: candidate-q4
    model: qwen-q4
    revision: qwen2.5-0.5b-instruct-q4_k_m
    treatment: {systemPrompt: null, decoding: {}}
  judge: {endpoint: judge, model: judge-model, rubric: rubrics/default-v1.md, goldenSet: golden/v1}
  limits:
    deadline: 24h
    maxMembers: 2000
    concurrency: 1
    requestsPerMinute: 60
    maxOutputTokens: 512
    priceTable: prices/2026-12.yaml
    maxSpendMicroUSD: 5000000
  seed: 42
  advisoryPolicy:                          # optional, see section 9.4
    maxRegressionRate: 0.05
    confidence: 0.95
    minCoverage: 0.90
    minJudgeAgreement: 0.80
    maxP95TTFTIncreaseMs: 100
```

**Serving contract.**

- `POST /v1/chat/completions` is forwarded and may be captured. Other paths are forwarded to the same stable upstream and never captured.
- Request bytes, response status and end-to-end headers are preserved. Hop-by-hop headers, spoofable forwarding headers and the shadowlane control header are removed.
- The client's `Authorization` header goes to the stable upstream unchanged and is never captured, logged or sent to the candidate. The worker authenticates to the candidate and judge with its own mounted credentials.
- No redirects are followed and no upstream call is retried. A failure before response headers returns a gateway error; a failure after headers aborts the stream without inventing an ending.
- Health, readiness and metrics are on a separate internal listener. Readiness depends on valid serving configuration and never on the database.

**Report contract.** `shadowlane.report/v1` is a JSON Schema published in `schemas/` with valid and invalid golden examples. The report is frozen once per sealed run; terminal text and HTML are rendered from it. The JSON artifact is content-free: no request bodies, no user identifiers.

| Section | Contents |
|---|---|
| Identity | Schema version, run ID, mode, start and seal times, source window, stable and candidate identifiers, declared or verified revision status, cohort and configuration digests |
| Provenance | Build revision, capture policy, treatment, stream mode, seed, scoring rules, judge and calibration identity, price table revision, fixture or real traffic |
| Evidence | Capture funnel, terminal counts, regression numerator and denominator, interval method and bounds, coverage, sensitivity range, noise floor, calibration, token totals, latency and cost with units and matched counts |
| Validity | Complete, incomplete or cancelled; warnings; unknown spend; expiry; reference for private drill-down. Undefined numbers are `null`; rates are fractions between 0 and 1 |
| Advisory | Present only if the run declared an `advisoryPolicy`: `pass`, `fail` or `inconclusive`, the reasons, and the additional samples needed |

**How a release gate consumes it.** The gate fetches the artifact through authenticated CI or an object store, checks the digest, expected candidate revision, freshness, schema version and completeness, then applies its own policy to the evidence. An unknown major version, a mismatched candidate or incomplete evidence should make the gate inconclusive. For Argo Rollouts without a separate gate project, `shadowlane report --run <id> --exit-code` returns the advisory status as an exit code, which fits the Rollouts Job metric provider. shadowlane itself never promotes anything.

The related gate project is an eval-gated rollout gate that is not built yet. A supply-chain gate for model weights is a different project and has no interface with shadowlane.

## 7. Streaming and tool calls

### 7.1 Streaming

- **Forwarding is independent of parsing.** Chunks are flushed to the client as they arrive. Proxy and ingress buffering and transparent compression are disabled for these routes. Captured bytes are parsed in the capture pool after the response ends.
- **Parser.** Follows the SSE framing rules: split UTF-8 sequences, CR, LF and CRLF line endings, comments, multi-line `data`, several events per read. Each event gets the arrival time of its terminating delimiter. Content is accumulated per choice; tool-call fragments are accumulated by call index and their arguments parsed only when complete. A final usage-only chunk with empty `choices` is accepted. A stream must carry a finish reason and the `[DONE]` marker to count as complete.
- **Not evaluated, still served.** Unsupported encodings, unknown extensions, several choices, multimodal inputs and malformed frames pass through to the client and are counted as ineligible. Stable bytes are never repaired. A valid length-limited completion is not confused with a cut connection.
- **TTFT** is the monotonic time from sending the inference request to receiving the first complete event with non-empty generated text. Role-only events, heartbeats, tool fragments and usage chunks do not count. The first tool-call delta is tracked separately. Non-streaming and tool-only calls have no text TTFT. First byte and completion time are recorded as well. The same code times both arms. Queue time is reported separately and is never part of inference latency.
- **Usage.** Token counts are taken only from what the upstream reports and are never estimated. Many clients do not request usage on streams, so `serving.injectStreamUsage` (off by default) adds `stream_options.include_usage` to the stable request. With it on, clients receive one extra usage chunk, which is the only case where the proxy changes a request. Without usage on both sides, a pair has no cost comparison and the report shows the coverage.
- **Benchmark honesty.** The proxy sees upstream timing and downstream backpressure, not what the client experienced. The benchmark measures TTFT at the client.

### 7.2 Tool calls

The rule: **tool calls are compared as data and never executed.**

- There is no tool executor, no tool credentials and no follow-up loop anywhere in shadowlane.
- The candidate receives the same message history the stable model received, including earlier tool results that the real application produced. Those results are inert history. The candidate produces one turn; if that turn proposes a tool call, the proposal is stored and compared.
- Only stateless inference endpoints are permitted as candidates. Requests that use hosted tools, remote MCP, server-side retrieval, callbacks or unknown tool types are excluded from evaluation.
- **Deterministic comparison:** function names and parsed arguments are validated against the declared schemas, with remote references disabled. Call IDs are ignored, order is kept. Identical calls tie. A different but schema-valid call is not automatically wrong; it goes to the judge. Tool definitions are shown to the judge as quoted data, never as callable tools.
- **Network guard.** The worker's NetworkPolicy allows egress only to DNS, the database, telemetry and the approved inference endpoints. The chart ships an optional egress-deny policy for candidate pods, in case the candidate is not as stateless as declared.
- **Tripwire test.** An HTTP service stands in for a real system. A fixture candidate proposes a destructive call against it. The test asserts zero requests to the tripwire and zero candidate bytes in any client response. It runs in CI and in the demo.
- **v0.2:** recorded-tool trajectory replay. If the candidate proposes the same call the trace recorded, feed back the recorded result and continue; if it differs, stop and mark the trajectory diverged.

## 8. PII and security model

The proxy is a trusted processor of plaintext, and stored prompts are the most sensitive data this tool creates. A compromised proxy or model provider is outside what a scrubber can protect.

**Where plaintext lives.**

| Stage | Holds | Control |
|---|---|---|
| Proxy memory | Raw request and response | Bounded slots, cleared before reuse; nothing logged |
| PostgreSQL | Sanitized request and answers | Sanitized before the first write; payload TTL of 7 days; scoped roles; encrypted disks and backups |
| Worker to candidate | The stored request | In-cluster endpoints by default; `external: true` needs explicit approval |
| Judge | Sanitized text only | It reads from the store, so it cannot receive raw text |
| Report JSON | No content | Content-free by contract |
| Report HTML | Case IDs and reason codes | Sanitized examples only with `--embed-payloads`, for private use |

Raw prompt text never leaves the proxy process except to the stable upstream.

- **Consent.** Capture is off by default and is turned on per route by the operator. `X-Shadowlane-Opt-Out: true` excludes a request even on an eligible route; an ambiguous value also excludes it. A client cannot turn capture on. Opted-out calls leave only an aggregate counter.
- **Sanitization.** Captured fields are rebuilt from an allow-list; credentials, cookies, arbitrary headers, provider metadata and user identifiers are never copied. The scanner covers message history, tool descriptions, argument values, tool results and both answers. Configured identifiers (email, phone, card numbers by Luhn check, IBAN, IP, JWT) are masked consistently within a trace, so one value becomes the same placeholder everywhere. A capture with a suspected secret, an unsupported structure or a scanner failure is dropped.
- **Fidelity.** A trace whose request or stable answer was changed by masking is marked `transformed`. The stable model saw the original text and the candidate would see the masked text, so these pairs are excluded from the primary comparison. They can be run as a separately reported diagnostic cohort. The funnel shows how many traces were transformed, because excluding them is a selection effect.
- **Known limit.** Pattern masking catches structured identifiers. It does not catch names, addresses or free-text personal details, and it does not make data anonymous. Sensitive routes should stay off.
- **Retention and erasure.** Payloads expire 7 days after capture; derived text and manifests inherit the expiry. Expiry is enforced on read and before dispatch, and expired partitions are dropped hourly. `shadowlane purge` removes a trace with its pending work and derived detail. Content-free aggregates are kept for 30 days. Backups need their own expiry, and purge records are reapplied after a restore. Deletion cannot recall an HTML file someone already downloaded.
- **Access.** Separate database roles for capture (insert only), worker, reporting and migrations. Separate mounted credentials per role. Pods run as non-root with a read-only root filesystem and no service account token.
- **Network.** Default-deny NetworkPolicies. The proxy cannot reach the candidate or the judge. A negative test in CI proves the policies are enforced, since a cluster without a policy-capable CNI ignores them silently.
- **Secrets.** By reference only (`existingSecret`), with an External Secrets Operator and Vault example. On shared clusters, Secret encryption at rest is required.
- **Hostile content.** Logs carry allow-listed fields only; body dumps are impossible by construction. Model text in HTML is escaped under a restrictive content security policy. Judge inputs are quoted as untrusted data, and the judge has no tools or secrets. Injection attempts are part of the golden set. The risk that a candidate answer manipulates the judge remains and is listed.
- **Leak canaries.** A test places synthetic identifiers and secrets in every captured field, then inspects logs, traces, database rows, HTML and outbound requests for them.
- **Supply chain.** Distroless multi-arch image, cosign signature, SBOM, `govulncheck` and image scanning in CI, pinned build tools and base image digests.

**v0.2: encrypted raw staging.** An opt-in store of the original request, envelope-encrypted with KMS or Vault transit and kept for minutes to hours, would let transformed traces join the primary comparison and be replayed faithfully. It is deferred because it weakens the "raw text never leaves the proxy" property and needs its own key-handling design.

## 9. Judge and statistics

### 9.1 Scoring pipeline

1. **Eligibility.** A pair needs a successful, complete, comparable stable answer. Candidate HTTP failures, timeouts and broken streams are availability failures: reported, kept in the denominator of selected members, and kept out of semantic judgment.
2. **Deterministic checks**, applied identically to both answers: required JSON schema, allowed tool names and argument constraints, exact canonical match where a reference exists. Stable passes and candidate fails is a regression; the reverse is an improvement; both failing is unresolved; identical valid answers tie. Two different valid answers go to the judge. Truncation and refusals are tracked without assuming either is wrong.
3. **Pairwise judge.** The judge receives the task, the rubric and two answers labelled A and B. Model identity, price and timing are hidden. The first order comes from a seeded hash, and the comparison is repeated with positions swapped. The judge must return A, B, tie or abstain, plus reason codes from a fixed list (`incorrect`, `incomplete`, `off_topic`, `format`, `refusal`, `language`, `tool_arguments`, `other`).
4. **Counting.** Only matching decisive results or matching ties count. Disagreement between orders, invalid output, abstention and missing calls are unresolved. Order sensitivity and first-position preference are recorded for every run.

### 9.2 Measuring the judge

- **Human-labelled set.** 30 held-out synthetic pairs, balanced across stable win, tie and candidate win, labelled by one disclosed annotator and frozen before the rubric is tuned. It includes length traps, equivalent paraphrases, invalid arguments and injection attempts.
- **Seeded set.** About 120 pairs produced by applying known degradations to good answers (truncation, wrong fact, wrong language, broken format, refusal). Labels are known by construction; these are easier than real disagreements and are reported separately.
- **Calibration report.** Exact agreement with abstentions counted as misses, a confusion matrix, Cohen's kappa, swap disagreements and coverage, each with its interval. Results are cached per judge revision, rubric, settings and set digest. A run without calibration marks its semantic evidence as uncalibrated.
- **Noise floor.** The regression rate of an A/A run (section 4.2). Without one, the report says the floor was not measured.
- **Seeded-regression recovery.** The fixture candidate degrades a known share of answers; the pipeline must report that share within its interval. This is an end-to-end test and a published number.
- A small CPU judge may score poorly. That result is published as it is. A scripted judge tests plumbing only and is labelled so.

### 9.3 What the report says

Let N be the selected members of a frozen run, R confirmed regressions, W improvements, T ties, and E = R + W + T.

- **Headline:** R / E with a two-sided 95% Wilson interval, next to coverage E / N, wins, ties, availability failures and unresolved counts. With E = 0 the rate is `null`.
- **Sensitivity range:** from R / N to (R + N − E) / N, which is what the rate would be if every unclassified case were fine or were a regression. This is missing-data uncertainty and is shown separately from the sampling interval.
- **Direction:** an exact binomial test on R against W with ties dropped, answering whether the candidate is worse more often than it is better.
- **Capture funnel:** incoming, sampled, slot acquired, stored, eligible, selected, with counts by route and size bucket. Long requests are the ones most likely to be dropped, and a candidate can look better because of what is missing.
- **Strata:** by route, tool use and input-size bucket, with a warning when the overall result hides a failing stratum.
- **Latency:** p50 and p95 by nearest rank on matched pairs, the difference candidate minus stable in milliseconds, and a seeded paired-bootstrap interval on that difference. Sample count and missing values are shown. Percentiles are never averaged.
- **Cost:** only from reported token counts and a versioned price table. Savings are one minus the ratio of summed candidate cost to summed stable cost over pairs priced on both sides; `null` if the baseline is zero. Experiment spend and judge spend are shown separately, and paid failed attempts are included, so cheap failures cannot look like savings. For self-hosted models the prices are declared by the operator and labelled as such.
- **Assumptions, printed in the report.** The interval assumes independent, representative requests. Repeated turns of one conversation, duplicate prompts, selective loss and systematic judge error break that. Duplicate and missingness diagnostics are published, and clustered samples are flagged as descriptive.
- **No peeking.** The window and sample size are declared before the run. The replay dry run prints the sample size needed for a target precision: about z²·p(1−p)/d², for example roughly 1,100 judged pairs for an expected 3% rate at ±1 point. Sequential methods are v0.2.

### 9.4 Advisory verdict

shadowlane reports evidence; a release decision belongs to the gate or the person reading the report. As a convenience, a run may declare an `advisoryPolicy`, and the report then carries a three-state verdict:

- `pass`: the interval's upper bound is at or below the limit, coverage and judge agreement meet their minimums, and the latency and cost limits hold;
- `fail`: the interval's lower bound is above the limit, or a limit is clearly broken;
- `inconclusive`: anything else, with the additional samples needed.

With `relativeToNoiseFloor: true` the limit applies to the regression rate minus the rate of the A/A run named in `noiseFloorRun`, and the interval is Newcombe's for the difference of two rates. This option was added after the first run on real models, where the stable model failed a fixed 5% limit against itself.

The verdict is labelled advisory and names the policy it used. A gate can ignore it and apply its own.

### 9.5 Budget

- Every run needs finite limits for members, tokens, concurrency, rate, time and spend, even on CPU.
- Spend is reserved before dispatch in integer micro-USD, using the worst case for input context and output ceiling and including both judge orders. Reservations are serialized against the run balance in PostgreSQL, reconciled downward only on reliable usage, and kept at the ceiling after an ambiguous failure.
- A replay must fit its full worst case before it starts, so a cheap early subset cannot exhaust it halfway.
- Unknown pricing is rejected for paid runs. A local endpoint may declare zero provider cost; infrastructure cost is then not measured.
- Provider account limits remain a second boundary. `cancel` stops new calls and cannot refund calls already made.

## 10. Observability

- **Prometheus.** Counters for admission and drop reasons, terminal outcomes, lease recovery and budget reservations. Gauges for active slots, queue age and TTL lag. Histograms for stable and candidate TTFT, completion latency, queue delay and judge duration. Labels are bounded: role, route alias, reason. Run IDs and trace IDs are never labels.
- **OpenTelemetry (optional).** The proxy continues an incoming `traceparent`. Candidate and judge spans are linked to the capture span, not children of it, so production traces are not polluted. A run summary event carries the run ID and report digest. Exporters are bounded and drop on overload. The GenAI semantic conventions are still in Development status, so attribute names are isolated in one package. The JSON report stays authoritative if spans are sampled out.
- **Logs.** Structured JSON with allow-listed fields.
- **Alerts** (documented rules): persistent capture loss, rising queue age, stale deletion, exhausted budget. These are separate from serving alerts.
- **Grafana.** One optional dashboard shipped as a ConfigMap, reading Prometheus and PostgreSQL. It is the first item cut if time runs short.

## 11. Deployment

**Helm chart** `charts/shadowlane`:

- proxy Deployment (two replicas, PodDisruptionBudget, topology spread) and worker Deployment (one replica, concurrency one by default);
- migration Job run once before rollout; hourly cleanup CronJob;
- ConfigMap, Secret references, resource limits, security contexts, NetworkPolicies, optional ServiceMonitor and dashboard;
- `values-demo.yaml` adds a disposable PostgreSQL, the fixture servers and a load-generator Job;
- production values require an external PostgreSQL, TLS and approved inference endpoints.

**kind.** `make demo` creates a dedicated cluster, builds and loads the image, runs migrations and installs the chart with demo values. No GPU, no API key, no model download. `make demo-cpu` adds two llama.cpp servers with two quantizations of one small model. `make demo-down` removes only that cluster and keeps the local reports.

**AWS with Terraform and Terragrunt.**

- `infra/modules/shadowlane-aws`: for an existing EKS cluster and private VPC. Creates a private encrypted RDS PostgreSQL, its security group restricted to the workload, a KMS key, managed master credentials, and scoped database roles through a migration job with a separate administrative secret. Outputs endpoints and secret references only.
- `infra/live/example`: a Terragrunt stack that composes the module with VPC and EKS units through `dependency` blocks and remote state. The VPC and EKS units use the community modules, so the stack can also bring up a sandbox from nothing.
- Workloads are released by Helm or by the Argo CD `Application` in `deploy/argocd/`, never both for the same objects.
- CI runs `terraform fmt`, `terraform validate` and Terragrunt rendering. A plan runs only when sandbox credentials exist.
- Destroy order, backup policy and the ongoing RDS cost are documented. Nothing about EKS is claimed until it has been applied and tested.

## 12. Repository layout

```text
cmd/shadowlane/            role entry points: proxy, worker, CLI verbs, fixture
internal/proxy/            forwarding, slots, capture pool
internal/chat/             OpenAI chat request and SSE event parser, shared by all roles
internal/privacy/          allow-list rebuild, masking, secret detection
internal/store/            PostgreSQL access, leases, budget ledger, expiry
internal/runner/           candidate and judge dispatch
internal/eval/             deterministic checks, judge protocol, statistics
internal/report/           report model, JSON, HTML templates
migrations/                SQL migrations
schemas/                   config, run and report JSON Schemas with golden examples
charts/shadowlane/         Helm chart, values-demo.yaml, dashboards/
infra/modules/shadowlane-aws/   Terraform module
infra/live/example/        Terragrunt stack
deploy/argocd/             Application manifest
demo/                      fixture scripts, synthetic prompt corpus, model pins
testdata/                  golden sets, statistics goldens, SSE corpora
bench/                     benchmark protocol and published raw results
tools/                     SciPy script that generates the statistics goldens
docs/                      plans/, decisions.md, threat-model.md, statistics.md
```

CI on every pull request: Go race tests; SSE fuzz seeds and split-boundary tests; schema compatibility and statistics goldens; PostgreSQL integration and crash-recovery tests; chart lint and render; Terraform format and validate; a short kind smoke test with fixtures. Host-dependent performance numbers are not pass or fail thresholds in ordinary CI.

## 13. Scope

### 13.1 v0.1: eight weeks, with a four-week preview

| Week | Deliverable | Exit test |
|---|---|---|
| 1 | Spike (first two days): llama.cpp stream, usage and tool-call format; hands-on review of Lens and EvalShift (section 2). Then the streaming proxy, the fixture server and a load harness that measures TTFT at the client | Split frames, cancellation, non-200 responses, slow clients and byte fidelity pass. Contribute-or-build check answered |
| 2 | Capture slots, opt-out, sanitizer, PostgreSQL ingestion and expiry | Database killed during streaming: no client error. Leak canaries clean. First number: capture overhead |
| 3 | Runs (`open`, `close`, seal), leased worker, candidate dispatch, budget reservations, replay dry run and plan | Candidate outage, ambiguous dispatch, budget race, cancellation and tool tripwire tests pass |
| 4 | Deterministic checks, Wilson interval, funnel and sensitivity range, report schema, HTML drill-down, `make demo` on kind | **Four-week preview:** the full pipeline end to end, without a semantic judge |
| 5 | Pairwise judge in both orders, golden sets and calibration, A/A noise floor, advisory verdict, `make demo-cpu` | Calibration report published as measured. Seeded regression recovered within its interval |
| 6 | Chart hardening, NetworkPolicy negative test, metrics and OTLP links, `make bench` fault matrix, signed image and SBOM | `helm install` on a clean cluster passes the smoke test. **Release candidate** |
| 7 | Terraform module and Terragrunt example; EKS smoke run where funded; publish raw benchmark results | Module validates and plans; numbers come with the commands that produced them |
| 8 | Contingency, threat model and statistics docs, recorded demo, v0.1.0 | Tagged release |

If time runs short, cut in this order: the Grafana dashboard, the EKS apply (keep validate and plan), polish on the CPU demo. Do not cut the failure tests, the funnel or the calibration report.

### 13.2 v0.2 and later

- `Run` as a custom resource with a small controller and status conditions.
- Import of pairs or traces from existing gateways (LiteLLM, OTel GenAI traces), so teams that already mirror can use only the verdict.
- Envoy ext_proc capture adapter for teams that will not add a hop.
- Encrypted raw staging (section 8).
- Recorded-tool trajectory replay.
- Re-scoring a sealed run's stored answers with a new judge or rubric as a new run, with no inference calls.
- Replay that re-runs stable alongside the candidate, for like-for-like latency.
- Sequential testing, cluster-aware intervals, judge ensembles, human adjudication.
- Report signing; an Argo Rollouts example with the separate gate project.
- Responses API and other APIs; NER-based masking.

Out of scope permanently: live tool execution and rollout control.

## 14. The README demo

The README opens with a screenshot of a real generated report with one regression expanded, then these commands.

```console
$ make demo
kind cluster · chart installed · fixture stable + fixture candidate · no GPU, no API key
  slow-stream check    client got stable bytes only · candidate still running · tripwire hits: 0
  shadow run           100 requests sent, 100 captured (JSON, split SSE, tool proposals)
  report               3 regressions / 100 evaluated (95% CI 1.0–8.5%) · coverage 100%
                       cases: c-017 (JSON schema), c-052 (wrong tool argument), c-088 (truncated)
  replay               same 100 traces against the fixed candidate: 0 regressions (upper bound 3.7%)
                       stable calls made by replay: 0
  budget               plan with maxSpend too low: rejected before any dispatch
  artifacts            ./artifacts/{report.html,report.json,manifest.json,*.sha256}

$ make chaos
killing the candidate, then PostgreSQL, during a 60 s stream load...
  client errors: 0 · responses altered: 0 · captures dropped: 412 (counted in the funnel)

$ make demo-cpu
llama.cpp · stable = Q8_0, candidate = Q4_K_M of one small model · judge calibrated first
  calibration          agreement 24/30 on human labels · swap disagreements 9%
  noise floor          A/A run: 1.0% regressions
  report               3.4% regressions (95% CI 1.9–6.1%) · 22% cheaper · p95 TTFT +40 ms
  advisory             INCONCLUSIVE: about 420 more samples needed to clear the 5% limit

$ make bench            # the fault matrix behind the latency claim
```

Every number in this block is invented to show the shape of the output. The fixture demo proves the plumbing and is not model evidence; the README keeps fixture results, CPU-model results and proxy benchmark results in separate sections, each with its workload and limits.

**The latency claim, proven at the client.** `make bench` uses a deterministic streaming upstream with a fixed token schedule and compares: direct access; proxy with capture off; proxy at 100% sampling; candidate hung; database unavailable; capture pool exhausted. Each condition runs five interleaved repetitions of 10,000 scheduled calls at a declared arrival rate below saturation, plus a separate overload sweep. It publishes raw per-call timings, the median and range of per-run p95 differences, p99, throughput, CPU, memory, capture loss and queue age, along with hardware, versions, image digests and seeds. The proposed target is under 2 ms of added client p95 TTFT for capture on against capture off, no response changes and bounded memory during outages. If the target fails, the failure is published.

## 15. Risks and mitigations

| Risk | Mitigation |
|---|---|
| The gap closes or was never there: Lens or EvalShift already covers it | Week-1 hands-on check with a contribute-instead exit. Position on capture without an SDK, mirror evidence and the report contract. Trace import in v0.2 so the verdict layer survives without the proxy |
| Asynchronous work still competes with serving for CPU, memory or a shared model server | Fixed pools and slots, the fault matrix, separate inference capacity required for latency claims, client-side measurements published even when the target fails |
| Dropped long requests make the candidate look good | Size-bucket funnel, frozen cohort, explicit terminal reasons, sensitivity range |
| Masking breaks equivalence or misses PII | Transformed pairs excluded and counted; leak canaries; capture off by default; masking documented as fallible |
| The judge rewards verbosity or follows injected text | Both orders, held-out agreement, abstain option, deterministic and judged results kept distinct in every report |
| A small CPU judge is weak | Any OpenAI-compatible judge can be configured; calibration makes the weakness visible; published as measured |
| Replay spends twice after a crash | Reservation before dispatch, fenced leases, `unknown` terminal state, a crash test at the HTTP boundary |
| The fixture demo is mistaken for model evidence | Separate artifacts and README sections; workload and limits next to every headline |
| Scope for one person | One binary, one database, no operator, no UI, no API server; four-week preview; declared cut order |
| The inline proxy is a new failure point | Tiny forwarding surface, two replicas, readiness independent of the database, failure tests on every pull request; ext_proc adapter later |
| PostgreSQL becomes the bottleneck | Bounded backlog, partial index on runnable work, daily partitions; stated triggers for adding a broker or analytical store |
| The API moves on (Responses API) | Parser isolated in `internal/chat`; second API in v0.2 |

## 16. Skills it demonstrates

Each item should link to a command and a measured result in the README. Only environments actually exercised are claimed.

- **Inference serving:** a streaming-correct Go reverse proxy with bounded memory, load shedding and a published fault benchmark.
- **Distributed systems:** a transactional work queue with leases, fencing, budget reservations and crash tests.
- **LLM evaluation:** pairwise judging with order swapping, calibration on labelled pairs, a noise floor, and intervals with their assumptions stated.
- **Kubernetes platform engineering:** a hardened Helm chart, NetworkPolicies with a negative test, kind-based CI, Argo CD delivery.
- **Infrastructure as code:** a Terraform module and Terragrunt stack for EKS and RDS with KMS and scoped credentials.
- **DevSecOps:** a privacy and threat model, leak canaries, External Secrets with Vault, signed images, SBOM.
- **Observability:** Prometheus metrics with bounded labels, OpenTelemetry span links, a versioned machine-readable report.
- **LLM cost engineering:** pre-dispatch budgets, price tables, cost comparisons that cannot be flattered by failures.

## 17. Open questions for the owner

1. **Build or contribute?** LiteLLM Lens and EvalShift cover much of the feature list. Is a platform-engineering take on a crowded idea the right portfolio piece, or should the week-1 check be allowed to redirect the project?
2. **PostgreSQL only, or NATS and ClickHouse on the CV?** The merged plan drops both from v0.1 for scope. The original sketch named them. If showing them matters, the cheapest honest way is a ClickHouse export sink in v0.2, not a v0.1 dependency.
3. **All Go, or visible Python?** LLMOps postings often ask for Python. The merged plan keeps one toolchain and uses SciPy only to generate test goldens.
4. **Which project consumes the report?** The eval-gated rollout gate is a separate project that is not built yet. Should the Argo Rollouts example live in shadowlane or wait for that project?
5. **Is excluding masked traces acceptable?** On traffic full of emails and phone numbers the primary cohort could shrink noticeably. Encrypted raw staging (v0.2) fixes that at a privacy cost.
6. **Stream usage injection.** Without it, streamed traffic usually has no token counts and no cost comparison. Is one extra usage chunk for clients acceptable as an opt-in?
7. **API group domain.** `shadowlane.dev` is a placeholder and is not registered.
8. **Demo models.** Which small GGUF pair to pin, after a licence check.

## 18. Not verified

- Anything about performance, sizing, schedule or cost. No code exists.
- LiteLLM Lens and EvalShift were read as documentation only. The Lens licence, its judging method and its behaviour with streaming were not checked. Both have since been run, and [docs/comparison.md](docs/comparison.md) records the results.
- TrueFoundry and Portkey shadow features, beyond the pages cited.
- The Envoy AI Gateway issue page resolved under a different repository name when fetched; its identity is unconfirmed.
- llama.cpp server behaviour for stream usage chunks and tool-call deltas; the demo model files, their licences and their CPU runtime in kind.
- That the Argo Rollouts Job and web metric providers fit the report contract as described. The web provider's JSONPath support was confirmed in its documentation only.
- NetworkPolicy enforcement in the default kind CNI.
- The slot sizes (64 slots, 64 KiB request, 256 KiB response) are starting values, not measurements. A 64 KiB request cap will exclude long-context requests, and the funnel is there to show how many.
