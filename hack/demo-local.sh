#!/usr/bin/env bash
# Runs the demo as local processes with PostgreSQL in Docker. No cluster.
set -euo pipefail
cd "$(dirname "$0")/.."
BIN="$PWD/bin/shadowlane"
PG=shadowlane-demo-pg
export SHADOWLANE_CONFIG="$PWD/examples/local/config.yaml"
export SHADOWLANE_DATABASE_URL="postgres://postgres@127.0.0.1:55433/shadowlane"
LOGS="${OUT:-artifacts/local}/logs"
mkdir -p "$LOGS"
pids=()
cleanup() {
  for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
  docker rm -f "$PG" >/dev/null 2>&1 || true
}
trap cleanup EXIT

docker rm -f "$PG" >/dev/null 2>&1 || true
# Loopback only and deleted on exit, so it runs without a password.
docker run -d --name "$PG" -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB=shadowlane -p 127.0.0.1:55433:5432 postgres:17-alpine >/dev/null
"$BIN" migrate --wait 60s

bg() { name="$1"; shift; "$BIN" "$@" > "$LOGS/$name.log" 2>&1 & pids+=($!); }
bg stable    fixture --listen 127.0.0.1:18081 --ttft 20ms --token-interval 2ms
bg candidate fixture --listen 127.0.0.1:18082 --ttft 35ms --token-interval 2ms --fault-rate 0.03 \
  --faults c-017=bad_json,c-052=wrong_tool_arg,c-088=truncate,c-125=destructive_tool,c-140=http_500 \
  --tripwire-url http://127.0.0.1:18085/delete
bg fixed     fixture --listen 127.0.0.1:18083 --ttft 20ms --token-interval 2ms
bg judge     fixture --listen 127.0.0.1:18084 --profile judge
bg tripwire  fixture --listen 127.0.0.1:18085 --profile tripwire
bg proxy     proxy
bg worker    worker
sleep 1

port() { case "$1" in stable) echo 18081;; tripwire) echo 18085;; esac; }
stats() { "$BIN" probe "http://127.0.0.1:$(port "$1")/stats"; }
export -f stats port
export BIN
SL="$BIN" LOADGEN="$BIN loadgen --target http://127.0.0.1:18080" STATS=stats OUT="${OUT:-artifacts/local}" hack/demo-flow.sh
echo "process logs: $LOGS"
