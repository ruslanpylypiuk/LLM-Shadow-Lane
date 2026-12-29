# shadowlane · Architecture proposal

Independent design, 29 December 2026. Target a six-week solo build with two weeks of contingency. This document proposes behavior. All performance targets, sizing, schedules and example results are unverified until measured. No benchmark or deployment has been run.

## 1. The decision this project helps make

An engineer has a cheaper quantization, a prompt change or a new inference server. Which requests would get worse, how often, and what would the change buy in time and money? Capture a sample of completed Chat Completions calls, keep the exact served answer as the baseline, and evaluate one alternative per experiment. Make each conclusion traceable to a frozen cohort, a scoring rule and a pair of outputs.

**The client can receive only the stable upstream's result or a proxy error.** There is no candidate fallback, voting, percentage rollout or dependency on evaluation for serving. Shadow means starting a copy asynchronously after the stable call completes. Replay means selecting earlier captures and running a new experiment without calling stable again. Both use the same runner. The delay buys a much simpler failure model and avoids paying for incomplete calls. It sacrifices simultaneous load comparisons.

A literal promise of zero added latency from an inline proxy is untestable and physically implausible. Guarantee no waiting for capture capacity, storage, candidate, judge or telemetry delivery. Bound the work on the serving path and publish its measured incremental cost, including under failure. If even a small extra hop is unacceptable, keep the proxy out of that route. A future trace importer can serve that use case.

**Non-goals for v0.1.** No provider translation, backend selection, agent runtime, full conversation simulation, multimodal inputs, Responses API, automatic release decision, hosted multi-tenancy or general model benchmark. The unit is a single model call with its recorded history. Results describe that workload and rubric. A better next message need not imply a better end-to-end agent.

## 2. Prior art and the narrow gap

Public material checked on 2026-12-29. These are documented capabilities. Product editions, commercial terms and deployed behavior were not independently tested.

