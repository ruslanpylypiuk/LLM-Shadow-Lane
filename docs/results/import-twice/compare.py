"""Compares three scorings of one file of pairs in verdicts.jsonl.

"first" and "second" are the same file under the same run spec, imported into
two empty databases. "other-name" is the same file under another run name.

A judged pair gets two prompts: one shows the stable answer as A, the other
shows it as B. The script matches replies by prompt, not by the order they
were sent in. firstCall is the position of a pair's first judge call in its run.

    python3 compare.py verdicts.jsonl
"""
import json
import sys
from collections import defaultdict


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

base = runs["first"]
for name in ("second", "other-name"):
    other = runs[name]
    ids = sum(base[n]["traceId"] == other[n]["traceId"] for n in base)
    judged = [n for n in base if base[n]["source"] == "judge"]
    order = sum(base[n]["firstCall"] == other[n]["firstCall"] for n in judged)
    same = swapped = same_diff = swapped_diff = 0
    for n in judged:
        a, b = base[n]["judge"], other[n]["judge"]
        diff = sum(x != y for x, y in zip(replies(a), replies(b)))
        if a["stableFirst"] == b["stableFirst"]:
            same, same_diff = same + 2, same_diff + diff
        else:
            swapped, swapped_diff = swapped + 2, swapped_diff + diff
    moved = [n for n in base if (base[n]["outcome"], base[n]["reason"]) != (other[n]["outcome"], other[n]["reason"])]
    print(f"first vs {name}")
    print(f"  trace IDs equal                      {ids} of {len(base)}")
    print(f"  judged pairs at the same position    {order} of {len(judged)}")
    print(f"  replies that differ, same sequence   {same_diff} of {same}")
    print(f"  replies that differ, other sequence  {swapped_diff} of {swapped}")
    print(f"  pairs whose outcome differs          {len(moved)} of {len(base)} {moved if moved else ''}".rstrip())
