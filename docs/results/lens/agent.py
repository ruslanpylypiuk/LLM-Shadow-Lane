"""Stands in for an application: asks the baseline model through the gateway and
exports one OpenTelemetry trace per request to Lens, with the request on the
final model span in the lens.replay.request attribute so Lens can replay it.

usage: agent.py <requests.jsonl> <answers-out.jsonl>
env: GATEWAY_URL, GATEWAY_KEY, LENS_URL, LENS_TRACING_KEY, BASELINE
"""
import json, os, secrets, sys, time, urllib.request

GATEWAY, GATEWAY_KEY = os.environ["GATEWAY_URL"].rstrip("/"), os.environ["GATEWAY_KEY"]
LENS, LENS_KEY = os.environ["LENS_URL"].rstrip("/"), os.environ["LENS_TRACING_KEY"]
BASELINE = os.environ["BASELINE"]


def post(url, key, body):
    req = urllib.request.Request(url, json.dumps(body).encode(), {"Authorization": f"Bearer {key}", "Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=600) as resp:
        return json.loads(resp.read() or b"{}")


def attrs(values):
    return [{"key": k, "value": {"stringValue": v}} for k, v in values.items()]


rows = [json.loads(line) for line in open(sys.argv[1])]
plain = [(i, r) for i, r in enumerate(rows) if "tools" not in r and "response_format" not in r][:30]
tools = [(i, r) for i, r in enumerate(rows) if "tools" in r][:10]

with open(sys.argv[2], "w") as out:
    for i, row in sorted(plain + tools):
        agent = "sl-tools" if "tools" in row else "sl-text"
        request = {k: v for k, v in row.items() if k != "stream"}
        request["model"] = BASELINE
        request["temperature"] = 0
        started = time.time_ns()
        answer = post(GATEWAY + "/chat/completions", GATEWAY_KEY, request)
        ended = time.time_ns()
        choice = answer["choices"][0]
        message = {"role": "assistant", "content": choice["message"].get("content") or ""}
        if choice["message"].get("tool_calls"):
            message["tool_calls"] = choice["message"]["tool_calls"]
        trace_id, root_id = secrets.token_hex(16), secrets.token_hex(8)
        common = {"traceId": trace_id, "startTimeUnixNano": str(started), "endTimeUnixNano": str(ended), "status": {"code": 1}}
        post(LENS + "/v1/traces", LENS_KEY, {"resourceSpans": [{
            "resource": {"attributes": attrs({"service.name": agent, "agent.name": agent})},
            "scopeSpans": [{"spans": [
                {**common, "spanId": root_id, "name": agent,
                 "attributes": attrs({"gen_ai.operation.name": "invoke_agent", "gen_ai.agent.name": agent})},
                {**common, "spanId": secrets.token_hex(8), "parentSpanId": root_id, "name": "Final answer",
                 "attributes": attrs({
                     "gen_ai.operation.name": "chat",
                     "gen_ai.request.model": BASELINE,
                     "gen_ai.response.id": answer.get("id", ""),
                     "gen_ai.input.messages": json.dumps(request["messages"]),
                     "gen_ai.output.messages": json.dumps([message]),
                     "lens.replay.request": json.dumps(request),
                 })},
            ]}],
        }]})
        out.write(json.dumps({"request": f"req-{i:03d}", "agent": agent, "traceId": trace_id,
                              "finishReason": choice.get("finish_reason"), "message": message,
                              "durationMs": (ended - started) // 1_000_000}) + "\n")
        out.flush()
        print(f"req-{i:03d} {agent} {choice.get('finish_reason')} {(ended - started) // 1_000_000} ms", flush=True)
