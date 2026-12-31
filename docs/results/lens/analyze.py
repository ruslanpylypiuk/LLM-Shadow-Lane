"""Summarises a Lens comparison saved from GET /lens/admin/optimizations/{id}.

The "qualifies" rule is copied from Lens's UI code at version 0.15.0
(src/ui/lib/src/components/lens/optimizations/results.ts): the mean paired score
difference minus 1.96 standard errors must be within the tolerance, there must be
at least 30 paired scores, no result of the candidate or the baseline may carry an
error, and the candidate's cost must be known.

usage: analyze.py <comparison.json>
"""
import collections, json, math, sys

run = json.load(open(sys.argv[1]))
config, results = run["config"], run["results"]
baseline_id = config["baseline"]
by_model = collections.defaultdict(dict)
for r in results:
    by_model[r["model"]][r["sourceId"]] = r


def mean(values):
    return sum(values) / len(values) if values else float("nan")


def uncertainty(values):
    if len(values) < 30:
        return float("inf")
    m = mean(values)
    return 1.96 * math.sqrt(sum((v - m) ** 2 for v in values) / (len(values) - 1) / len(values))


base = by_model[baseline_id]
print(f"agent {config['agent']}  mode {config['mode']}  status {run['status']}  tolerance {config['tolerance']}")
for model in [baseline_id, *config["models"]]:
    rows = by_model[model]
    scores = [r["score"] for r in rows.values() if r["score"] is not None]
    errors = collections.Counter(r["error"] or r["scoreError"] for r in rows.values() if r["error"] or r["scoreError"])
    costs = [r["costUsd"] for r in rows.values()]
    durations = [r["durationMs"] for r in rows.values() if r["durationMs"] is not None]
    print(f"\n{model}: {len(rows)} results, {len(scores)} scored, mean score {mean(scores):.2f}")
    print("  scores:", dict(sorted(collections.Counter(scores).items())))
    print("  cost known for", sum(c is not None for c in costs), "of", len(costs), " mean duration ms", round(mean(durations)) if durations else None)
    for message, count in errors.items():
        print(f"  {count} x {message}")
    if model == baseline_id:
        continue
    pairs = [(base[s], r) for s, r in rows.items() if s in base]
    diffs = [r["score"] - b["score"] for b, r in pairs if r["score"] is not None and b["score"] is not None]
    same_text = [(b, r) for b, r in pairs if not r["error"] and r["output"] is not None and r["output"] == b["output"]]
    same_scored = [(b, r) for b, r in same_text if r["score"] is not None and b["score"] is not None]
    lower = mean(diffs) - uncertainty(diffs)
    any_error = any(r["error"] or r["scoreError"] for r in [*rows.values(), *base.values()])
    cost_known = bool(rows) and all(r["costUsd"] is not None for r in rows.values())
    print(f"  answers identical to the baseline's: {len(same_text)} of {len(pairs)}")
    print(f"  identical answers that got a different score: {sum(b['score'] != r['score'] for b, r in same_scored)} of {len(same_scored)}")
    print(f"  paired scores: {len(diffs)}  better {sum(d > 0 for d in diffs)}  same {sum(d == 0 for d in diffs)}  worse {sum(d < 0 for d in diffs)}")
    print(f"  mean difference {mean(diffs):+.2f}  lower bound {lower:+.2f}")
    print(f"  qualifies by the UI rule: {not any_error and cost_known and lower >= -config['tolerance']}"
          f"  (errors: {any_error}, cost known: {cost_known}, at least 30 paired scores: {len(diffs) >= 30})")
