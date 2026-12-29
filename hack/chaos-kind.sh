#!/usr/bin/env bash
# `make chaos`: stop the candidate, then PostgreSQL, while clients stream
# through the proxy. Clients must see no error and no altered answer; the
# captures lost while the database is away must show up in the counters.
set -euo pipefail
CTX=kind-shadowlane-demo
NS=shadowlane
K="kubectl --context $CTX -n $NS"
IMAGE="${IMAGE:-shadowlane:demo}"
DURATION="${DURATION:-60s}"

echo "load for $DURATION; candidate stops at 10 s, PostgreSQL at 25 s"
$K run "chaos-$RANDOM" --rm -i --quiet --restart=Never --image="$IMAGE" --image-pull-policy=Never \
  --labels=app.kubernetes.io/component=loadgen -- loadgen --target http://shadowlane-proxy:8080 --cases 200 --duration "$DURATION" &
LOAD=$!
sleep 10; $K scale deploy/shadowlane-fixture-candidate --replicas=0
sleep 15; $K scale deploy/shadowlane-postgres --replicas=0
wait "$LOAD" && RESULT=ok || RESULT=failed

echo
echo "capture counters across both proxies:"
for pod in $($K get pod -l app.kubernetes.io/component=proxy -o name); do
  kubectl --context "$CTX" get --raw "/api/v1/namespaces/$NS/pods/${pod#pod/}:9090/proxy/metrics"
done | awk '/^shadowlane_capture_events_total/ { split($1, a, "\""); n[a[2]] += $2 }
  END { for (e in n) if (n[e] > 0) printf "  %-20s %d\n", e, n[e] }' | sort

$K scale deploy/shadowlane-fixture-candidate deploy/shadowlane-postgres --replicas=1
echo
echo "the demo database was disposable (emptyDir): its traces are gone. Run \`make demo\` again for a fresh one."
[ "$RESULT" = ok ] || { echo "clients saw errors or altered answers"; exit 1; }
