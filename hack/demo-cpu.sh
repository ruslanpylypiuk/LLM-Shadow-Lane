#!/usr/bin/env bash
# Real models on CPU: one model at two quantizations behind llama.cpp, and a
# different model as the judge. No GPU and no API key. The first run downloads
# about 5.5 GB of weights; later runs reuse them.
#
#   CASES             requests to send (default 100)
#   SKIP_CALIBRATION  1 skips the hour-long judge calibration
#   SHADOWLANE_MODELS where the weights are kept (default ~/.cache/shadowlane/models)
#   MODEL_THREADS     threads for each of the two model servers (default 2)
#   JUDGE_THREADS     threads for the judge server (default: all cores)
set -euo pipefail
cd "$(dirname "$0")/.."
BIN="$PWD/bin/shadowlane"
MODELS="${SHADOWLANE_MODELS:-$HOME/.cache/shadowlane/models}"
LLAMA_IMAGE="${LLAMA_IMAGE:-ghcr.io/ggml-org/llama.cpp:server@sha256:f4f011fbe563d864a1cac994d9f12962c58ce6b2cc62eaf75da758a85e2fb6b2}"
CASES="${CASES:-100}"
OUT="${OUT:-artifacts/cpu}"
LOGS="$OUT/logs"
RUNS="$PWD/examples/cpu"
export SHADOWLANE_CONFIG="$RUNS/config.yaml"
export SHADOWLANE_DATABASE_URL="postgres://postgres@127.0.0.1:55434/shadowlane"

STABLE=qwen2.5-1.5b-instruct-q8_0.gguf
CANDIDATE=qwen2.5-1.5b-instruct-q4_k_m.gguf
JUDGE=Phi-4-mini-instruct-Q4_K_M.gguf
QWEN=Qwen/Qwen2.5-1.5B-Instruct-GGUF/resolve/91cad51170dc346986eccefdc2dd33a9da36ead9
PHI=unsloth/Phi-4-mini-instruct-GGUF/resolve/78eb92a46fc37e6b524df991ed9aca9bc6aa7b80

step() { printf '\n== %s\n' "$*"; }
containers=(shadowlane-cpu-stable shadowlane-cpu-candidate shadowlane-cpu-judge shadowlane-cpu-pg)
pids=()
cleanup() {
  for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
  for c in shadowlane-cpu-stable shadowlane-cpu-candidate shadowlane-cpu-judge; do
    docker logs "$c" > "$LOGS/${c#shadowlane-cpu-}-llama.log" 2>&1 || true
  done
  docker rm -f "${containers[@]}" >/dev/null 2>&1 || true
}

# Each file is pinned to a repository commit and checked against its SHA-256.
fetch() { # <repo>/resolve/<commit> <file> <sha256>
  local dst="$MODELS/$2"
  if [ ! -f "$dst" ]; then
    echo "downloading $2"
    curl -fL --retry 3 -C - --progress-bar -o "$dst.part" "https://huggingface.co/$1/$2"
    mv "$dst.part" "$dst"
  fi
  echo "$3  $dst" | sha256sum --check --quiet || { echo "$dst does not match its pinned digest; delete it and run again"; exit 1; }
}

llama() { # <name> <port> <file> <threads> <slots> <context per slot>
  docker run -d --name "shadowlane-cpu-$1" -v "$MODELS:/models:ro" -p "127.0.0.1:$2:8080" "$LLAMA_IMAGE" \
    -m "/models/$3" --host 0.0.0.0 --port 8080 --threads "$4" --parallel "$5" --ctx-size "$(( $5 * $6 ))" --jinja >/dev/null
}

ready() { # <name> <port>
  for _ in $(seq 300); do
    curl -fsS -o /dev/null "http://127.0.0.1:$2/health" 2>/dev/null && return 0
    sleep 2
  done
  echo "$1 did not become ready"; docker logs --tail 20 "shadowlane-cpu-$1"; exit 1
}

mkdir -p "$MODELS" "$LOGS"
step "model weights in $MODELS"
fetch "$QWEN" "$STABLE"    d7efb072e7724d25048a4fda0a3e10b04bdef5d06b1403a1c93bd9f1240a63c8
fetch "$QWEN" "$CANDIDATE" 6a1a2eb6d15622bf3c96857206351ba97e1af16c30d7a74ee38970e434e9407e
fetch "$PHI"  "$JUDGE"     88c00229914083cd112853aab84ed51b87bdf6b9ce42f532d8c85c7c63b1730a
(cd "$MODELS" && ls -l "$STABLE" "$CANDIDATE" "$JUDGE" | awk '{printf "%6.2f GB  %s\n", $5/1e9, $9}')

trap cleanup EXIT
docker rm -f "${containers[@]}" >/dev/null 2>&1 || true
step "start llama.cpp: stable (Q8_0), candidate (Q4_K_M), judge (Phi-4-mini)"
MT="${MODEL_THREADS:-2}"
# The stable server gets two slots: one for the client, one for the A/A arm,
# so the second ask never queues in front of a user.
llama stable    18181 "$STABLE"    "$MT" 2 4096
llama candidate 18182 "$CANDIDATE" "$MT" 1 4096
llama judge     18183 "$JUDGE"     "${JUDGE_THREADS:-$(nproc)}" 1 8192
# Loopback only and deleted on exit, so it runs without a password.
docker run -d --name shadowlane-cpu-pg -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB=shadowlane -p 127.0.0.1:55434:5432 postgres:17-alpine >/dev/null
ready stable 18181; ready candidate 18182; ready judge 18183
"$BIN" migrate --wait 60s
"$BIN" proxy  > "$LOGS/proxy.log"  2>&1 & pids+=($!)
"$BIN" worker > "$LOGS/worker.log" 2>&1 & pids+=($!)
sleep 1

if [ "${SKIP_CALIBRATION:-0}" = 1 ]; then
  step "judge calibration skipped: the report will say the judge is unmeasured"
else
  step "judge calibration: 30 draft-labelled pairs and 120 seeded pairs, each asked in both orders (about an hour on 4 vCPUs)"
  "$BIN" calibrate -f "$RUNS/shadow.yaml" --json "$OUT/calibration.json"
fi

step "open the A/A run and the candidate run, then send $CASES requests through the proxy"
"$BIN" open -f "$RUNS/aa.yaml"
"$BIN" open -f "$RUNS/shadow.yaml"
"$BIN" loadgen --target http://127.0.0.1:18080 --requests "$RUNS/requests.jsonl" --cases "$CASES" --concurrency 1 --timeout 10m
sleep 12 # one proxy counter snapshot interval
"$BIN" close cpu-aa
"$BIN" close cpu-shadow
"$BIN" status --wait 6h cpu-aa
"$BIN" status --wait 6h cpu-shadow

step "noise floor: the stable model against itself"
"$BIN" report --run cpu-aa
"$BIN" report --run cpu-aa --json - --quiet > "$OUT/aa-report.json"

step "report: Q4_K_M against Q8_0"
"$BIN" report --run cpu-shadow --json - --quiet > "$OUT/report.json"
"$BIN" report --run cpu-shadow --html - --quiet > "$OUT/report.html"
"$BIN" report --run cpu-shadow --html - --embed-payloads --quiet > "$OUT/report-private.html"
set +e
"$BIN" report --run cpu-shadow --exit-code
echo "advisory exit code: $? (0 pass, 1 fail, 2 inconclusive)"
set -e

step "artifacts"
(cd "$OUT" && sha256sum $(ls calibration.json 2>/dev/null) aa-report.json report.json report.html > SHA256SUMS && ls -1)
