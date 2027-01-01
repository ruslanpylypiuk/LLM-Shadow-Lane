# Importing pairs

`shadowlane import` scores answer pairs that another system produced. It is for a team that already has both answers to each request, from a gateway's mirror, another evaluation tool or a batch job, and wants shadowlane's checks, its judge in both orders and its report without routing traffic through the proxy.

An imported run calls neither model. The worker only checks and judges.

## The file

One JSON object per line, with three fields and no others:

```json
{"request": {"model": "demo", "messages": [{"role": "user", "content": "What is 17 * 23?"}]},
 "stable": {"choices": [{"message": {"role": "assistant", "content": "391"}, "finish_reason": "stop"}]},
 "candidate": {"choices": [{"message": {"role": "assistant", "content": "401"}, "finish_reason": "stop"}]}}
```

- `request` is a chat completions request as the client sent it, with its tools and `response_format` if it had them.
- `stable` and `candidate` are chat completion response bodies, not streams, each with exactly one choice and a `finish_reason`. A `usage` object is kept if present.

[`examples/import`](../examples/import) has a three-line file and its run spec.

## The run spec

```yaml
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: mirror-week-52}
spec:
  mode: import
  imported: {stableRevision: my-model-q8}       # what produced the stable answers
  candidate: {model: my-model, revision: my-model-q4}
  judge: {endpoint: judge, model: my-judge}
  limits: {deadline: 2h, maxMembers: 1000, requestsPerMinute: 600, maxSpendMicroUSD: 500000}
  prices: {revision: 2026-12, judge: {inputUSDPerMTok: 0.15, outputUSDPerMTok: 0.6}}
```

An import spec has no `candidate.endpoint`, no `treatment`, no `limits.maxOutputTokens` and no stable or candidate price, because each of those describes a call that is not made. `shadowlane validate` rejects them. Both revisions are whatever the operator declares.

## What happens

```bash
shadowlane import -f run.yaml --pairs pairs.jsonl
shadowlane status --wait 1h mirror-week-52
shadowlane report --run mirror-week-52 --json report.json --html report.html
```

1. **Every line is sanitized as a capture would be.** The same masking covers the request and both answers, so a masked value reads the same in all three. A pair that masking changed goes to the diagnostic cohort and stays out of the regression rate, as a masked capture does. A line that holds a credential is skipped whole.
2. **Skipped lines are named.** Each is printed with its line number and reason, and the count by reason is frozen into the run and repeated in the report.
3. **The judge's worst case must fit the budget** before anything is stored.
4. **The run is created in one transaction** with its traces, members and candidate answers. It starts closed.
5. **A worker scores it** like any other run: contract checks first, then the judge in both orders for pairs that differ.

A case's ordinal in the report is its line number in the file.

Importing the same file under the same spec again changes nothing and says so. A different file under the same run name is refused.

| Reason a line is skipped | Meaning |
|---|---|
| `malformed_line` | Not a JSON object, a field is missing, or there is a field other than the three |
| `malformed_request` | `request` is not a chat completions request |
| `ineligible_request` | A request shadowlane does not compare, such as one asking for several choices |
| `unreadable_stable`, `unreadable_candidate` | Not a response body with one choice and a `finish_reason` |
| `secret` | A credential pattern in the request or in either answer |

The same file under the same run name is judged in the same sequence every time, when the database holds no other pending work, one worker goroutine does the scoring (`worker.concurrency: 1`, the default, in one replica) and no judge call is retried. A pair's trace ID is derived from the run name, the line number and the bytes of the line. The worker takes members in trace ID order, and the seed and the trace ID decide which of a pair's two prompts the judge gets first.

- More worker goroutines keep each pair's own two prompts in the same sequence and change how the pairs interleave. A retried call puts its pair later in the order.
- Another run name gives other trace IDs and so another sequence.
- An edit to one line changes that line's ID only. Adding or removing a line, a blank one included, moves every line below it and changes their IDs. So does a change of line endings.
- To score the same answers under another judge or seed, [rescore](rescore.md) the sealed import. A rescore keeps its source's trace IDs.

Because the ID follows from the name and the line, two imports are refused:

