"""Summarizes an EvalShift run: judge verdicts by position and on identical answers."""
import json, sys, collections
d = sys.argv[1]
raw = [json.loads(l) for l in open(d + "/raw.jsonl")]
scores = [json.loads(l) for l in open(d + "/scores.jsonl")]
by = {}
for r in raw:
    by.setdefault(r["example_id"], {})[r["role"]] = r
judge = [s for s in scores if s["kind"] == "llm_judge"]
ident = {e for e, v in by.items() if v["source"]["text"] == v["target"]["text"]}
out = collections.Counter()
for s in judge:
    same = s["example_id"] in ident
    res = "tie" if s["delta"] == 0 else ("target wins" if s["delta"] > 0 else "source wins")
    out[("identical answers" if same else "different answers", res)] += 1
print("judged pairs:", len(judge), "| pairs with identical text:", len(ident & {s["example_id"] for s in judge}))
for k, v in sorted(out.items()):
    print(" ", k, v)
print("verdict letter:", collections.Counter(s["metadata"].get("verdict") for s in judge))
print("target shown as A:", collections.Counter(s["metadata"].get("target_was_a") for s in judge))
print("judge errors:", sum(1 for s in judge if s["error"]))
for kind in ("tool_selection.divergence", "tool_arguments"):
    rows = [s for s in scores if s["kind"] == kind]
    print(kind, collections.Counter(round(s["delta"], 2) for s in rows))
tools = [e for e, v in by.items() if v["source"].get("trace") or v["target"].get("trace")]
print("examples where a side called a tool:", len(tools))
