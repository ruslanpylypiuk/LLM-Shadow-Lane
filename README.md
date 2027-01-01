<div align="center">

<img src="assets/icon.svg" width="150" alt="LLM Shadow Lane logo: a brain with a solid live lane and a dashed shadow lane forking off it">

# LLM Shadow Lane

**A proxy that tests a new LLM (a model, a quantization, a system prompt, engine flags) on real traffic without any user seeing it: users keep the answer they get today, a copy of each request goes to the candidate afterwards, and a report says what got worse, how often, and what the change saves.**

<pre>
✅ No SDK, no gateway migration    ✅ Streaming forwarded byte for byte  ✅ Tool calls never executed
✅ PII masked before storage       ✅ Judge asked in both orders         ✅ Intervals and an A/A noise floor
✅ Hard spend limits per run       ✅ Runs on kind, no GPU, no API key   ✅ Versioned JSON report for a gate
</pre>

---

[![CI](https://github.com/ruslanpylypiuk/LLM-Shadow-Lane/actions/workflows/ci.yaml/badge.svg)](https://github.com/ruslanpylypiuk/LLM-Shadow-Lane/actions/workflows/ci.yaml)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)
![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)
![PostgreSQL](https://img.shields.io/badge/PostgreSQL-17-4169E1?logo=postgresql&logoColor=white)
![Helm](https://img.shields.io/badge/Helm-3-0F1689?logo=helm&logoColor=white)
![Status](https://img.shields.io/badge/status-preview-orange)

<p align="center">
  <a href="#why">Why</a> •
  <a href="#measured-results">Results</a> •
  <a href="#how-it-works">How it works</a> •
  <a href="#try-it">Try it</a> •
  <a href="#the-hard-parts">Hard parts</a> •
  <a href="#roadmap">Roadmap</a> •
  <a href="#where-it-sits">Where it sits</a> •
  <a href="ARCHITECTURE.md">Architecture</a>
</p>

&nbsp;

</div>

# Why

Swapping a model, a quantization or a system prompt is cheap to do and hard to judge. An offline eval set says how the candidate does on last quarter's questions. A canary tells you after users have already read the worse answers. Shadow Lane is neither a gateway nor a rollout tool. It is the measurement step before one, and its binary is `shadowlane`:

✅ **Real traffic, no user exposure -** The proxy answers every user from the stable model, byte for byte. The candidate is called from a queue after the response has ended, so nothing on the request path waits for it.</br>
✅ **Nothing to integrate -** It sits in front of any OpenAI-compatible server, self-hosted ones included. No SDK in the application and no move to another gateway.</br>
✅ **Regressions, not averages -** Each pair is checked against its contract (JSON Schema, tool names and arguments), then judged blind in both orders. The report lists the requests that got worse and why.</br>
✅ **Honest about what it does not know -** A confidence interval on the regression rate, a noise floor from an A/A run, a funnel of what was never captured, and a verdict that can be `inconclusive` with the number of samples still needed.</br>
✅ **Bounded -** Every run has a finite member count, deadline and spend limit. Spend is reserved before each call, and a call is never sent twice.</br>

**Status: v0.1 preview.** The pipeline works end to end on fixture servers, on a laptop and on kind, and it has run once against real models on CPU, with a small judge and 100 generated requests. It has seen no production traffic, and the latency target has been measured on one machine only. The [roadmap](#roadmap) says what is built and what is not.

&nbsp;

# Measured results

**These numbers come from scripted fixture servers.** The candidate is scripted to answer a handful of requests wrongly, and the pipeline finds them. That proves the plumbing. It says nothing about any real model, and the report itself says so in its first warning.

`make demo` on kind v0.31 with the Helm chart, two proxy replicas, 200 requests, half of them streamed. The full log is in [docs/results/demo-kind.txt](docs/results/demo-kind.txt).

| Scenario | What was checked | Result |
|---|---|---|
| Serving path | Answers identical to the stable answer | **200 of 200**, 0 client errors |
| Faulty candidate, shadow mode | Regressions found | 7 of 179 evaluated, **3.9%** (95% CI 1.9% to 7.9%), verdict `inconclusive` |
| A/A run, same model on both sides | Noise floor | 0 of 180, **0.0%** |
| Tool-call tripwire | Requests reaching a service the candidate tried to call | **0**, and the worker is blocked from it by NetworkPolicy |
| Fixed candidate, replay mode | Regressions found | 0 of 180, **0.0%** (95% CI 0.0% to 2.1%), verdict `pass`, 0 stable calls |
| Replay with a spend limit below its worst case | Calls sent | **0**, the plan is rejected first |

![The report for the demo run](docs/img/report.png)

**Real models on CPU** ([log](docs/results/cpu/demo-cpu.txt), [report](docs/results/cpu/report.json), [A/A report](docs/results/cpu/aa-report.json), [calibration](docs/results/cpu/calibration.json)). `make demo-cpu` puts Qwen2.5-1.5B-Instruct at Q8_0 behind the proxy as the stable model, shadows it with the same model at Q4_K_M (41% smaller on disk), and has Phi-4-mini judge, all three on llama.cpp. An A/A run asks the stable model every request a second time. The 100 requests are [generated](tools/gen_cpu_requests.py) to be hard for a small model: two-step arithmetic, extraction into a strict schema, a choice between four tools, labels with traps, rewriting under a word limit. One run, on 29 December 2026, on 4 vCPUs:

| Of 95 compared pairs | Q8_0 against itself (A/A) | Q4_K_M against Q8_0 |
|---|---:|---:|
| Second answer worse | 7 of 60 evaluated, **11.7%** (95% CI 5.8% to 22.2%) | 13 of 58 evaluated, **22.4%** (95% CI 13.6% to 34.7%) |
| Second answer better | 8 | 6 |
| Ties | 45 | 39 |
| Unresolved: the judge chose differently when the answers swapped places | 35 | 36, and 1 invalid reply |
| Worse against better, exact binomial test | p = 1.00 | p = 0.17 |
| Broken contracts (JSON Schema, tool names and arguments) | 0 | 0 |

What this run says, and what it does not:

- **It cannot tell the two quantizations apart.** Q4_K_M was judged worse 13 times and better 6 times, which a coin does one time in six. The stable model against itself, with ordinary sampling, was already judged worse 11.7% of the time. That is the noise floor, and it is why an A/A run exists.
- **The judge is the weak part, and the report says so.** Phi-4-mini agreed with 23 of the 30 draft-labelled pairs and 118 of the 120 seeded ones. On real pairs it reversed its choice in 71 of 129 comparisons when the two answers swapped places. Those pairs are counted as unresolved, not guessed, so coverage is 61% and the sensitivity range for the Q4_K_M rate runs from 13.7% to 52.6%.
- **The advisory verdict was `fail`, and that verdict was too blunt.** It compared the regression rate with a fixed 5% limit, and the stable model would fail that limit against itself. Since the run, a policy can set `relativeToNoiseFloor`, and the limit then applies to the difference between the two rates. For this run's counts that difference is 10.7 points with a 95% interval from -3.0 to +24.3, and the verdict is `inconclusive`. The recorded report predates the option and still says `fail`.
- **Some individual finds are real.** For "4 December 2027 at 4:15 pm" the Q4_K_M model wrote the date `4152-12-20` and the time `41:15`, which pass the request's own pattern check. It answered one ticket request in prose where Q8_0 called the tool, and booked 30 minutes for "a quarter of an hour". The Q8_0 model has failures of its own, and both models get most of the arithmetic wrong.
- **The latency figures in this report mean nothing.** Three model servers shared four vCPUs with unrelated work, and the whole run took 3 hours 48 minutes.

A stronger judge and several hundred requests would be needed before this comparison supports a decision. The point of the run is that the pipeline shows that by itself.

**Fault injection on kind** ([log](docs/results/chaos-kind.txt)). 60 seconds of load through two proxy replicas. The candidate was stopped at 10 s and PostgreSQL at 25 s.

| | |
|---|---|
| Requests | 6,188 |
| Client errors | **0** |
| Answers that differed from the stable answer | **0** |
| Captures dropped | 3,803 by the open circuit breaker, 42 store errors, 341 with no free slot, all counted |

**Proxy latency** ([10,000-call run](docs/results/bench-quiet-vm-10k.json), [2,000-call run](docs/results/bench-quiet-vm-2k.json)). The target is under 2 ms added to p95 time to first token. `make bench` sends streamed calls at 200 per second to a scripted upstream that answers its first token after 20 ms, and measures time to first token at the client: directly, through the proxy with capture off, with capture at 100%, and with the store hung, down or out of slots. Conditions are interleaved and repeated five times. Two runs on a 4-vCPU cloud VM (Xeon 2.2 GHz, KVM), with the client, the upstream, the proxy and PostgreSQL all on those four cores:

| Client time to first token, p95 | 2,000 calls x 5 | 10,000 calls x 5 |
|---|---:|---:|
| Direct, median of repetitions | 21.63 ms | 21.79 ms |
| Proxy with capture off, added over direct | +0.18 ms | +0.55 ms |
| Proxy with capture at 100%, added over direct | +0.50 ms | +1.18 ms |
| Capture on against capture off, worst undisturbed repetition | **+0.70 ms** | **+0.64 ms** |
| Store hung, down or out of slots, added over direct | +0.23 to +0.32 ms | +0.55 to +0.68 ms |
| Client errors and altered answers, all conditions | 0 | 0 |

In 9 of the 10 repetitions capture added at most 0.70 ms at p95 over the proxy without capture, and the proxy with capture added at most 1.21 ms over direct access. The tenth, in the longer run, was hit by other work on the VM: capture-off read 80.6 ms and capture-on 66.8 ms at p95 while direct access in the same repetition read 21.8 ms, so that repetition says nothing about capture either way and is left in the published numbers. One store-down repetition of the same run shows a similar spike (37 ms).

What this does not show: everything shares one machine and talks over loopback, the upstream is scripted, and the rate is far below saturation. A run with the client, the proxy and the model server on separate hosts is still to do. An [earlier run](docs/results/bench-loaded-vm.json) on the same VM while its load average was 18 to 28 is kept for contrast: there the p95 of direct access itself moved between 24 and 45 ms.

What the tests and the demo found on the way:

- **A race in Go's `httputil.ReverseProxy` cuts streamed responses.** When the upstream answers before the proxy has finished reading the request body, the server closes that body, the transport's next read fails, and the connection is torn down mid-stream. With a stock `ReverseProxy`, between 3 and 17 of 600 streamed requests failed per run under the race detector. The proxy wraps every forwarded body so a read after the end returns `EOF`, and [`internal/proxy/stress_test.go`](internal/proxy/stress_test.go) keeps it fixed.
- **Two open runs deadlocked the capture path.** One `UPDATE` admitted a capture to every matching run, locking run rows in scan order, which differs between concurrent transactions. The local demo, which opens an A/A run next to the candidate run, lost a third of its captures. The capture function now locks runs one at a time in ID order, and `TestTwoOpenRunsUnderConcurrentCaptureAndWork` covers it.
- **The worker read a run's cached spec without its lock**, and several workers could exceed a run's concurrency limit on its first members. Both were found by the race detector in the end-to-end test.
- **A small judge does not stop at the closing brace.** Phi-4-mini followed its JSON verdict with a stray `}` or a sentence, and the strict parser rightly called every such reply invalid. A run can now ask the judge server for structured output (`spec.judge.structuredOutput`), which constrains the reply to the verdict schema.
- **A verdict can fail a candidate for the pipeline's own noise.** Found by the real-model run. The report now warns when the A/A rate is at or above a fixed limit, and `advisoryPolicy.relativeToNoiseFloor` measures the candidate against the A/A run.

&nbsp;

# How it works

```mermaid
flowchart LR
  U[Client] -->|POST /v1/chat/completions| P[proxy]
  P -->|request unchanged| S[Stable model]
  S -->|JSON or SSE, flushed as it arrives| P --> U
  P -. copy, after the response ends .-> DB[(PostgreSQL)]
  DB --> W[worker]
  W -->|one call, never retried| C[Candidate]
  W -->|two blind comparisons| J[Judge]
  W --> DB
  DB --> R[report: JSON + HTML]
```

1. **Forward.** The proxy sends the request to the stable model unchanged and flushes the answer to the client as it arrives. Nothing on this path waits for the database, the candidate or the judge.
2. **Capture.** A copy of the request and the answer lands in a preallocated slot and is handed off after the response ends. The proxy rebuilds it from an allow-list of fields and masks PII before anything is stored. If a slot, a size limit or the database is not available, the copy is dropped and counted.
3. **Shadow.** A worker takes captures from a PostgreSQL queue and calls the candidate once. Tool calls the candidate proposes are kept as data and never executed.
4. **Score.** Deterministic contract checks run first: JSON Schema, tool names and arguments. Then a judge compares the two answers blind, in both orders. Only matching results count, and anything else is "unresolved".
5. **Report.** A versioned JSON document, [`shadowlane.report/v1`](schemas/report.v1.schema.json), plus HTML rendered from it: regression rate with its interval, cost and latency differences, the capture funnel, warnings and an advisory verdict.
6. **Replay.** Stored traces can be run against another candidate later, from a frozen plan that is priced before anything is sent. Replay makes no stable calls.

One Go binary, one image, one PostgreSQL. No operator, no CRD, no web application.

[Read the architecture](ARCHITECTURE.md) • [Read the decisions](docs/decisions.md)

&nbsp;

# Try it

Needs Go 1.27, Docker and `make`. No GPU, no API key, no model download.

```bash
make demo-local     # local processes, PostgreSQL in Docker, about a minute
make demo           # the same scenario on a dedicated kind cluster, with the Helm chart
make demo-cpu       # real models on llama.cpp: 5.5 GB of weights, and hours on a small machine
make chaos          # after `make demo`: stop the candidate, then PostgreSQL, under load
make demo-down      # removes only the demo cluster
```

This is what `make demo` printed on 2026-12-29, shortened:

```text
== network guard
worker -> tripwire: blocked by NetworkPolicy

== open an A/A run and the candidate run, then send 200 requests through the proxy
sent 200 · identical to the stable answer 200 (100 streamed) · altered 0 · client errors 0

== report: faulty candidate, shadow mode
regressions  7 / 179 evaluated = 3.9% (95% CI 1.9% to 7.9%)
coverage     99.4% of 180 selected · sensitivity range 3.9% to 4.4%
outcomes     0 improvements · 172 ties · 0 unresolved · 1 candidate failures · 0 not run · 0 pending
why          incorrect 4 · tool_arguments 2 · format 1
noise floor  0.0% (0 / 180) from A/A run demo-aa
funnel       200 incoming · 200 sampled · 200 handed off · 200 stored · 180 admitted
advisory     INCONCLUSIVE: regression rate upper bound 7.9% is above the 5.0% limit
             about 1334 more evaluated pairs needed if the observed rate holds

== replay the same traces against the fixed candidate
regressions  0 / 180 evaluated = 0.0% (95% CI 0.0% to 2.1%)
advisory     PASS: regression rate upper bound 2.1% is within the 5.0% limit and every other limit holds
stable calls made by replay: 0

== budget: the same replay with a spend limit that cannot cover its worst case
plan rejected, nothing was sent: worst case 654718, limit 10
```

The demo writes `artifacts/report.html`, `report.json`, `manifest.json` and their checksums. Samples from the run above are in [docs/results](docs/results). `report-private.html` adds the sanitized text of every case:

![One regression, expanded](docs/img/drilldown.png)

## On your own traffic

```bash
helm install shadowlane charts/shadowlane \
  --set config.serving.stable.baseURL=http://vllm:8000 \
  --set config.serving.stable.revision=my-model-q8 \
  --set database.existingSecret=shadowlane-db      # a Secret with key `url`
```

Capture is off until `config.capture.enabled` is set. The chart's NetworkPolicies deny by default: list the stable upstream, the inference endpoints and the database under `networkPolicy.proxyEgressTo`, `workerEgressTo` and `databaseEgressTo` ([values-demo.yaml](charts/shadowlane/values-demo.yaml) shows how). Point clients at the `shadowlane-proxy` service, declare the candidate and judge under `config.endpoints`, then:

```bash
shadowlane open -f run.yaml                 # start a shadow run
shadowlane close my-run                     # stop admission; admitted work drains
shadowlane status --wait 30m my-run
shadowlane report --run my-run --json report.json --html report.html
shadowlane report --run my-run --exit-code  # 0 pass, 1 fail, 2 inconclusive
shadowlane replay -f replay.yaml --dry-run  # prints a plan digest and the worst-case spend
shadowlane replay -f replay.yaml --plan sha256:...
shadowlane import -f import.yaml --pairs pairs.jsonl   # score pairs another system produced
shadowlane rescore -f rescore.yaml          # score a sealed run's stored answers again with another judge
```

Run specs are in [examples/runs](examples/runs). A team that already has both answers to each request can skip the proxy: [docs/import.md](docs/import.md). A sealed run can be scored again with a better judge, without calling either model again: [docs/rescore.md](docs/rescore.md). The CLI runs anywhere it can reach the database as the user that owns the schema. In the demo it runs inside the worker pod.

The proxy and the worker do not need the rights of the user that owns the schema. `migrate` keeps a capture role that can call two functions and read nothing, and a worker role that cannot create a run or raise a budget. Give each pod its own Secret with `database.proxyExistingSecret` and `database.workerExistingSecret` ([docs/database-roles.md](docs/database-roles.md)).

Metrics, spans and how to turn tracing on are in [docs/observability.md](docs/observability.md).

Limits to know about: one API (`POST /v1/chat/completions`, one choice, function tools). Requests with images or unknown extension fields are forwarded and not evaluated. Per-run concurrency and rate limits are enforced per worker process, so the chart runs one worker. The candidate is called after the stable response ends, so the two arms do not see the same load.

## On AWS

[`infra/modules/shadowlane-aws`](infra/modules/shadowlane-aws) is a Terraform module for the database: a private RDS PostgreSQL with its own KMS key, a password that RDS keeps in Secrets Manager, TLS required, and a security group that admits only the workload. [`infra/live/example`](infra/live/example) is a Terragrunt stack that adds a VPC and an EKS cluster around it, and [`deploy/argocd`](deploy/argocd/application.yaml) releases the chart with Argo CD.

CI runs `terraform validate` on the module and `terragrunt hcl validate` on the stack. The values in the Argo CD manifest were rendered through the chart once, by hand. None of it has been planned or applied against an AWS account, so read the plan before you trust it.

## Test locally

```bash
make check      # lint, helm lint, and every test under the race detector
make test       # unit and integration tests; starts a throwaway PostgreSQL 17 in Docker
make lint       # golangci-lint v2.16 (install it first)
make helm-lint  # the chart with the demo values
make bench      # what the proxy adds to time to first token, with the fault matrix
make infra-check # terraform fmt and validate, terragrunt hcl validate (install both first)
make release-image # both binaries, the chart and the multi-arch image, into dist/ (needs a buildx container builder)
make vuln       # govulncheck: known vulnerabilities the Go code can reach
make image-scan # Grype on the image: high and critical findings fail (install grype first)
```

&nbsp;

# The hard parts

| Problem | What Shadow Lane does |
|---|---|
| Streaming | Chunks are flushed to the client as they arrive, and the copy is parsed afterwards. Time to first token is measured the same way on both arms. A cut stream is counted, never repaired |
| Tool calls with side effects | Tool calls are compared as data and never executed. There is no tool executor in the code, and the worker's NetworkPolicy allows only the database and the declared inference endpoints. The demo has a candidate propose a destructive call against a tripwire service and checks that it got zero requests |
| PII | The proxy rebuilds each request from an allow-list of fields and masks emails, phone numbers, card numbers, IBANs, IP addresses and JWTs before anything is stored. A request that looks like it holds a credential is dropped. Requests changed by masking never enter the headline comparison. Clients can opt out per request with a header. Payloads expire after 7 days ([how](docs/retention.md)). Pattern masking does not catch names or free text, so sensitive routes should stay off |
| Judge noise and position bias | Every pair is judged twice with the answers swapped. Disagreement, abstention and invalid output are "unresolved", not a guess. `shadowlane calibrate` scores the judge against labelled pairs, and an A/A run measures how often the pipeline reports a regression when nothing changed |
| Statistical confidence | A Wilson interval on the regression rate, a sensitivity range for members that could not be evaluated, an exact binomial test for direction, and a seeded paired bootstrap for latency percentiles. The statistics code is tested against SciPy reference values |
| Cost | Every run needs finite limits. Spend is reserved in PostgreSQL before each call and a call is never sent twice. A call whose cost is unknown stays at its ceiling. A replay must fit its worst case before it starts |

The report shows what it does not know. It has a capture funnel by request size (long requests are the ones most likely to be dropped, and a candidate can look good because of what is missing), a list of warnings, and an advisory verdict that can be `inconclusive` with the number of samples still needed.

&nbsp;

# Roadmap

- [x] **Plan.** Two independent architecture plans merged into [ARCHITECTURE.md](ARCHITECTURE.md), with the choices recorded in [docs/decisions.md](docs/decisions.md)
- [x] **Inline proxy.** Byte-exact forwarding, SSE, capture slots, sampling, per-request opt-out, circuit breaker. Unit tests and a 300-request stress test under the race detector
- [x] **Sanitization.** Allow-list rebuild, pattern masking, credential drop
- [x] **Store and queue.** PostgreSQL only: leases with fencing tokens, budget reservations, at-most-once dispatch. Integration tests against PostgreSQL 17
- [x] **Shadow runs, replay plans, A/A noise floor.** End-to-end test in one process, and the two demos
- [x] **Scoring.** Deterministic contract checks and a pairwise judge in both orders, with optional structured output for the judge
- [x] **Statistics and report.** `shadowlane.report/v1` JSON validated against its schema in tests, HTML, advisory verdict
- [x] **Helm chart and kind demo.** NetworkPolicies, fault-injection script. The NetworkPolicy block was observed in the demo
- [ ] **Golden set review.** The calibration set has 30 hand-written pairs with draft labels that no person has reviewed, and 120 generated pairs. Reports flag this
- [x] **Real models.** `make demo-cpu`: two quantizations of Qwen2.5-1.5B and a Phi-4-mini judge on llama.cpp, with pinned weights and a calibration step. One run, and its result is that the judge is too weak to separate them
- [x] **A verdict measured against the noise floor.** `advisoryPolicy.relativeToNoiseFloor` applies the limit to the difference between the run's rate and the A/A rate, with Newcombe's interval. The two runs share requests and are treated as independent samples, which usually widens the interval
- [ ] **A real comparison that supports a decision.** A stronger judge and several hundred requests
- [x] **Latency on one machine.** Capture adds under 1 ms to p95 time to first token in 9 of 10 repetitions, with everything on one 4-vCPU VM
- [ ] **Latency across hosts.** The same benchmark with the client, the proxy and the model server on separate machines
- [x] **EvalShift, hands-on.** Run on the same two models, judge and 40 of the same requests. It needs no infrastructure for a first result and scores tool calls in more detail. It pins the temperature and asks its judge once per pair. Of the 12 pairs its judge decided, 2 kept their verdict when shadowlane asked the same judge in both orders ([docs/comparison.md](docs/comparison.md))
- [x] **LiteLLM Lens, hands-on.** Version 0.15.0 run in Shadow mode behind a LiteLLM gateway on the same 40 requests. It was up in 96 seconds and takes several candidates in one comparison. It needs the application to export traces with the request attached, and its judge scores each answer on its own: 9 of 29 byte-identical answers got a different score the second time, and the baseline did not qualify against itself ([docs/comparison.md](docs/comparison.md#litellm-lens))
- [x] **Import of pairs.** `shadowlane import` scores answer pairs another system produced, from a JSONL file, with the same checks, judge and report and no call to either model. Tested end to end, and run with a real judge on the 60 pairs Lens scored. Not tried on a large file ([docs/import.md](docs/import.md))
- [x] **Re-scoring.** `shadowlane rescore` scores the stored answers of a sealed run again with another judge, rubric or seed, as a new run, with no call to either model. Tested end to end on a sealed import and a sealed replay, including a failed answer, a missing one and the replay's latency carrying over, and run with the Phi-4-mini judge on the 60 imported Lens pairs. With the same seed, 0 of 94 judge replies changed. With another seed, which swaps the order of a pair's two prompts, 2 of 16 changed and one verdict moved. A rescore of a shadow run was checked against fixture servers only. Not run with a stronger judge or on a large run ([docs/rescore.md](docs/rescore.md#a-run-with-a-real-judge))
- [x] **OpenTelemetry spans.** Optional, over OTLP. A capture span links to the caller's span, and a worker's spans link to the capture span, so serving traces gain nothing. Tested end to end with a recorder and against a local OTLP receiver. Not yet looked at in a tracing backend
- [x] **A Grafana dashboard.** Capture funnel, losses, outcomes, call latency and queue delay, shipped by the chart as a ConfigMap. Checked against a local Prometheus and Grafana, not through the sidecar in a cluster
- [x] **Terraform module, Terragrunt stack for AWS, Argo CD application.** A private encrypted RDS PostgreSQL next to an existing EKS cluster, an example stack with VPC and EKS, and an `Application` manifest. Validated in CI. Never planned or applied against an AWS account
- [x] **Scoped database roles.** A capture role for the proxy, a worker role and a read-only role, reset on every `migrate`. The end-to-end tests and the kind demo run under them. Creating the login users and their passwords is left to the operator
- [ ] **An apply on AWS.** A funded sandbox run of the stack, with the scoped roles' login users created on RDS
- [x] **JSON Schemas for the config and the run spec.** For editors and CI. A test keeps them in step with the Go types, and `shadowlane validate` still checks the rules that span fields
- [x] **Daily payload partitions.** Payloads are partitioned by the day they expire, and the hourly cleanup drops a day's partition when the day is over. A payload is unreadable from its expiry and leaves the disk up to 25 hours later. Tested, including the upgrade of a database that holds payloads. Not tried on a large table or under load
- [x] **Vulnerability scanning.** govulncheck and a Grype scan of the image run on every change and weekly, and the base image is pinned by digest. The first run found one reachable advisory in `golang.org/x/net`, fixed by an upgrade
- [ ] **Signed image, SBOM, releases.** The release workflow is written: multi-arch image with SBOM and provenance, cosign signatures, the chart as an OCI artifact. CI runs its build half on every pull request. No tag has been pushed, so nothing is published or signed yet

&nbsp;

# Where it sits

Mirroring traffic is a configuration flag in several gateways, and Shadow Lane is not a gateway. [LiteLLM Lens](https://docs.litellm.ai/docs/proxy/lens/model-optimizations) already documents shadow replay with a judge and a cost and latency comparison, and [EvalShift](https://github.com/evalshift/evalshift-cli) documents offline replay with a pairwise judge, statistics and a CI gate. A team on LiteLLM should look at Lens first. A team that can add an SDK to its application and needs only offline tests should look at EvalShift first.

What Shadow Lane adds is narrow: capture with no SDK and no gateway migration, in front of any OpenAI-compatible server including self-hosted ones, a report that counts its own losses and measures its own judge, and a versioned report a separate release gate can consume. [ARCHITECTURE.md, section 2](ARCHITECTURE.md#2-prior-art-and-gap) lists what was checked and where. Both have since been installed and run on this project's CPU demo requests, and [docs/comparison.md](docs/comparison.md) records what each reported and where each is the better choice.

Shadow Lane does not serve candidate answers, shift traffic or promote anything. A release gate is a separate project that reads the report.

&nbsp;

# Documentation

| Document | What's in it |
|---|---|
| [Architecture](ARCHITECTURE.md) | The plan: components, data model, flows, failure modes, prior art. A note at its top lists where v0.1 differs |
| [Decisions](docs/decisions.md) | How two independent plans were merged, and which side each choice came from |
| [Source plans](docs/plans) | The two plans as they were written |
| [Report schema](schemas/report.v1.schema.json) | `shadowlane.report/v1`, the contract a release gate reads, with a [valid example](schemas/examples/report.valid.json) |
| [Config schema](schemas/config.v1alpha1.schema.json), [run schema](schemas/run.v1alpha1.schema.json) | Every key of the deployment config and the run spec, with defaults and ranges |
| [Results](docs/results) | The demo log, the fault-injection log, the three benchmark runs, the reports the demo produced, and the [real-model run](docs/results/cpu) |
| [Observability](docs/observability.md) | The Prometheus metrics, the Grafana dashboard, the OpenTelemetry spans and their attributes, and how to turn tracing on |
| [Hands-on comparison](docs/comparison.md) | EvalShift and LiteLLM Lens run on the same models and requests, with their outputs in [docs/results/evalshift](docs/results/evalshift) and [docs/results/lens](docs/results/lens) |
| [Importing pairs](docs/import.md) | Scoring answer pairs from another system: the file format, the run spec, what is sanitized and what such a report cannot say |
| [Re-scoring a run](docs/rescore.md) | Scoring a sealed run's stored answers again with another judge: the run spec, what is copied, what the report says and how late it can be done |
| [Database roles](docs/database-roles.md) | What the proxy, the worker and a reader may do in PostgreSQL, how to create their users, and what was checked |
| [Retention](docs/retention.md) | What is kept for how long, how a payload expires, what the cleanup job does, and the upgrade to partitions |
| [Releasing](docs/releasing.md) | What a version tag publishes, how to cut a release and how to verify one |
| [Run specs](examples/runs) | A shadow run, an A/A run and a replay |
| [AWS module](infra/modules/shadowlane-aws/README.md), [example stack](infra/live/example/README.md) | What the Terraform module creates, how the database URL reaches the cluster, cost and teardown |
| [Chart values](charts/shadowlane/values.yaml) | Every Helm value, and [the demo's](charts/shadowlane/values-demo.yaml) |
| [Golden set](internal/eval/golden/v1/README.md) | The labelled pairs the judge is calibrated on, and their review state |

The layout is `cmd/shadowlane` (every role and the CLI), `internal/proxy`, `internal/capture`, `internal/privacy`, `internal/store`, `internal/runner`, `internal/eval`, `internal/plan`, `internal/report`, `internal/telemetry`, `internal/fixture`, `migrations` and `charts/shadowlane`.

&nbsp;

### How it is built

The code is written with the help of AI coding tools. The architecture was planned twice, independently, and the two plans were merged with every choice recorded in [docs/decisions.md](docs/decisions.md). Every change has to pass the same CI as any other change: lint, the full test suite under the race detector against PostgreSQL, and the demo on kind.

&nbsp;

### License

LLM Shadow Lane is released under the [Apache 2.0](LICENSE) license.
