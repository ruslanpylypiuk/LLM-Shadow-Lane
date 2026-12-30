#!/usr/bin/env bash
# `make demo`: a dedicated kind cluster, the chart with demo values, and the
# scenario in hack/demo-flow.sh. Every command names its cluster context, so
# no other cluster on the machine is touched.
set -euo pipefail
cd "$(dirname "$0")/.."
CLUSTER=shadowlane-demo
CTX="kind-$CLUSTER"
NS=shadowlane
IMAGE="${IMAGE:-shadowlane:demo}"
K="kubectl --context $CTX -n $NS"

kind get clusters 2>/dev/null | grep -qx "$CLUSTER" || kind create cluster --name "$CLUSTER" --wait 120s
kind load docker-image "$IMAGE" --name "$CLUSTER"
# Preloading PostgreSQL only saves a pull. It fails for multi-platform images
# in Docker's containerd image store, and then the node pulls the image itself.
kind load docker-image postgres:17-alpine --name "$CLUSTER" >/dev/null 2>&1 || echo "postgres:17-alpine will be pulled by the node"

helm --kube-context "$CTX" upgrade --install shadowlane charts/shadowlane -n "$NS" --create-namespace \
  -f charts/shadowlane/values-demo.yaml --set image.repository="${IMAGE%:*}" --set image.tag="${IMAGE##*:}" \
  --wait --timeout 5m
$K wait --for=condition=complete job -l app.kubernetes.io/component=migrate --timeout=180s

echo
echo "== network guard"
$K exec deploy/shadowlane-worker -- shadowlane probe http://shadowlane-fixture-judge:8080/healthz
if $K exec deploy/shadowlane-worker -- shadowlane probe http://shadowlane-fixture-tripwire:8080/healthz 2>/dev/null; then
  echo "the worker reached the tripwire: NetworkPolicy is not enforced on this cluster"; exit 1
else
  echo "worker -> tripwire: blocked by NetworkPolicy"
fi

# The worker pod's own database user is a member of shadowlane_worker and may
# not create runs, so the CLI gets the owner's URL. Passing it as a flag is
# acceptable for a throwaway password; a real operator runs the CLI where the
# owner's Secret is mounted.
OWNER_URL="$($K get secret shadowlane-demo-database -o jsonpath='{.data.url}' | base64 -d)"
sl() { local verb=$1; shift; $K exec -i deploy/shadowlane-worker -- shadowlane "$verb" --database-url "$OWNER_URL" "$@"; }
loadgen() {
  $K run "loadgen-$RANDOM" --rm -i --quiet --restart=Never --image="$IMAGE" --image-pull-policy=Never \
    --labels=app.kubernetes.io/component=loadgen -- loadgen --target http://shadowlane-proxy:8080 "$@"
}
stats() { kubectl --context "$CTX" get --raw "/api/v1/namespaces/$NS/services/shadowlane-fixture-$1:8080/proxy/stats"; }
export -f sl loadgen stats
export K IMAGE CTX NS OWNER_URL
SL=sl LOADGEN=loadgen STATS=stats OUT="${OUT:-artifacts}" hack/demo-flow.sh
