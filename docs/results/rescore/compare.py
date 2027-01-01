"""Compares each rescored run in verdicts.jsonl with the run it scored again.

A judged pair gets two prompts: one shows the stable answer as A, the other
shows it as B. The seed and the trace ID decide which is sent first. The
script matches replies by prompt, not by the order they were sent in.

    python3 compare.py verdicts.jsonl
"""
import json
import sys
from collections import defaultdict

SOURCES = {
    "lens-aa-retest": "lens-aa",
    "lens-q4-retest": "lens-q4",
    "lens-q4-retest2": "lens-q4",
    "lens-q4-seed43": "lens-q4",
}


def replies(judge):
    """The reply to the stable-as-A prompt, then to the stable-as-B prompt."""
    first, second = judge["first"], judge["second"]
    if not judge["stableFirst"]:
        first, second = second, first
    return [(r.get("winner"), tuple(r.get("reasons") or [])) for r in (first, second)]


runs = defaultdict(dict)
for line in open(sys.argv[1]):
    row = json.loads(line)
    runs[row["run"]][row["line"]] = row

for name, source in SOURCES.items():
    kept = {True: [0, 0], False: [0, 0]}
    outcomes = []
    for n, new in sorted(runs[name].items()):
        old = runs[source][n]
        if (old["outcome"], old["reason"]) != (new["outcome"], new["reason"]):
            outcomes.append(f"line {n}: {old['outcome']} {old['reason']} -> {new['outcome']} {new['reason']}".replace("  ", " "))
        if not old["judge"] or not new["judge"]:
            continue
        same = old["judge"]["stableFirst"] == new["judge"]["stableFirst"]
        for a, b in zip(replies(old["judge"]), replies(new["judge"])):
            kept[same][0] += a != b
            kept[same][1] += 1
    print(f"{name} against {source}: {len(runs[name])} pairs, {len(outcomes)} with another outcome")
    print(f"  prompts sent in the same sequence:    {kept[True][0]} of {kept[True][1]} replies differ")
    print(f"  prompts sent in the swapped sequence: {kept[False][0]} of {kept[False][1]} replies differ")
    for o in outcomes:
        print("  " + o)
