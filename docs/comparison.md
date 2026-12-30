# Hands-on comparison

The README and the plan compare shadowlane with [EvalShift](https://github.com/evalshift/evalshift-cli) and [LiteLLM Lens](https://docs.litellm.ai/docs/proxy/lens/model-optimizations) from their documentation. This page records what happened when one of them was run, on 30 December 2026.

- **EvalShift was installed and run** on the same two models, the same judge and 40 of the same requests as shadowlane's [recorded CPU run](../README.md#what-is-built-and-what-is-not).
- **Lens was not run.** Its documentation and source were read. What that showed, and what running it would take, is at the end.

Everything below about EvalShift comes from one afternoon with version 1.8.1 on a small shared VM. It is a first impression of a tool its authors know far better, and the numbers come from 40 requests.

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

To compare the two on the same data, the 18 pairs whose answers differed in EvalShift's run were given to shadowlane's judge procedure: the same Phi-4-mini, shadowlane's rubric, each pair asked in both orders ([results](results/evalshift/rejudge-both-orders.jsonl)). The calls were made with a throwaway test around the worker's own judge request code, which is not in the repository.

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

Not run. Read on 30 December 2026: the [model optimizations](https://docs.litellm.ai/docs/proxy/lens/model-optimizations) page, the Lens overview and the gateway connection page, and the source of [BerriAI/lens](https://github.com/BerriAI/lens) at commit `929a339` (version 0.15.0).

| Question | What the docs and the source say |
|---|---|
| Licence and status | MIT outside an `enterprise/` directory, and the repository has no such directory. The docs call Lens a Beta |
| What it is | A separate service with its own ClickHouse, standalone or connected to a LiteLLM gateway. Tracing and analysis come first, and model comparison is one feature |
| Capture | The application records the full request as a `lens.replay.request` attribute on the final model span of its trace. Capture is by instrumentation, not by the gateway alone |
| Shadow mode | After a sampled trace completes, Lens sends its final recorded model request to the candidates through the gateway. The user keeps the original answer |
| Judge | An LLM judge with a rubric scores each answer on its own, out of 10. The request to the judge carries one output (`optimizations/gateway.rs`), so it is not a pairwise comparison and there are no two orders to swap |
| Statistics | A recommendation needs at least 30 scored observations and a 95% normal-approximation lower bound on the paired score difference within a chosen tolerance |
| Output | A table of runs, scores, cost, latency and savings, a side-by-side view per case, and CSV export. No CI gate is described |
| Not stated in the docs | How streaming requests are handled, any masking of personal data, retention |

Running it needs the Lens service and ClickHouse, a LiteLLM gateway with its database, an application instrumented to write the replay attribute, and a comparison created through the admin interface. That was not attempted on this VM. Until it is, everything shadowlane says about Lens is second-hand.

Two differences are visible without running it. Lens needs the application to emit traces with the request attached, where shadowlane copies the request at the proxy. And Lens scores answers one at a time on a scale, where shadowlane and EvalShift compare two answers directly.
