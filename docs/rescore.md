# Re-scoring a run

`shadowlane rescore` scores the stored answers of a sealed run again, as a new run, with another judge, rubric or seed. Neither model is called. The worker only checks and judges.

It is for the case this project measured first: the [CPU demo](results/cpu) found that its judge, Phi-4-mini, is too weak to separate the two quantizations it compared. Generating the answers again would cost the same inference twice and would not give the same answers. A rescore keeps the answers and changes only who judges them.

## The run spec

```yaml
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: cpu-shadow-rescored}
spec:
  mode: rescore
  rescored: {run: cpu-shadow}                 # the sealed run whose answers to score again
  judge: {endpoint: judge, model: qwen2.5-7b-instruct-q4_k_m, maxOutputTokens: 64, structuredOutput: true}
  limits: {deadline: 6h, maxMembers: 1000, requestsPerMinute: 600}
  prices: {revision: self-hosted}
  seed: 42
```

A rescore spec says what to score with: `judge`, `limits`, `prices.revision` and `prices.judge`, `seed`, `noiseFloorRun` and `advisoryPolicy`. What was scored comes from the source run. So a rescore spec has no `candidate`, no `traffic`, no `source`, no `imported`, no `limits.maxOutputTokens` and no stable or candidate price, and `shadowlane validate` rejects them.

[`examples/rescore`](../examples/rescore) has the spec for the CPU demo's shadow run, with an advisory policy measured against the noise floor.

## What happens

```bash
shadowlane rescore -f rescore.yaml
shadowlane status --wait 6h cpu-shadow-rescored
shadowlane report --run cpu-shadow-rescored --json report.json --html report.html
```

1. **The source must be sealed.** A run that is open, closed or cancelled is refused with its status, and so is a name that matches no run.
2. **What was scored is copied into the frozen spec.** The candidate, the traffic, the source window, the imported block and the stable and candidate prices come from the source's frozen spec. `spec.rescored` gains the source's run ID, mode and spec digest. The route and both revisions come from the source run. The frozen spec then stands on its own, so the report still says what was compared after retention deletes the source run.
3. **The judge's worst case must fit the budget.** It is priced on the members whose request and both answers can still be read, with the formula an import uses.
4. **The run is created in one transaction.** It holds a copy of every member of the source, with the same ordinal and cohort, and a copy of every answer with its timings, token counts, status and error. No trace is written: the members point at the source's traces. It starts closed.
5. **A worker scores it** like any other run: contract checks first, then the judge in both orders for pairs that differ. A member whose answer failed ends `candidate_failure` with the source's reason. A member with no stored answer ends `not_run` with reason `no_stored_answer`. The frozen spec names the source's candidate endpoint, and the worker never calls it.

The command prints what it found. This is a rescore of the [import example](../examples/import) against a scripted judge:

```
members           3, copied from run import-example
scorable          3
expected calls    0 candidate, at most 6 judge
worst-case spend  0 micro-USD of 0 allowed
payloads expire   from 2027-01-07T10:15:23Z
run rescore-example is closed and waits for a worker: shadowlane status --wait 1h rescore-example
```

When some members cannot be scored, the `scorable` line says how many will end not run. When the first payload expires before the run's deadline, the command says so on the next line.

Running the same spec again prints one line and changes nothing. A different spec under the same run name is refused.

Rescore the A/A run too, with the same judge, and name it in `noiseFloorRun`. A noise floor measured with the old judge says nothing about the new one.

## What the report says

The report has the same schema, with `identity.mode` set to `rescore` and the source's name, run ID, mode and spec digest under `identity.rescored`. The HTML report shows the source and its digest under the title and again in the funnel section.

- **Every rescore report warns** `This run scored the answers of run "<name>" again and called neither model.`
- **The source's caveats stay.** They follow the frozen spec, not the run mode. A rescored import keeps the import warnings and has no latency. A rescored replay keeps the note that stable timings are historical.
- **Latency, tokens and the cost of the two arms are the source's.** The answers keep their timings and usage, so these numbers match the source's report.
- **There is no capture funnel of its own.** For a captured or replayed source the report says so and points at the source's report, and it does not warn about missing proxy snapshots. For an import it says there was no funnel.
- **Judge spend is this run's own.** The candidate spend is zero.

## Limits

- **Payload retention bounds how late a run can be scored again.** The request and both answers are read from the payload, which expires with `capture.retention.payloads`, seven days after capture by default. A member whose payload expired before a worker reaches it ends `not_run` with reason `payload_expired`. The command prints the earliest expiry.
- **Members without a stored answer are not run.** They end `not_run` with reason `no_stored_answer` and stay in the denominator, as in the source.
- **The source run must be sealed.**
- **The members go with the source's traces.** Trace metadata is deleted after `capture.retention.aggregates` ([retention](retention.md)), and with it the members of every run that points at it, the rescore's included.

`rescore` creates a run, so it needs the connection of the user that owns the schema ([database roles](database-roles.md)).

## How it was checked

- An end-to-end test against PostgreSQL rescores a sealed import with a judge that abstains on every comparison. The two members the first judge decided end unresolved, the two decided by the contract checks keep their outcomes, and the source's outcomes do not change. The worst case equals the import's, a second rescore under the same spec is a no-op, and a different judge under the same name, a source that is not sealed, a missing source, a budget too small and a source larger than `maxMembers` are refused. No model endpoint is called, and the report validates against the schema.
- A second test rescores a sealed replay whose candidate is a fixture server with a failing case. One answer row is removed first. That member ends `no_stored_answer`, the failed one ends `candidate_failure`, and the candidate server gets no request. The report's latency equals the source's, notes and intervals included, and its funnel is unavailable although the source's came from proxy snapshots.
- The command was run by hand against scripted judges: a rescore before the source was sealed, the rescore, the same spec again, another judge under the same name, then `status` and the three report formats. A second rescore, after one answer was removed and with a deadline past the payload expiry, printed both extra lines.

Not checked: a stronger real judge on the CPU demo's runs, a rescore of a shadow run, and a large run. The members and answers are copied in one transaction.
