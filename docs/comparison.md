# Hands-on comparison

The README and the plan compare shadowlane with [EvalShift](https://github.com/evalshift/evalshift-cli) and [LiteLLM Lens](https://docs.litellm.ai/docs/proxy/lens/model-optimizations) from their documentation. This page records what happened when both were run, on 30 and 31 December 2026.

- **EvalShift was installed and run** on the same two models, the same judge and 40 of the same requests as shadowlane's [recorded CPU run](../README.md#what-is-built-and-what-is-not).
- **Lens was installed and run** in Shadow mode on the same 40 requests, with the same two models and the same judge behind a LiteLLM gateway.

Everything below comes from one afternoon with EvalShift 1.8.1 and one evening with Lens 0.15.0 on a small shared VM. These are first impressions of tools their authors know far better, and the numbers come from 40 requests.

## EvalShift

### Setup

EvalShift is a Python CLI (Apache-2.0) that calls models through LiteLLM. It was installed from PyPI into a container: `evalshift` 1.8.1 with `litellm` 1.105.7.

| | |
|---|---|
| Source model | Qwen2.5-1.5B-Instruct Q8_0 on llama.cpp |
| Target model | the same model at Q4_K_M |
| Judge | Phi-4-mini-instruct Q4_K_M |
| Suite | 40 requests from [`examples/cpu/requests.jsonl`](../examples/cpu/requests.jsonl): the first 30 with plain-text answers and the first 10 that offer tools ([`suite.py`](results/evalshift/suite.py)) |
| Config | [`evalshift.yaml`](results/evalshift/evalshift.yaml): the judge criterion and the limits that `evalshift init --profile quantization` writes, with the judge set to blocking |

The setup was `evalshift init`, one config file and one JSONL file. Two things needed changing on the way:

- **Tool definitions.** The suite wants `{name, description, input_schema}`. The requests carry OpenAI's `{type, function: {name, parameters}}`. `evalshift validate` named every offending field.
- **The self-hosted target.** With the target as `hosted_vllm/...`, the run stopped with an uncaught `ToolParseError: cannot detect provider for model id` at the first answer that carried a tool call, 3 calls in ([log](results/evalshift/hosted_vllm-crash.txt)). The parser knows the `openai/`, `anthropic/`, `gemini/` and DeepSeek response shapes. Naming the target `deepseek/...` and pointing `DEEPSEEK_API_BASE` at the llama.cpp server, which EvalShift's FAQ describes, worked.

### What it reported

**Q4_K_M against Q8_0** ([console](results/evalshift/q8-vs-q4/console.txt), [decision](results/evalshift/q8-vs-q4/migration_decision.json), [report](results/evalshift/q8-vs-q4/report.html)). 80 answers in 5 minutes, then 30 judge calls.

| | |
|---|---|
| Answer pairs that were byte-identical | 20 of 40 |
| Judge, 30 text pairs | 18 ties (12 of them identical answers), target better 7, source better 5 |
| Regression rate, text | 5 of 30, 16.7% (95% CI 7.3% to 33.6%) |
| Paired test on judge scores | Wilcoxon p = 0.56, severity `none` |
| Tool selection, 10 pairs | 3 diverged |
| Tool arguments, 10 pairs | 1 drifted |
| Verdict | `fail`: 18% regressions overall against a 2% limit |

**Q8_0 against itself** ([console](results/evalshift/aa/console.txt), [decision](results/evalshift/aa/migration_decision.json)). The same server under a second model name, so the target's answers were generated again.

| | |
|---|---|
| Answer pairs that were byte-identical | 39 of 40 |
| Judge, 30 text pairs | 29 ties, target better 1 |
| Regressions | 0 |
| Verdict | `fail`: latency up 27.9% against a 20% limit |

The latency verdict says nothing about EvalShift. The source timings were reused from its cache of the first run and the target timings were measured later on a VM that other work was loading. shadowlane's own CPU run has the same disclaimer.

### What the two runs show about method

**1. EvalShift pins the sampling. shadowlane replays what the client sent.** EvalShift sends `temperature=0` on every call, so the same model against itself gave the same bytes 39 times in 40 and the A/A run had nothing to judge. The requests in this suite do not set a temperature. Behind shadowlane's proxy the models therefore sampled as the server's default says, and the stable model against itself was judged worse in 7 of 60 pairs (11.7%).

These are different questions. EvalShift isolates the change in the model. shadowlane measures the change as traffic would meet it, and pays for that with a noise floor it then has to measure. Neither answer is the wrong one.

**2. One judge call in a random order, or two calls in both orders.** EvalShift asks the judge once per pair and randomizes which answer is shown first. shadowlane asks twice, once in each order, and counts a pair as unresolved when the two verdicts differ.

To compare the two on the same data, the 18 pairs whose answers differed in EvalShift's run were given to shadowlane's judge procedure: the same Phi-4-mini, shadowlane's rubric, each pair asked in both orders ([results](results/evalshift/rejudge-both-orders.jsonl)). The calls were made with a throwaway test around the worker's own judge request code, which is not in the repository. `shadowlane import` was added afterwards to do this properly ([docs/import.md](import.md)), and the Lens pairs below were scored with it.

| EvalShift's verdict, one call | Pairs | Same verdict in both orders | Opposite verdict in both orders | Verdict changed when the answers swapped |
|---|---:|---:|---:|---:|
| Target worse | 5 | 0 | 1 | 4 |
| Target better | 7 | 1 | 0 | 6 |
| Tie | 6 | 5 | 0 | 1 (an invalid reply) |

Of the 12 pairs EvalShift's judge decided, 2 got one verdict in both orders, and one of those two was the opposite of EvalShift's. In the other 10 the judge chose by position: in 9 of them it picked whichever answer was shown second, both times. None of the 5 regressions behind EvalShift's 16.7% was confirmed.

This is mostly a statement about a 3.8-billion-parameter judge. EvalShift's scaffold leaves the judge advisory until a suite is larger, for this reason, and this run set it to blocking to see a judge-driven verdict. The rubric and the prompt also differ between the two tools, so the 18 pairs were not judged under identical instructions. What the table does show is what a single call hides: a random order keeps position bias from favouring one side, and the noise still lands in the regression rate as if it were signal. Asking twice turns it into a number the report can show, at twice the judge cost.

**3. Both verdicts were `fail` for the same reason.** EvalShift's quantization profile allows 2% regressions and shadowlane's fixed limit was 5%. With a small judge and a few dozen pairs neither limit can be met. EvalShift said so in its own output: its 2% budget "is below the 3.3% granularity of 30 scored comparisons — effective tolerance is zero at this sample size". Its paired test found no significant difference (p = 0.56), as shadowlane's exact test did not (p = 0.17). shadowlane now has a verdict measured against the A/A rate, which returns `inconclusive` for its recorded counts.

**4. A tool call that both models got wrong counted against the target.** For "Exports of more than 2,000 rows time out for a few enterprise accounts. It needs an owner this week", the source called `get_weather` for New York and the target answered in prose. Neither opened a ticket. EvalShift's divergence check scores the target against the source, so this was a regression. With expected tool calls in the suite its conformance check would have marked both sides as missing. shadowlane has no ground truth either: its judge is told that two wrong answers tie, and whether Phi-4-mini follows that is another matter.

### What each tool has that the other lacks

Seen in this run:

| EvalShift | shadowlane |
|---|---|
| A first result in minutes, from a JSONL file, with no proxy, database or cluster | Captures traffic at a proxy, so the application needs no SDK and no code change |
| Tool calls scored field by field, with a strategy per argument | Tool calls checked against the request's own schema, then left to the judge |
| Several evaluators at once, with a correction for multiple tests and effect sizes | One regression rate with a Wilson interval, a sensitivity range and an exact test |
| Budgets per slice, and a warning when a budget is finer than the sample can express | An A/A run as a measured noise floor, and a verdict relative to it |
| A response cache, so a second run costs nothing for unchanged calls | Spend reserved before each call, and a replay that must fit its worst case first |
| Cost estimates from LiteLLM's price table | Streaming timings (time to first token) measured the same way on both arms |

Not tried, so not compared: EvalShift's capture SDK, its hosted service, its GitHub Action, its embedding evaluator (the llama.cpp servers were not serving embeddings), multi-round agent replay and trace rules.

### Which one to use

- You can change the application, or already have a suite of prompts, and want a migration check in CI today: **EvalShift**. It needs no infrastructure for a first result, and its tool-call checks are more detailed.
- You cannot touch the application, the traffic is streamed, or the model server is self-hosted behind an OpenAI-compatible endpoint: **shadowlane's proxy** is the part EvalShift does not have. EvalShift captures through an SDK in the application or imports traces you already have, and a self-hosted provider prefix stopped this run until the model was renamed.
- You want to know how much of a difference is the judge and the sampling: run an A/A either way. EvalShift's is quiet by construction at temperature 0, which tells you about the model and not about production sampling.

For offline comparison of two models on a fixed suite, EvalShift does more than shadowlane does. What shadowlane adds is the capture at the proxy, the measured noise floor and the judge asked in both orders.

## LiteLLM Lens

### Setup

Lens is a separate service (MIT, and its docs call it a Beta) that stores agent traces in its own ClickHouse. Model comparison is one of its features. Version 0.15.0 was run from its `deploy/lens/compose.yaml`.

| | |
|---|---|
| Lens | `ghcr.io/berriai/lens:0.15.0` with ClickHouse 26.9.6.6, standalone. `docker compose up --wait` took 96 seconds including the image pulls |
| Gateway | LiteLLM 1.116.0 in a container, with no database, and four model names in [`litellm.yaml`](results/lens/litellm.yaml) |
| Baseline | `qwen-q8`: Qwen2.5-1.5B-Instruct Q8_0 on llama.cpp |
| Candidates | `qwen-q4`: the same model at Q4_K_M. `qwen-q8-again`: the baseline's own server under a second name, as an A/A arm |
| Judge | `phi-judge`: Phi-4-mini-instruct Q4_K_M, with the default rubric from the Lens UI's code |
| Requests | The 40 requests of the EvalShift run, sent at temperature 0 as EvalShift sends them: 30 with plain-text answers as agent `sl-text`, 10 that offer tools as agent `sl-tools` |
| Comparisons | Two, in Shadow mode, with 100% of traffic and every answer judged |

At the end of the run the stack held about 150 MB for Lens, 580 MB for ClickHouse and 840 MB for the gateway.

What it took beyond `docker compose up`:

- **A gateway.** Lens replays and judges through a LiteLLM gateway. Two lines in its `.env` (`LENS_GATEWAY_API_BASE`, `LENS_GATEWAY_API_KEY`) and a restart were enough. Each model in the gateway config was given `mode: chat`, because Lens keeps only the models the gateway reports as chat models.
- **An instrumented application.** Lens replays the request it finds in a `lens.replay.request` attribute on the final model span of a trace. Nothing at the gateway records it. A short script stood in for the application: it asks the baseline through the gateway and exports two spans per request over OTLP ([`agent.py`](results/lens/agent.py)).
- **A comparison.** Created with one call to the admin API. The request body was taken from the repository's tests, since the docs describe the UI. The UI was not opened in this run.

### What it reported

The 40 baseline calls took about 6 minutes. Lens made 80 replay calls and 102 judge calls, one at a time, and the last result arrived 31 minutes after the comparisons were created. The results are the API's own JSON ([text](results/lens/sl-text.json), [tools](results/lens/sl-tools.json), [summary](results/lens/summary.txt)).

**Plain-text answers, 30 requests.** Scores are out of 10.

| | Baseline Q8_0 | Q4_K_M | Q8_0 again (A/A) |
|---|---:|---:|---:|
| Answers scored | 30 | 30 | 30 |
| Mean score | 9.03 | 8.63 | 8.63 |
| Answers byte-identical to the baseline's | | 12 | 29 |
| Identical answers that got a different score | | 5 of 12 | 9 of 29 |
| Scored better, the same, worse than the baseline | | 5, 19, 6 | 5, 21, 4 |
| Mean paired difference | | -0.40 | -0.40 |
| 95% lower bound of the difference | | -1.50 | -1.46 |
| Within the tolerance of 0.2 | | no | no |

**Requests that offer tools, 10 requests.**

| | Baseline Q8_0 | Q4_K_M | Q8_0 again (A/A) |
|---|---:|---:|---:|
| Recorded answers that were tool calls | 10 | | |
| Replays rejected: "The model did not produce a complete final answer" | | 8 | 10 |
| Answers scored | 10 | 2 | 0 |
| Mean score | 1.00 | 10.00 | |

The "within the tolerance" row is the rule in the Lens UI's code: at least 30 paired scores, no errors on either side, a known cost, and the lower bound of the paired difference no further below zero than the tolerance. The UI's own function, run on the saved results with Node, gave the same answers as [`analyze.py`](results/lens/analyze.py). No candidate qualified in either comparison.

### What the run shows about method

**1. One score per answer, from one judge call.** Lens does not show the judge two answers. It asks for a score for each answer on its own, and the judge request carries no temperature, so the judge samples as its server's default says. The same model at temperature 0 gave the same bytes in 29 of 30 answers, and 9 of those 29 identical answers received a different score the second time. The answer "72" scored 10 and then 0. The answer "23" scored 10 and then 0.

The result is that the candidate and the baseline's own copy got the same verdict from the same numbers: a mean difference of -0.40 and a lower bound near -1.5 against a tolerance of 0.2. Lens was right not to recommend Q4_K_M, and it would not have recommended the baseline to itself either. This is the noise floor again, in a third tool. It is mostly a statement about a 3.8-billion-parameter judge, as it was with EvalShift. A stronger judge would score more steadily. The structure would stay: nothing in a comparison says how much two scores of the same text differ unless an A/A candidate is added by hand, as here.

Adding one was easy. A comparison takes up to eight candidates, so the A/A arm cost one more model name at the gateway.

**2. Shadow replay compares final text answers.** It replays the last model call of a trace and expects prose back. A reply that is a tool call is rejected as incomplete, which removed 18 of the 20 tool replays. The baseline's recorded tool calls had no text, so the judge scored empty strings, 9 of 10 at zero. The two Q4_K_M replies that were scored were prose where the baseline had called a tool, and both got 10.

This is the wrong test set for that mode more than a fault in it. In an agent the last model call usually is prose, and Lens has a separate full-agent mode that runs the whole agent from its SDK, which was not tried. For single-turn requests whose correct answer is a tool call, Shadow mode has nothing to say. EvalShift compared the calls field by field, and shadowlane checks them against the request's schema before its judge sees them.

**3. Capture is by instrumentation.** The application has to export traces and attach the request to the right span. A team that already traces its agents has most of this. A team with an application it cannot change has none of it, and that is the case shadowlane's proxy is for. The source sends every replay with `stream: false`, so a streamed request is compared by its final text and not by its timing.

**4. Cost and latency need the gateway to be connected, and a quiet machine.** The replays carried the cost the gateway returned. The baseline's recorded calls had no cost, because Lens prices them from spend records the gateway exports to it, and that export (`LITELLM_LENS_URL` with a shared service token) was not set up here. Without a baseline cost there are no savings, and without savings the UI recommends nothing, whatever the scores. The latency column put the same server at 2.7 seconds against 6.1 for the same requests, the second number measured by the stand-in application while replays were already running. Here it measured the VM.

### The same pairs under shadowlane's checks and judge

The 30 plain-text pairs of each candidate were converted to a pairs file ([`to_pairs.py`](results/lens/to_pairs.py)) and given to `shadowlane import` with the same Phi-4-mini judge ([specs](results/lens/import-q4.yaml), [reports](results/lens/import)). No model was called again. The judge was asked 38 times and the two runs took under 10 minutes.

Two pairs contain an email address. shadowlane masks them and keeps masked pairs out of its headline, so 28 pairs count below. Both were ties.

| | Lens | shadowlane |
|---|---|---|
| **Q8_0 again (A/A)** | 5 better, 21 the same, 4 worse | 27 ties, 1 worse |
| Why | 9 identical answers were scored differently the second time | The 27 identical pairs are ties without a judge call. The one pair that differed was judged worse in both orders |
| **Q4_K_M** | 5 better, 19 the same, 6 worse | 12 ties without a judge call. Of 16 judged pairs: 3 ties, 2 better, 1 worse, 10 unresolved |
| Why | 5 of the 12 identical answers were scored differently | In 10 of the 16 judged pairs the verdict changed when the two answers swapped places |
| Result | Not within tolerance, for either candidate | Regression rate 1 of 18, 5.6% (95% CI 1.0% to 25.8%), against a noise floor of 1 of 28. Inconclusive |

Both tools decline to recommend Q4_K_M, and both are right to. They differ in what they show. Lens reports a mean difference of -0.40 with the judge's inconsistency folded into it. shadowlane reports that 10 of the 16 pairs it had to judge are unresolved and that the judge is uncalibrated, and gives a rate only for the pairs that held. With this judge neither number is evidence about the model.

A later import of the same Q4_K_M file gave 2 worse in 19, not 1 in 18. One pair's verdict depends on which of its two judge prompts is sent first, and at the time each import decided that anew. [Re-scoring a run](rescore.md#a-run-with-a-real-judge) has the measurement.

### What each tool has that the other lacks

Seen in this run:

| Lens | shadowlane |
|---|---|
| Up to eight candidates in one comparison, each replayed from the same traces | One candidate per run, and an A/A run beside it |
| A trace store, and each result carries the trace and span it came from | A copy of the request and the response at the proxy, kept only until it expires |
| Running in 96 seconds from one compose file, with results over an HTTP API | A proxy, a worker and PostgreSQL to deploy first |
| Cost as the gateway reports it for each replay | Cost from prices declared in the run, reserved before each call |
| Needs the application to export traces with the request attached | Needs no change to the application |
| A score per answer, from one judge call | Two answers compared directly, in both orders, with disagreements counted as unresolved |
| No measure of its own noise unless an A/A candidate is added | An A/A run, and a verdict measured against it |
| Tool-call replies rejected in Shadow mode | Tool calls checked against the request's schema, then judged |

Not tried, so not compared: the Lens UI and its side-by-side view, CSV export, Live mode with user feedback as the judge, Offline mode on a saved dataset, full-agent runs from the SDK, sampling less than all traffic, Lens inside a LiteLLM deployment with its spend export, and everything Lens does with traces besides comparing models. The docs do not say how personal data in traces is masked or how long payloads are kept, and this run did not find out.

### Which one to use

- You already run a LiteLLM gateway and trace your agents: **Lens**. The comparison is a feature of tooling you have, several candidates fit in one run, and each result links to its trace.
- You cannot change the application, or the answers that matter are tool calls or streams: **shadowlane's proxy** records the request without instrumentation and compares what came back.
- Either way, add the baseline as its own candidate once. If it does not qualify against itself, no candidate's result means anything yet.