| Project | Evidence and consequence |
| --- | --- |
| LiteLLM | The [router](https://docs.litellm.ai/docs/routing) documents silent experiments. More importantly, [Lens model optimizations](https://docs.litellm.ai/docs/proxy/lens/model-optimizations) documents replaying the last call of a sampled trace after completion, judging both outputs, comparing cost and latency, browsing examples and offline datasets. This is the closest substitute. |
| TrueFoundry | Its [Agent Gateway article](https://www.truefoundry.com/blog/agent-gateway-series-part-7-of-7-agent-devops-ci-cd-evals-and-canary-deployments) describes shadow duplication and evaluation. Its [AI Gateway evaluation article](https://www.truefoundry.com/blog/online-llm-evaluation-gateway) describes building evaluation on gateway signals. The exact packaged feature boundary is unverified. |
| Portkey | [Logs and Log Replay](https://portkey.ai/docs/product/observability/logs) document request inspection, usage, cost, content controls and rerunning a log in the playground. Automatic paired shadow scoring in Portkey was unverified in this search. |
| Envoy AI Gateway and Envoy Gateway | [AI observability](https://aigateway.envoyproxy.io/docs/capabilities/observability/) provides model telemetry. The underlying [HTTPRoute mirror](https://gateway.envoyproxy.io/v1.4/tasks/traffic/http-request-mirroring/) discards mirror responses. Using that primitive alone would require a separate collector to join answers. AI route compatibility with that filter is unverified. |
| EvalShift | Its [open-source CLI](https://github.com/evalshift/evalshift-cli) already covers recorded traffic, migration comparisons and tool regressions. Offline replay by itself is a weak differentiator. |

The feature gap is small. A team happy with Lens should first try it. The reason to build shadowlane is a compact, independently deployable experiment pipeline that can sit in front of an existing endpoint, work without an application SDK, and produce inspectable evidence for a separate release system. Demonstrate exactly how many calls were lost, which comparisons were inconclusive, how often reversing the judge changed its mind, and how much the proxy cost under saturation. Publish the method and failing cases with the numbers. No claim that competitors cannot do this.

## 3. Topology and choices

One Go module, one versioned image, two long-running application roles, one PostgreSQL database. The CLI runs from a workstation with private database access or as a short-lived Job. Models are external HTTP services from the application's perspective.

```mermaid
flowchart LR
  U[Trusted application] -->|Chat Completions| P[Go proxy]
  P -->|original request| S[Stable inference]
  S -->|JSON or SSE| P
  P -->|stable response only| U
  P -. bounded memory handoff .-> C[Capture pool in proxy]
  C -->|sanitized trace and optional work item| D[(PostgreSQL)]
  L[CLI or Job] -->|open, close, replay, inspect| D
  D <-->|leases, reservations, results| W[Go worker]
  W <-->|one inference call| A[Candidate]
  W <-->|optional blind comparisons| J[Judge]
  L --> H[Private HTML and aggregate JSON]
  H -. JSON artifact .-> G[Independent release gate]
  P -.-> O[Metrics and optional OTLP]
  W -.-> O
```

| Decision | Why this fits one maintainer |
| --- | --- |
| Go standard HTTP stack and [ReverseProxy](https://pkg.go.dev/net/http/httputil) | Own streaming, deadlines, cancellation and memory limits in one process. Envoy plus an external processor adds a deployment, body processing protocol and another buffering boundary before the first usable demo. Keep the forwarding surface tiny. |
| Go worker and CLI, shared parser, typed JSON and HTML templates | Pairwise scoring needs HTTP calls, strict validation and simple statistics. A Python service would duplicate serialization, credentials, packaging and tracing. Reconsider Python for learned local metrics. |
| PostgreSQL with pgx, explicit SQL migrations, relational keys and JSONB payloads | Commit the trace and work item together. Query cohorts, reserve spend and deduplicate results in the same store. Use [SKIP LOCKED](https://www.postgresql.org/docs/15/sql-select.html) only for competing queue consumers. SQLite complicates isolated pods sharing writes. NATS and ClickHouse add delivery, reconciliation and retention work before there is evidence of a bottleneck. |
| CLI and static HTML generated from the same report model | Review a run offline and archive it in CI. A dashboard server would require another authentication and exposure surface. Prometheus scraping and OTLP export remain optional. |

## 4. Public surface and lifecycle

**Serving contract.** Expose only POST `/v1/chat/completions` on the application listener. One fixed stable HTTPS destination per deployment. Permit plain HTTP only in an explicitly isolated synthetic demo. Trust an authenticated internal ingress for caller identity, strip spoofable routing and forwarding headers, remove hop-by-hop and shadowlane headers, and use the proxy's stable credential. Preserve body bytes, response status and end-to-end headers for supported traffic. Never follow redirects. No automatic upstream retries. A connection failure before headers returns a gateway error. After headers, abort the stream without inventing a completion. Separate internal health, readiness and metrics listener. Readiness depends on valid serving configuration, never the evaluation store.

**Configuration.** A versioned YAML document validated against a published JSON Schema and strict semantic checks. Reject unknown keys, invalid probabilities, unbounded paid runs, ambiguous endpoints and inline credentials. Resolve mounted Secret paths locally. Ship a ConfigMap and roll on changes. No watch loop, custom resource, controller or public write API.

| Group | Proposed fields and defaults |
| --- | --- |
| Serving | stable base URL, stable model identity and revision, credential file, connect and response header timeouts, streaming idle timeout. Stable routing is independent of request metadata. |
| Capture | disabled by default, permitted ingress identities and models, sample fraction, policy revision, masking patterns, byte caps, retention, optional active shadow run ID. Capture without a run is valid for later replay. |
| Experiment | immutable candidate endpoint alias and model, deployment digest or declared revision, optional replacement for the first system message, decoding settings, streaming parity, judge alias, rubric and golden-set digests, seed. Endpoint aliases resolve only from operator configuration. |
| Limits | run deadline, maximum selected calls, candidate and judge concurrency, requests per minute, input and output ceilings, price table revision, maximum spend in integer micro-USD. Default worker concurrency one, one worker replica. |

**Operator workflow.** Proposed CLI verbs are `validate`, `migrate`, `open`, `close`, `replay --dry-run`, `replay --plan`, `status`, `cancel`, `report`, `inspect` and `purge`. Open creates a bounded shadow run before configuring its ID on a proxy. Close stops admission atomically, then drains admitted work. Enforce the deadline even if nobody closes it. A late capture can still be stored for replay with a closed-run reason. Cancel stops new dispatches and accounts for in-flight work. Seal after every selected pair reaches a terminal state. Export partial results as explicitly incomplete. Never mutate a sealed comparison to try another judge or model.

### Shadow flow

1. Check route policy and opt-out before acquiring any capture buffer. Assign a random opaque trace ID. Sample uniformly by hashing that ID with a recorded sampling seed. Do not use prompt contents or user-supplied IDs for selection.
2. Stream to stable immediately. For sampled requests, try to acquire a preallocated slot without waiting. Copy only bytes already flowing through the proxy and arrival timestamps into bounded memory. Start with 64 slots, 64 KiB request and 256 KiB response per slot, plus a bounded chunk index. Payload capacity is 20 MiB per replica. On any cap, abandon capture and continue forwarding. No per-request evaluation goroutine.
3. After successful forwarding, hand the slot to a fixed background pool via a nonblocking channel. On overload drop the copy. Never block a client to get a complete dataset. Cancel stable on client disconnect and count partial streams separately. Clear buffers before reuse.
4. In the pool, validate, reconstruct, sanitize, and persist the pair of request and served answer. With an active run, admit the work item in the same short transaction only if the stable identity, policy and fidelity match the run. Use a dedicated small connection pool, short timeouts and a circuit breaker on store failures. No raw disk spool. A crash before commit can lose a capture.
5. The worker claims a trace, builds a fresh request, reserves capacity and spend, and contacts the candidate. It stores a sanitized result, evaluates the pair and records the outcome. It has no client socket. The client can finish while the database or candidate is down.

### Replay flow

1. Select one stable revision and policy over a half-open UTC window by route, stream mode and optional task label. Use only complete, unexpired traces. Exclude transformed inputs and answers by default. Rank deterministically by seeded hash of trace ID and take the requested limit. Avoid taking just the earliest requests.
2. Dry-run materializes a private ordered manifest of IDs and sanitized input digests, cohort counts, exclusions, expected calls, worst-case spend and a plan digest. Use a consistent snapshot. Review the budget before dispatch. Planning sends no inference calls.
3. Applying that digest once inserts run membership and work. Reapplying returns the same run. Reject expired, purged or changed inputs and alias drift at admission. Never silently replace missing members. Expiry during execution becomes a terminal missing outcome.
4. Reuse the stored stable output, latency and usage. Change only the declared model, system prompt or decoding fields. Engine flags and quantization belong to separately deployed inference servers. Record their digests and treat unverifiable aliases as operator declarations. A system prompt change is the treatment, so keep the user history fixed and judge against an independent task contract.
5. Use the same candidate, scoring and reporting path as shadow. Replay cannot recreate original batching, cache state or provider load. Label comparisons against historical timings accordingly.

### State and failure boundaries

- **Traces** hold opaque IDs, capture time, expiry, route and policy revisions, input fidelity, sanitized messages, stable answer, finish reason, timing and usage. Index time and expiry. Store payloads separately from aggregate report metadata to make deletion simple.
- **Runs and members** hold frozen settings, source manifest digest, seed, ordered trace IDs and terminal reasons. A unique run and trace key prevents duplicate pairs. **Work** has stage, due time, lease owner, fencing token and expiry. **Attempts** record reservations, dispatch status, usage and outcomes per stage and judge order.
- Claim in a short transaction with row locks and release before any HTTP call. Mark dispatch durably before sending. Fence stale worker writes. An expired pre-dispatch lease is reclaimable. After a possibly paid dispatch with no durable answer, mark the attempt unknown, retain its reservation and do not resend automatically. This can lose a comparison across a crash. It avoids claiming exactly-once billing across HTTP. Resume scoring from a committed candidate answer without generating it again.
- Bound backlog per experiment with a member cap and deadline. Collapse pending work into explicit expired or cancelled outcomes. Index runnable work only. Give evaluation workloads separate CPU limits, pools and provider quotas. A shared saturated model server can still delay stable even with perfect async I/O. Require isolated inference capacity for latency claims.

## 5. Streaming and tool safety

Forward response chunks and flush immediately for SSE. Disable proxy and ingress buffering and transparent compression for evaluated streams. Keep wire forwarding independent of the capture parser. Unsupported encodings, unknown extensions, multiple choices, multimodal inputs and malformed frames can pass through to stable but are ineligible for evaluation. Support one text choice, standard JSON responses, and declared client-side function tools.

Parse the captured byte stream after completion using [SSE framing](https://html.spec.whatwg.org/multipage/server-sent-events.html). Handle split UTF-8 characters, CR, LF and CRLF, comments, multiple data lines and multiple events per read. Map each event to the arrival time of its terminating delimiter. Accumulate content by choice and tool fragments by call index, including partial argument strings. Parse arguments only once complete. Accept a final [usage-only chunk with empty choices](https://developers.openai.com/api/reference/resources/chat/subresources/completions/streaming-events/). For the MVP require a finish reason and the Chat Completions terminal marker for SSE. Count truncated, malformed and unsupported streams distinctly. Never repair stable bytes or confuse a valid length-limited completion with transport truncation.

**TTFT** is elapsed monotonic time from outbound inference dispatch to receipt of the first complete event with nonempty generated text, including whitespace. Exclude role-only events, heartbeats, tool fragments and usage. Track first tool delta separately. Non-streaming and tool-only calls have null text TTFT. Record first byte and completion time separately. Apply identical timing logic to candidate and stable. Exclude queue time from inference latency and report it separately. The proxy observes network and downstream backpressure. Record client TTFT independently in the benchmark.

**Tool boundary.** Only permit stateless inference endpoints with provider-managed actions disabled. Reject hosted tools, remote MCP, server-side retrieval, callbacks, unknown tool types and action-capable agents from evaluation. No tool executor, no tool credentials, no follow-up loop. Previously recorded tool results can be inert history only after policy checks. Validate declared function names and parsed arguments against bounded local schemas with remote references disabled. Ignore random call IDs, retain order and flag semantic changes for judgment. A syntactically valid different tool is not automatically wrong. Never pass candidate answers to the application or send tool definitions as executable tools to the judge. Test with a tripwire HTTP service and a candidate proposing a destructive call. Assert zero requests to the tripwire and zero candidate bytes in the client response.

## 6. Privacy and security

Treat the proxy as a trusted processor of plaintext. Operate one deployment per trust domain. A compromised proxy or model provider is outside the protections a scrubber can offer.

- **Consent first.** Require route opt-in and trusted caller authorization. Honor `X-Shadowlane-Opt-Out: true` even for otherwise eligible traffic. On ambiguous opt-out, skip capture. A client cannot turn capture on. Strip the control header. Keep only aggregate skip counters for opted-out calls.
- **Minimize before persistence or secondary egress.** Reconstruct allowed fields from scratch. Never copy credentials, cookies, arbitrary headers, provider metadata, user identifiers or baggage. Scan history, tool descriptions, structured argument values, tool results and both answers. Mask configured identifiers consistently within a trace. Drop suspected secrets, unsupported structures and scrubber failures. Apply the same rules to candidate output before storage or judging. Keep only enumerated judge reasons. Validate with synthetic canaries in every field and inspect logs, traces, rows, HTML and outbound requests.
- **Preserve comparison integrity.** Mark any changed input or answer as transformed. Exclude these pairs from the primary comparison. A separately requested diagnostic cohort can replay masked prompts but must disclose that the original answer may have used different information. Regex masking cannot guarantee anonymity. Default to approved internal inference endpoints, require explicit data-owner approval for external destinations, and leave sensitive routes off.
- **Limit access.** Use TLS with verification, encrypted disks and backups, scoped database roles for capture, work, reporting and migrations, separate mounted credentials, non-root pods and no automatic service account token. Restrict capture writes to ingestion operations. Deny direct proxy-to-candidate traffic and restrict worker egress to DNS, database, telemetry and approved inference destinations. Use a controlled egress proxy for external names. Verify [NetworkPolicy enforcement](https://kubernetes.io/docs/concepts/services-networking/network-policies/) with a negative test. Require [Secret encryption and restricted access](https://kubernetes.io/docs/concepts/configuration/secret/) on shared clusters. Use the existing Vault integration where available.
- **Expire data.** Default payload TTL seven days from capture, inherited by derived text and manifests. Enforce expiry on read and before dispatch. Delete expired rows hourly and support purge by trace ID, including pending jobs and derived detail. Keep content-free aggregate reports for 30 days. Document backup expiry and reapply purge records after restores. Deletion cannot recall downloaded private artifacts. Default HTML shows opaque case IDs, reason codes and metrics. Authorized `inspect` fetches escaped, sanitized details before expiry. Include inline examples only for public fixtures.
- **Assume hostile content.** Use allowlisted log fields following [OWASP logging guidance](https://cheatsheetseries.owasp.org/cheatsheets/Logging_Cheat_Sheet.html). Disable body dumps, SDK prompt capture, redirects and arbitrary URLs. Render model text as escaped plain text under a restrictive content security policy. Treat judge inputs as untrusted quoted data. Use a separate judge with no tools or secrets in its context. Test injection attempts. Residual judge manipulation risk remains.

## 7. Spend, evaluation and statistics

### Enforce a budget before sending

Use the same limits for shadow and replay. Require finite request, token, concurrency, rate and time limits even on CPU. For paid providers accept only a supported flat input/output tariff with a versioned price table and documented hard token ceilings. Reserve conservatively using the maximum accepted input context and enforced maximum billable output, including both judge orders and any calibration calls. Reject unknown pricing or unverifiable ceilings for budgeted paid runs. A local endpoint may explicitly declare zero provider charges. CPU infrastructure cost remains unmeasured.

Serialize reservations against a run balance in PostgreSQL. Reserve before dispatch, reconcile down only on reliable usage, retain the ceiling for missing usage or ambiguous failures, and stop admission at the limit. To avoid a cheap early subset exhausting a run, require the full replay worst case to fit before starting. Count skipped shadow pairs as budget exclusions. Cancel prevents new calls and cannot guarantee a refund. Keep provider account limits as a second boundary. The local cap assumes the configured tariff and token limits are accurate. Provider changes or bugs can invalidate it.

### Make the scoring rule inspectable

1. **Eligibility.** Require a successful, complete, comparable baseline. Report candidate HTTP failures, timeouts and broken streams as availability failures. Keep them out of semantic judgments and visible in the selected denominator. A completed answer violating a required output contract is a quality failure.
2. **Deterministic checks first.** Apply the same task-specific checks to both answers. Compare exact canonical answers where a reference exists, required JSON schemas, allowed tool names and argument constraints. A stable pass and candidate fail is a regression. The reverse is an improvement. Both failing is a separate unresolved outcome. Identical valid answers tie. Two different schema-valid answers still need comparison unless an authoritative task oracle resolves them. Track truncation and refusals without assuming either is wrong.
3. **Pairwise judge.** For unresolved comparable pairs, send the original task, common rubric and anonymous A/B outputs. Hide model identity, price and timing. Use a seeded random first order and repeat with positions swapped. Require a strict choice of A, B, tie or abstain and bounded reason codes. Normalize both results to stable and candidate. Only matching decisive results or matching ties count. Disagreement, invalid output, abstention and missing judge calls remain unresolved. Record order sensitivity and first-position preference. This mitigates [documented judge biases](https://arxiv.org/abs/2306.05685) without eliminating shared errors.
4. **Calibration.** Publish 30 held-out, human-labeled synthetic pairs balanced across stable win, tie and candidate win. Freeze labels before tuning the final rubric and disclose the single annotator. Include length traps, equivalent paraphrases, invalid arguments and injection attempts. Exercise the judge directly on all 30 in both orders. Report exact agreement over all 30 with abstentions counted as misses, a confusion matrix, swap disagreements and coverage. Cache only for the same judge revision, rubric, settings and set digest. A missing calibration marks semantic evidence uncalibrated. A small CPU judge may perform poorly. Publish that result. A scripted judge tests plumbing only.

### What the report means

Let N be selected members of a frozen run, R confirmed regressions, W improvements and T ties. Let E = R + W + T. Partition the other N − E cases by mutually exclusive terminal reason. Display the capture funnel separately, from incoming through sampled, stored, eligible and selected. Record counts by route and size bucket to expose load shedding and oversize exclusions. Snapshot cumulative proxy counters at shadow window boundaries with per-process boot IDs. For replay, reuse source-window coverage if available and start exact accounting at the manifest. A proxy crash can lose counters. Mark unknown coverage explicitly.

- Headline **R / E** with a two-sided 95% [Wilson interval](https://itl.nist.gov/div898/handbook/prc/section2/prc241.htm), E / N coverage, wins, ties, candidate availability failures and unresolved counts. With E = 0 return null. Display the observed sensitivity range R / N through (R + N − E) / N if every unclassified case could have gone either way. This range is separate from sampling uncertainty.
- The interval assumes independent, representative evaluated requests. Repeated turns, duplicate prompts, selective dropout and systematic judge errors violate that interpretation. Publish duplicate and missingness diagnostics, flag clustered samples as descriptive, predeclare the window and sample size, and avoid repeated significance checks. No platform-wide assurance from a fixture run. Defer cluster-aware inference until safe grouping keys exist.
- For matched streaming text pairs report both p50 and p95 using nearest rank and the difference **candidate p95 minus stable p95** in milliseconds. Use exactly the same members on each side. Report sample count and missing values. Provide separate completion latency for JSON. No percentile averaging or synthetic TTFT.
- Use returned input and output token counts. Never guess missing usage as zero. For complete inference pairs priced on both sides compute savings as one minus the ratio of summed candidate to summed stable cost. Return null if baseline cost is zero. Display price revision, coverage, matched token totals, candidate experiment spend and judge spend separately. Include paid failed attempts and unresolved reservations in the spend ledger. Cheaper failures must not look like savings.

**Illustration only.** A run with 10,000 selected, 9,800 evaluated and 304 regressions would show 3.10% regressions among evaluated pairs, about 2.78–3.46% Wilson 95% interval, 98% coverage and a 3.04–5.04% sensitivity range. A separate line might show 22% lower matched cost and +40 ms p95 TTFT with their own denominators. These are invented examples, never README measurements.

## 8. Report contract and operations

Publish a JSON Schema and golden valid and invalid examples for `shadowlane.report/v1`. Freeze the report snapshot once, then render terminal text and static HTML from it. The CLI writes a content-free JSON artifact and checksum locally for CI to archive in a private artifact store. Publish no request bodies or per-user IDs in the contract.

| Section | Required evidence |
| --- | --- |
| Identity | Schema version, run ID, mode, start and seal timestamps, source window, immutable candidate and baseline identifiers, declared versus verified revision status, cohort and configuration digests |
| Provenance | Build revision, capture policy, prompt treatment, stream mode, seed, scoring rules, judge and calibration identity, price revision, fixture or real traffic |
| Evidence | Funnel, terminal counts, regression numerator and denominator, interval method and bounds, coverage, sensitivity range, calibration, availability, token totals, latency and cost with units and matched counts |
| Validity | Complete, incomplete or cancelled status, missing data and warnings, unknown spend, expiry and private drill-down reference. Null for undefined numbers, fractions in the range zero to one for rates. |

The separate Argo Rollouts gate can retrieve the artifact through authenticated CI, check digest, expected revision, freshness, schema and completeness, then apply its own coverage, confidence and performance policy. Unknown major versions, mismatched candidates and incomplete evidence should yield an inconclusive gate input. Shadowlane has no Kubernetes promotion permissions, Rollouts dependency or pass thresholds. A checksum alone does not establish provenance. Use trusted CI access and defer artifact signing.

Expose Prometheus counters for admission and drop reasons, active slots, queue age, lease recovery, terminal outcomes, spend reservations and TTL lag. Record histograms for stable and candidate TTFT, completion latency, queue delay and judge duration. Use bounded role, route alias and reason labels. No run IDs or trace IDs as metric labels. Export optional OpenTelemetry spans with links from capture to candidate and judge, and a run summary event carrying the report digest and run ID. Use bounded, dropping exporters. JSON remains authoritative if spans are sampled out. Alert on persistent capture loss, rising queue age, stale deletion and exhausted budgets separately from serving failures.

## 9. Delivery and reproducibility

**Helm and kind.** Ship one chart with proxy and worker Deployments, internal Services, ConfigMaps, Secret references, explicit migration Job, hourly cleanup CronJob, resource limits and network policies. Run migrations once before rollout. A demo values file enables disposable PostgreSQL, fixture inference and a load-generator Job in a dedicated kind cluster. Production values require external PostgreSQL, TLS and approved inference endpoints. No mandatory Grafana, collector, object store or cloud account.

**AWS path.** Provide a small Terraform module targeting an existing EKS cluster and private VPC. Inputs include cluster identity, subnets, permitted workload security group, database sizing, KMS key and secret references. Provision private encrypted RDS PostgreSQL, restricted connectivity and managed master credentials. Bootstrap scoped roles via a private migration job with a separate administrative secret. Output endpoint and secret references only. A Terragrunt example composes dependencies from existing VPC and EKS units, consumes remote state and supplies nonsecret chart values. Argo CD or Helm owns workload releases. Avoid two systems managing the same objects. Document destroy order, backup policy and ongoing RDS charges. Validate Terraform, render Terragrunt inputs and run a sandbox plan when credentials exist. EKS deployment and costs remain unverified until applied and tested.

**Proposed repository boundaries**

| Path | Responsibility |
| --- | --- |
| `cmd/shadowlane/`, `internal/proxy/`, `internal/chat/` | Role entry points, HTTP forwarding, bounded capture and shared OpenAI event parser |
| `internal/privacy/`, `internal/store/`, `migrations/` | Sanitization, persisted state, leases, budgets and expiry |
| `internal/runner/`, `internal/eval/`, `internal/report/`, `schemas/` | Inference, judge, statistics, HTML and versioned contracts |
| `deploy/helm/shadowlane/`, `infra/modules/eks-shadowlane/`, `infra/live/example/` | Chart, Terraform integration and Terragrunt composition |
| `demo/`, `testdata/`, `bench/`, `docs/` | Synthetic inference, licensed fixtures, gold labels, benchmark protocol, reports and threat model |

CI runs Go race tests, SSE fuzz seeds and split-boundary tests, schema compatibility and statistics goldens, PostgreSQL integration and crash recovery, chart lint and render, Terraform format and validate, then a short kind fixture smoke test. Pin build tools, container digests and dependencies. Publish an SBOM, scan images and use short-lived CI credentials for any cloud plan. Keep variable host performance outside ordinary CI pass thresholds.

### The README demo

The opening screenshot should show an actual generated report with one expanded regression and a link to its run manifest. Put these proposed commands immediately underneath.

1. **`make demo`** checks Docker, kind, kubectl and Helm, builds and loads the image, creates a dedicated cluster, migrates PostgreSQL and installs the pinned demo chart. No GPU or API key. First run needs image downloads. Stream one stable answer visibly while the fixture candidate is deliberately slow and produces a conspicuous wrong answer. Verify client bytes and a zero tripwire count.
2. Use a separate run for the initial slow-stream check. The same target then opens a 100% sampled shadow run and sends 100 seeded synthetic requests at bounded concurrency, including JSON, split SSE, and inert tool proposals. Wait for 100 durable admissions before closing the run and fail visibly on drops or timeout. Fixture stable passes every task. Inject exactly three candidate contract failures, including a wrong required function argument. Use a complete deterministic oracle so all 100 resolve. Show the real measured timings alongside clearly labeled simulated token prices. Assert three regressions and display their case IDs. Open the tool argument diff in the generated local HTML.
3. Automatically dry-run and replay those same IDs against a corrected fixture revision. Show zero known regressions with a nonzero upper confidence bound. Verify the stable call counter stays unchanged. Demonstrate that a deliberately insufficient budget rejects the plan before any billed dispatch. Write the two HTML and JSON reports, manifests and checksums to a local artifacts directory.
4. **`make demo-cpu`** runs a separate small real inference smoke test with [llama.cpp server](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md) and [Qwen2.5 0.5B Instruct Q4_K_M](https://huggingface.co/Qwen/Qwen2.5-0.5B-Instruct-GGUF). Fetch a pinned revision and verify its checksum after license review. Reuse one CPU server sequentially for baseline and prompt-variant replay, then run pairwise scoring and the calibration set. Mark shared hardware and same-model judging as confounders. Publish actual quality and disagreement even if poor. Exact model compatibility, resource requirements and runtime are unverified. Allow separately configured compatible endpoints for serious evaluation.
5. **`make bench`** collects the serving experiment below. **`make demo-down`** removes only the named demo cluster and preserves local reports.

### Prove the latency claim at the client

Use a deterministic streaming upstream with a fixed token schedule. Compare direct access, proxy with capture disabled, proxy at 100% sample, then candidate hung, database unavailable and capture pool exhausted. Hold client location, network hops where possible, connection reuse, payload distribution and stable resources fixed. Verify payload equality and first chunk delivery before final generation. Run five interleaved repetitions per condition after warmup, each with 10,000 scheduled calls at a declared fixed arrival rate below stable saturation. Include a separate overload sweep. Report missed send deadlines and errors to avoid hiding overload.

Publish raw per-call timings for synthetic workloads, median and range of per-run p95 differences, p99, throughput, CPU, RSS, capture loss and queue age. Record hardware, OS, cluster versions, image digests, seed, rate, concurrency, stream lengths and configuration. Separate proxy overhead versus direct from incremental capture overhead versus disabled. Proposed acceptance target is under 2 ms additional client p95 TTFT for capture versus disabled at the published reference load, no response changes and bounded memory during outages. This target is unverified. A failed target belongs in the report.

## 10. Solo delivery plan

| Week | Exit criterion |
| --- | --- |
| 1 | Streaming proxy, scripted stable server and baseline load harness. Split frames, cancellation, non-200s, slow clients and byte fidelity pass. |
| 2 | Bounded handoff, opt-out, sanitization, PostgreSQL ingestion and expiry. Kill the database while streaming and check canaries. |
| 3 | Shadow and frozen replay share one leased worker. Candidate outages, ambiguous dispatch, budget races, cancellation and tool tripwire are tested. |
| 4 | Deterministic comparisons, Wilson intervals, HTML drill-down, versioned JSON and first end-to-end kind demo. This is the four-week preview with semantic scoring still missing. |
| 5 | Pairwise judge, swap tests, golden labels and calibration, real CPU smoke run, OTLP links and report compatibility tests. |
| 6 | Harden the chart, deliver Terraform and Terragrunt example, run the benchmark matrix, publish raw results and record the demo. This is the MVP release target. |
| 7–8 | Contingency for streaming edge cases, CPU compatibility, privacy tests and EKS smoke testing where funded. Cut optional dashboards and cloud apply first. Keep workload manifests, failure tests and honest reporting. |

**v0.2 and later.** Add import from existing gateway traces, additional APIs, grouped uncertainty estimates, human adjudication, independent judge ensembles, report signing and optional Grafana dashboards only after the core experiment is credible. Add a broker if measured ingestion loss persists under healthy database conditions and batching cannot fix it. Add analytical storage if reporting measurably interferes with writes. Keep live tool execution and rollout control out of scope.

### Risks worth showing in the interview

| Failure mode | Evidence or mitigation |
| --- | --- |
| Async code still competes for resources | Fault matrix, capped memory, dropped captures and isolated inference quotas. Publish client measurements even when the target fails. |
| Missing long requests make the candidate look good | Size-bucket funnel, fixed cohort, explicit missing outcomes and sensitivity range. Never silently discard failures. |
| Sanitization destroys equivalence or misses PII | Exclude changed pairs, run leak canaries and restrict data sources and destinations. Treat masking as fallible. |
| A weak judge rewards verbosity or follows injected text | Swap orders, measure held-out agreement and abstain. Keep deterministic and model judgments distinguishable in every report. |
| Replay spends twice after a crash | Durable pre-dispatch reservation, fenced leases, unknown terminal state and a crash test at the HTTP boundary. |
| A synthetic demo is mistaken for model evidence | Separate fixture, real CPU and proxy benchmark artifacts. State the workload and limitations next to every headline. |

**CV evidence.** The most useful portfolio artifacts are a streaming fault benchmark for inference serving, a reproducible cohort and calibration report for LLM evaluation, a transactional budget and crash test for distributed systems, and a least-privilege Helm and Terragrunt delivery path for platform engineering. Link each to a runnable command and a measured result. Claim only the environments actually exercised.
