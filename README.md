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

**Status: v0.1 preview.** The pipeline works end to end on fixture servers, on a laptop and on kind. It has not been run against a real model yet, and the latency target has been measured on one machine only. The [roadmap](#roadmap) says what is built and what is not.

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
```

Run specs are in [examples/runs](examples/runs). The CLI runs anywhere it can reach the database. In the demo it runs inside the worker pod.

Limits to know about: one API (`POST /v1/chat/completions`, one choice, function tools). Requests with images or unknown extension fields are forwarded and not evaluated. Per-run concurrency and rate limits are enforced per worker process, so the chart runs one worker. The candidate is called after the stable response ends, so the two arms do not see the same load.

## Test locally

```bash
make check      # lint, helm lint, and every test under the race detector
make test       # unit and integration tests; starts a throwaway PostgreSQL 17 in Docker
make lint       # golangci-lint v2.16 (install it first)
make helm-lint  # the chart with the demo values
make bench      # what the proxy adds to time to first token, with the fault matrix
```

&nbsp;

# The hard parts

| Problem | What Shadow Lane does |
|---|---|
| Streaming | Chunks are flushed to the client as they arrive, and the copy is parsed afterwards. Time to first token is measured the same way on both arms. A cut stream is counted, never repaired |
| Tool calls with side effects | Tool calls are compared as data and never executed. There is no tool executor in the code, and the worker's NetworkPolicy allows only the database and the declared inference endpoints. The demo has a candidate propose a destructive call against a tripwire service and checks that it got zero requests |
| PII | The proxy rebuilds each request from an allow-list of fields and masks emails, phone numbers, card numbers, IBANs, IP addresses and JWTs before anything is stored. A request that looks like it holds a credential is dropped. Requests changed by masking never enter the headline comparison. Clients can opt out per request with a header. Payloads expire after 7 days. Pattern masking does not catch names or free text, so sensitive routes should stay off |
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
- [x] **Scoring.** Deterministic contract checks and a pairwise judge in both orders. Exercised only with a scripted judge
- [x] **Statistics and report.** `shadowlane.report/v1` JSON validated against its schema in tests, HTML, advisory verdict
- [x] **Helm chart and kind demo.** NetworkPolicies, fault-injection script. The NetworkPolicy block was observed in the demo
- [ ] **Golden set review.** The calibration set has 30 hand-written pairs with draft labels that no person has reviewed, and 120 generated pairs. Reports flag this
- [ ] **A real model on either side.** `make demo-cpu`, two quantizations of a small model on llama.cpp, is not built
- [x] **Latency on one machine.** Capture adds under 1 ms to p95 time to first token in 9 of 10 repetitions, with everything on one 4-vCPU VM
- [ ] **Latency across hosts.** The same benchmark with the client, the proxy and the model server on separate machines
- [ ] **Hands-on comparison** with LiteLLM Lens and EvalShift. So far both were only read about
- [ ] **OpenTelemetry spans and a Grafana dashboard.** Prometheus metrics are built
- [ ] **Terraform module, Terragrunt stack for AWS, Argo CD application**
- [ ] **JSON Schemas for the config and the run spec.** Both are validated strictly in Go today: unknown keys are errors
- [ ] **Daily table partitions.** Expiry deletes rows through an hourly CronJob today
- [ ] **Signed image, SBOM, releases**

&nbsp;

# Where it sits

Mirroring traffic is a configuration flag in several gateways, and Shadow Lane is not a gateway. [LiteLLM Lens](https://docs.litellm.ai/docs/proxy/lens/model-optimizations) already documents shadow replay with a judge and a cost and latency comparison, and [EvalShift](https://github.com/evalshift/evalshift-cli) documents offline replay with a pairwise judge, statistics and a CI gate. A team on LiteLLM should look at Lens first. A team that can add an SDK to its application and needs only offline tests should look at EvalShift first.

What Shadow Lane adds is narrow: capture with no SDK and no gateway migration, in front of any OpenAI-compatible server including self-hosted ones, a report that counts its own losses and measures its own judge, and a versioned report a separate release gate can consume. [ARCHITECTURE.md, section 2](ARCHITECTURE.md#2-prior-art-and-gap) lists what was checked and where. Those comparisons come from reading documentation. None of the other tools was installed or run.

Shadow Lane does not serve candidate answers, shift traffic or promote anything. A release gate is a separate project that reads the report.

&nbsp;

# Documentation

| Document | What's in it |
|---|---|
| [Architecture](ARCHITECTURE.md) | The plan: components, data model, flows, failure modes, prior art. A note at its top lists where v0.1 differs |
| [Decisions](docs/decisions.md) | How two independent plans were merged, and which side each choice came from |
| [Source plans](docs/plans) | The two plans as they were written |
| [Report schema](schemas/report.v1.schema.json) | `shadowlane.report/v1`, the contract a release gate reads, with a [valid example](schemas/examples/report.valid.json) |
| [Results](docs/results) | The demo log, the fault-injection log, the three benchmark runs, and the reports the demo produced |
| [Run specs](examples/runs) | A shadow run, an A/A run and a replay |
| [Chart values](charts/shadowlane/values.yaml) | Every Helm value, and [the demo's](charts/shadowlane/values-demo.yaml) |
| [Golden set](internal/eval/golden/v1/README.md) | The labelled pairs the judge is calibrated on, and their review state |

The layout is `cmd/shadowlane` (every role and the CLI), `internal/proxy`, `internal/capture`, `internal/privacy`, `internal/store`, `internal/runner`, `internal/eval`, `internal/plan`, `internal/report`, `internal/fixture`, `migrations` and `charts/shadowlane`.

&nbsp;

### How it is built

The code is written with the help of AI coding tools. The architecture was planned twice, independently, and the two plans were merged with every choice recorded in [docs/decisions.md](docs/decisions.md). Every change has to pass the same CI as any other change: lint, the full test suite under the race detector against PostgreSQL, and the demo on kind.

&nbsp;

### License

LLM Shadow Lane is released under the [Apache 2.0](LICENSE) license.
