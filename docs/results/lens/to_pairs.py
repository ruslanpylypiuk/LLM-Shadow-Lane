"""Turns a saved Lens comparison into a pairs file for `shadowlane import`.

Each line pairs the baseline's recorded answer with one candidate's replayed
answer, under the request the application sent.

usage: to_pairs.py <requests.jsonl> <baseline-answers.jsonl> <comparison.json> <candidate model>
"""
import json, sys

requests = [json.loads(line) for line in open(sys.argv[1])]
request_of = {a["traceId"]: int(a["request"].removeprefix("req-")) for a in map(json.loads, open(sys.argv[2]))}
run = json.load(open(sys.argv[3]))
baseline = {r["sourceId"]: r for r in run["results"] if r["model"] == run["config"]["baseline"]}


def body(text):
    return {"choices": [{"message": {"role": "assistant", "content": text}, "finish_reason": "stop"}]}


for r in sorted((r for r in run["results"] if r["model"] == sys.argv[4]), key=lambda r: request_of[r["sourceId"]]):
    if r["error"] or r["output"] is None:
        continue
    request = {k: v for k, v in requests[request_of[r["sourceId"]]].items() if k != "stream"}
    request["temperature"] = 0
    print(json.dumps({"request": request, "stable": body(baseline[r["sourceId"]]["output"]), "candidate": body(r["output"])}))
