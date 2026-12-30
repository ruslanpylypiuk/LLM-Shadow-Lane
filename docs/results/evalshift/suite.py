"""Builds an EvalShift suite from the first requests of shadowlane's CPU demo."""
import json, sys
src, dst = sys.argv[1], sys.argv[2]
rows = [json.loads(l) for l in open(src)]
plain = [(i, r) for i, r in enumerate(rows) if "tools" not in r and "response_format" not in r][:30]
tools = [(i, r) for i, r in enumerate(rows) if "tools" in r][:10]
with open(dst, "w") as out:
    for i, r in sorted(plain + tools):
        system = [m for m in r["messages"] if m["role"] == "system"]
        user = [m for m in r["messages"] if m["role"] == "user"]
        assert len(user) == 1 and len(system) <= 1
        row = {"id": f"req-{i:03d}", "inputs": {"input": user[0]["content"]},
               "tags": ["tools" if "tools" in r else "text"], "tools": [{"name": t["function"]["name"], "description": t["function"].get("description", ""),
                         "input_schema": t["function"]["parameters"]} for t in r.get("tools", [])]}
        if system:
            row["history"] = [{"role": "system", "content": system[0]["content"]}]
        out.write(json.dumps(row) + "\n")
print(len(plain), "text cases,", len(tools), "tool cases")
