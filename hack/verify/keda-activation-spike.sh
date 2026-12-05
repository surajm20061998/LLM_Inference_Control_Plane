#!/usr/bin/env bash
set -euo pipefail

context=${ACTIVATION_TEST_CONTEXT:?set ACTIVATION_TEST_CONTEXT to a dedicated kind-llmcp-activation-* context}
case "$context" in kind-llmcp-activation-*) ;; *) exit 2 ;; esac
k=(kubectl --context "$context")
node="${context#kind-}"
"${k[@]}" get nodes -o json | jq -e --arg node "kind://docker/$node/" '
  (.items | length) > 0 and all(.items[]; (.spec.providerID // "") | startswith($node))
' >/dev/null
ns=llmcp-keda-spike
evidence=${KEDA_SPIKE_EVIDENCE:-$(mktemp -d)}
mkdir -p "$evidence"
forward=
cleanup() {
  if [[ -n "$forward" ]]; then kill "$forward" 2>/dev/null || true; fi
  "${k[@]}" delete namespace "$ns" --wait=false >&2 || true
}
"${k[@]}" create namespace "$ns"
trap cleanup EXIT
n=("${k[@]}" -n "$ns")

"${n[@]}" apply -f - <<'YAML'
apiVersion: inference.llmcp.io/v1alpha1
kind: ModelDeployment
metadata:
  name: spike
spec:
  replicas: 0
  model:
    name: spike
    source:
      image: {image: llmcp-quality-model:verify, path: /weights/model.gguf}
  engine:
    type: llamacpp
    image: localhost:5001/llmcp-fakeengine:dev
    env:
    - {name: LLMCP_FAKE_LOAD_MS, value: "7500"}
    - {name: LLMCP_FAKE_TOKENS, value: "8"}
  serving:
    shim: {image: llmcp-quality-shim:verify}
---
apiVersion: http.keda.sh/v1beta1
kind: InterceptorRoute
metadata:
  name: spike
spec:
  target: {service: spike, port: 8080}
  rules:
    - hosts: [spike.example.test]
  scalingMetric:
    concurrency: {targetValue: 1}
  timeouts: {readiness: 40s}
---
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: spike
spec:
  scaleTargetRef:
    apiVersion: inference.llmcp.io/v1alpha1
    kind: ModelDeployment
    name: spike
  minReplicaCount: 0
  maxReplicaCount: 1
  cooldownPeriod: 5
  pollingInterval: 2
  triggers:
    - type: external-push
      metadata:
        scalerAddress: keda-add-ons-http-external-scaler.keda:9090
        interceptorRoute: spike
YAML
"${n[@]}" wait interceptorroute/spike --for=condition=Ready --timeout=60s
"${n[@]}" wait scaledobject/spike --for=condition=Ready --timeout=60s
"${n[@]}" get hpa -o json | jq -e '
  (.items | length) == 1 and .items[0].spec.scaleTargetRef.kind == "ModelDeployment"
' >/dev/null
"${n[@]}" get hpa -o json | jq '.items[] | {owner:.metadata.ownerReferences[0].kind, target:.spec.scaleTargetRef}' > "$evidence/hpa.json"
"${k[@]}" -n keda port-forward svc/keda-add-ons-http-interceptor-proxy :8080 >"$evidence/forward.log" 2>&1 &
forward=$!
for i in $(seq 1 30); do
  port=$(awk '/Forwarding from 127.0.0.1:/ {split($3, p, ":"); print p[2]; exit}' "$evidence/forward.log")
  [[ -n "$port" ]] && break
  sleep 1
done

replicas() {
  "${n[@]}" get md spike -o jsonpath='{.spec.replicas}'
}
wait_replicas() {
  for i in $(seq 1 60); do
    [[ "$(replicas)" == "$1" ]] && return 0
    sleep 1
  done
  return 1
}
chat() {
  curl -sSN "$@" "http://127.0.0.1:$port/v1/chat/completions" -H "Host: ${SPIKE_HOST:-spike.example.test}" \
    -H 'Content-Type: application/json' -d '{"model":"spike","stream":true,"messages":[{"role":"user","content":"hello"}]}'
}
wait_replicas 0
chat --fail --max-time 65 > "$evidence/stream.sse"
grep -F 'data: [DONE]' "$evidence/stream.sse"
wait_replicas 1
wait_replicas 0
# A disconnected request must not keep the workload awake.
code=0
chat --max-time 1 >/dev/null 2>/dev/null || code=$?
test "$code" -eq 28
wait_replicas 0

"${n[@]}" patch interceptorroute spike --type merge \
  -p '{"spec":{"rules":[{"hosts":["moved.example.test"]}],"timeouts":{"readiness":"1s"}}}'
for i in $(seq 1 30); do
  old=$(curl -sS --max-time 3 -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/v1/models" -H 'Host: spike.example.test')
  [[ "$old" == 404 ]] && break
  sleep 1
done
test "$old" == 404
SPIKE_HOST=moved.example.test chat --max-time 6 -o "$evidence/timeout.txt" -w '%{http_code}\n' > "$evidence/timeout-code.txt"
grep -Eq '^50[34]$' "$evidence/timeout-code.txt"
jq -n --slurpfile hpa "$evidence/hpa.json" --arg timeout "$(cat "$evidence/timeout-code.txt")" \
  '{keda:"2.21.0", httpAddOn:"0.16.0", scaleTarget:$hpa[0], streamedFromZero:true, clientCanceled:true, routeUpdated:true, coldTimeoutHTTP:$timeout}' \
  | tee "$evidence/result.json"
