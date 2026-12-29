#!/usr/bin/env bash
# The demo scenario, independent of where shadowlane runs.
#
#   SL       command that runs the shadowlane CLI with database and config set
#   LOADGEN  command that runs `shadowlane loadgen` against the proxy
#   STATS    command that prints a fixture server's /stats given its name
#   OUT      directory for artifacts
set -euo pipefail
: "${SL:?}" "${LOADGEN:?}" "${STATS:?}" "${OUT:=artifacts}"
RUNS="$(cd "$(dirname "$0")/../examples/runs" && pwd)"
CASES="${CASES:-200}"
mkdir -p "$OUT"
step() { printf '\n== %s\n' "$*"; }
num() { sed -n "s/.*\"$1\":\([0-9]*\).*/\1/p"; }

step "judge calibration (scripted judge: plumbing only)"
$SL calibrate -f - < "$RUNS/shadow.yaml"

step "open an A/A run and the candidate run, then send $CASES requests through the proxy"
$SL open -f - < "$RUNS/aa.yaml"
$SL open -f - < "$RUNS/shadow.yaml"
FROM="$(date -u -d '-1 minute' +%Y-%m-%dT%H:%M:%SZ)"
$LOADGEN --cases "$CASES"
sleep 12 # one proxy counter snapshot interval
$SL close demo-aa
$SL close demo-shadow
TO="$(date -u -d '+1 minute' +%Y-%m-%dT%H:%M:%SZ)"
$SL status --wait 5m demo-aa
$SL status --wait 5m demo-shadow

step "report: faulty candidate, shadow mode"
set +e
$SL report --run demo-shadow --json - --quiet > "$OUT/report.json"
$SL report --run demo-shadow --html - --quiet > "$OUT/report.html"
$SL report --run demo-shadow --html - --embed-payloads --quiet > "$OUT/report-private.html"
$SL report --run demo-shadow --exit-code
echo "advisory exit code: $? (0 pass, 1 fail, 2 inconclusive)"
set -e

step "tool-call tripwire"
STABLE_CALLS="$($STATS stable | num chat_requests)"
echo "tripwire hits: $($STATS tripwire | num tripwire_hits) (a candidate proposed a destructive call against it)"

step "replay the same traces against the fixed candidate"
spec() { sed -e "s/FROM/$FROM/" -e "s/TO/$TO/" -e "s/MAXSPEND/$1/" -e "s/demo-replay/$2/" "$RUNS/replay.yaml"; }
spec 2000000 demo-replay | $SL replay -f - --dry-run --manifest - > "$OUT/manifest.json" 2> "$OUT/plan.txt" || { cat "$OUT/plan.txt"; exit 1; }
cat "$OUT/plan.txt"
PLAN="$(sed -n 's/^plan  *//p' "$OUT/plan.txt")"
spec 2000000 demo-replay | $SL replay -f - --plan "$PLAN"
$SL status --wait 5m demo-replay
$SL report --run demo-replay --json - --quiet > "$OUT/replay-report.json"
$SL report --run demo-replay --html - --quiet > "$OUT/replay-report.html"
$SL report --run demo-replay
echo "stable calls made by replay: $(( $($STATS stable | num chat_requests) - STABLE_CALLS ))"

step "budget: the same replay with a spend limit that cannot cover its worst case"
spec 10 demo-replay-broke | $SL replay -f - --dry-run && { echo "expected a rejection"; exit 1; } || true

step "artifacts"
(cd "$OUT" && rm -f plan.txt && sha256sum report.json report.html manifest.json replay-report.json > SHA256SUMS && ls -1)