- A line that `shadowlane purge --trace` removed from an earlier import, at the same line number and with the same bytes, is refused under that run name. The error names the lines. Without this the pair would be stored again and then lose its request at the next cleanup. It is not a filter on content: the same text on another line or under another run name is imported.
- If the run row of an earlier import under the same name was deleted by hand while its traces are still stored, its pairs would get the same trace IDs.

## What an imported run cannot say

The report has the same schema, with `identity.mode` set to `import` and the file's digest, line count and skips under `identity.imported`. It warns about what it does not know:

- **How the requests were chosen.** There is no capture funnel. shadowlane did not see the traffic, so it cannot say what is missing from the file.
- **Latency.** Pairs carry no timings, and the latency section is empty.
- **Cost of the two arms.** Only judge calls are priced.
- **What the revisions really were.** They are declared, as in every run.

Imported traces are stored under the route `import/<run name>`. No shadow run admits them and no replay plan selects them. Their text expires with `capture.retention.payloads` like any other payload, and `shadowlane purge` treats them the same.

`import` creates a run, so it needs the connection of the user that owns the schema ([database roles](database-roles.md)).

## The same file twice, with a real judge

The 30 Q4_K_M pairs of the [LiteLLM Lens run](comparison.md#litellm-lens) were imported three times and judged by Phi-4-mini on llama.cpp at temperature 0, with one worker goroutine and the judge server restarted before each run. The first two imports used [the same spec](results/lens/import-q4.yaml) in two empty databases. The third used [another run name](results/import-twice/import-q4-other-name.yaml).

| Compared with the first import | Same spec, second database | Other run name |
|---|---|---|
| Trace IDs that are equal | 30 of 30 | 0 of 30 |
| Judged pairs at the same position in the run | 18 of 18 | 0 of 18 |
| Pairs whose two prompts were sent in the other sequence | 0 of 18 | 8 of 18 |
| Replies that differ, pair sent in the same sequence | 0 of 36 | 0 of 20 |
| Replies that differ, pair sent in the other sequence | none sent | 2 of 16 |
| Pairs whose outcome differs | 0 of 30 | 1 of 30 |
| Regressions in that run's report | 2 of 19 | 1 of 18 |

The two imports under the same spec match to the reply, and their reports show the same numbers. Under the other name one pair moved from a regression to unresolved. It is the pair that moved [before](rescore.md#a-run-with-a-real-judge).

In the third run every judged pair came at another position, and no reply to a pair sent in the same sequence changed. What changed replies here was the sequence of a pair's own two prompts, not the order of the pairs. That is one run of 18 judged pairs with one judge.

[`compare.py`](results/import-twice/compare.py) produces these counts from [`verdicts.jsonl`](results/import-twice/verdicts.jsonl), and its output is in [`summary.txt`](results/import-twice/summary.txt). The [three reports](results/import-twice) are next to it.

## How it was checked

- An end-to-end test imports eleven lines against PostgreSQL: six are scored (ties, a judged regression, a judged improvement, a schema violation, a masked pair in the diagnostic cohort) and four are skipped for three different reasons. It checks that no candidate or stable endpoint is called, that a second import of the file is a no-op, that an import over its budget stores nothing, and that a replay plan over the same window does not pick the traces up.
- A second test imports a file of 16 pairs that the judge decides into two empty databases, scores each with one worker goroutine, and checks that the scripted judge receives the same 32 requests in the same order both times. A third imports the file under two run names into one database, deletes the first run's row, and checks that importing under that name again is refused and creates no run. A fourth purges one line of an import, deletes the traces and the run as retention would, and checks that importing the file again under that name is refused and names the line.
- The command was run by hand against a scripted judge: import, a second import, a different file under the same name, a file with a bad line, then `status` and the three report formats.

- With a real judge: the 60 answer pairs that the [LiteLLM Lens run](comparison.md#litellm-lens) scored were imported as two runs, one of them the noise floor of the other, and judged by Phi-4-mini on llama.cpp. 38 judge calls, none failed, both runs sealed in under 10 minutes ([specs and pairs](results/lens), [reports](results/lens/import)).
- With a real judge, twice: [the same file under the same spec](#the-same-file-twice-with-a-real-judge) in two empty databases, 36 judge calls each, matched in trace IDs, in the order of the calls and in every reply.

Not checked: a large file. The file is read into memory and written in one transaction.
