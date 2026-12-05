#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

context=${SHADOW_TEST_CONTEXT:?set SHADOW_TEST_CONTEXT to a dedicated kind-llmcp-shadow-* context}
case "$context" in
  kind-llmcp-shadow-*) ;;
  *) printf 'Use a dedicated kind-llmcp-shadow-* context\n' >&2; exit 1 ;;
esac
kube=(kubectl --context "$context")
"${kube[@]}" get nodes -o json | jq -e --arg prefix "kind://docker/${context#kind-}/" '
  (.items | length) > 0 and all(.items[]; (.spec.providerID // "") | startswith($prefix))
' >/dev/null

namespace=llmcp-shadow-fixture
class=llmcp-shadow-fixture
model=shadow-model
host=$model.example.test
fixture=("${kube[@]}" -n "$namespace")
evidence=${SHADOW_TEST_EVIDENCE:-$(mktemp -d)}
mkdir -p "$evidence"
gateway_forward=
prom_forward=
namespace_created=false
class_created=false

cleanup() {
  local status=$?
  trap - EXIT
  for pid in "$gateway_forward" "$prom_forward"; do
    if [[ -n "$pid" ]]; then
      kill "$pid" 2>/dev/null || true
      wait "$pid" 2>/dev/null || true
    fi
  done
  if [[ "$namespace_created" == true ]]; then
    if ((status != 0)); then
      "${fixture[@]}" get modeldeployment,httproute,deployment,servicemonitor,pod -o yaml >"$evidence/failure.yaml" || true
      "${fixture[@]}" get events --sort-by=.lastTimestamp >"$evidence/events.txt" || true
    fi
    "${kube[@]}" delete namespace "$namespace" --wait=false >&2 || true
  fi
  if [[ "$class_created" == true ]]; then
    "${kube[@]}" delete gatewayclass "$class" --wait=false >&2 || true
  fi
  printf 'Shadow test evidence saved to %s\n' "$evidence"
  exit "$status"
}
trap cleanup EXIT

wait_for() {
  local description=$1
  shift
  local deadline=$((SECONDS + 170))
  until "$@"; do
    if ((SECONDS >= deadline)); then
      printf 'Timed out waiting for %s\n' "$description" >&2
      return 1
    fi
    sleep 1
  done
}

snapshot() {
  "${fixture[@]}" get modeldeployment "$model" -o json | jq -e "$1" >/dev/null
}

route() {
  "${fixture[@]}" get httproute "$model" -o json | jq -e "$1" >/dev/null
}

prom() {
  curl -fsSG --max-time 5 "http://127.0.0.1:$prom_port/api/v1/query" --data-urlencode "query=$1"
}

scalar() {
  prom "$1" | jq -er '.data.result | select(length == 1) | .[0].value[1] | tonumber'
}

since() {
  local observed
  observed=$(scalar "$1") && [[ "$observed" == "$2" ]]
}

funded() {
  local observed
  observed=$(scalar "$1") && ((observed > 0))
}

forwarded_port() {
  awk '/Forwarding from 127.0.0.1:/ { split($3, endpoint, ":"); print endpoint[2]; exit }' "$1" | grep -E '^[0-9]+$'
}

send() {
  python3 test/gateway/shadow-requests.py "$gateway_port" "$host" "$1" --workers "${2:-1}"
}

"${kube[@]}" create namespace "$namespace"
namespace_created=true
"${kube[@]}" create -f - <<'YAML'
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: llmcp-shadow-fixture
spec:
  controllerName: gateway.envoyproxy.io/gatewayclass-controller
YAML
class_created=true
# Force an explicit unsupported-feature report for this fixture. Even a class
# owner declaration cannot override a nonempty report that omits mirroring.
"${kube[@]}" patch gatewayclass "$class" --subresource=status --type=merge \
  -p '{"status":{"supportedFeatures":[{"name":"HTTPRoute"}]}}'
"${fixture[@]}" apply -f - <<'YAML'
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyProxy
metadata:
  name: shadow-proxy
spec:
  provider:
    type: Kubernetes
    kubernetes:
      envoyService:
        type: ClusterIP
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: shadow-gateway
spec:
  gatewayClassName: llmcp-shadow-fixture
  infrastructure:
    parametersRef:
      group: gateway.envoyproxy.io
      kind: EnvoyProxy
      name: shadow-proxy
  listeners:
    - name: http
      protocol: HTTP
      port: 80
YAML
"${fixture[@]}" apply -f test/gateway/shadow-model.yaml
"${fixture[@]}" wait modeldeployment/"$model" --for=condition=Ready --timeout=150s
"${fixture[@]}" wait gateway/shadow-gateway --for=condition=Programmed --timeout=150s
selector="gateway.envoyproxy.io/owning-gateway-namespace=$namespace,gateway.envoyproxy.io/owning-gateway-name=shadow-gateway"
proxy=$("${kube[@]}" -n envoy-gateway-system get service -l "$selector" -o name)
"${kube[@]}" -n envoy-gateway-system port-forward "$proxy" :80 >"$evidence/gateway-forward.log" 2>&1 &
gateway_forward=$!
"${kube[@]}" -n monitoring port-forward service/prometheus-operated :9090 >"$evidence/prom-forward.log" 2>&1 &
prom_forward=$!
wait_for 'the Gateway port-forward' forwarded_port "$evidence/gateway-forward.log" >/dev/null
wait_for 'the Prometheus port-forward' forwarded_port "$evidence/prom-forward.log" >/dev/null
gateway_port=$(forwarded_port "$evidence/gateway-forward.log")
prom_port=$(forwarded_port "$evidence/prom-forward.log")
wait_for 'default serving without a mirror' route '.spec.rules | length == 1'
send 16 >/dev/null
test -z "$("${fixture[@]}" get deployment -l app.kubernetes.io/component=shadow-evaluator -o name)"

cat >"$evidence/policy.json" <<'JSON'
{
  "image":"llmcp-shadow-evaluator:verify", "samplePercent":25,
  "maxConcurrency":1, "maxRequestBytes":4096, "maxOutputTokens":32,
  "retention":"20s", "timeout":"2s",
  "contentPattern":"^\\{\"priority\": \"urgent\"\\}$",
  "qualityGate":{
    "datasetVersion":"shadow-tickets-v1", "evaluatorVersion":"ticket-format-v1",
    "minSamples":1000, "minScore":"1", "maxAge":"30s"
  }
}
JSON
jq '{spec:{engine:{env:[{name:"LLMCP_QUALITY_WRONG",value:"true"},{name:"LLMCP_QUALITY_DELAY_MS",value:"120"}]},rollout:{canary:{trafficRouting:{gatewayAPI:{shadowEvaluation:.}}}}}}' \
  "$evidence/policy.json" >"$evidence/enable.json"
"${fixture[@]}" patch modeldeployment "$model" --type=merge --patch-file "$evidence/enable.json"
wait_for 'visible unsupported mirror capability' snapshot '.status.canary.gateway.shadow.reason == "GatewayMirrorUnsupported"'
route '.spec.rules | length == 1'
send 16 >/dev/null
"${kube[@]}" patch gatewayclass "$class" --subresource=status --type=merge -p '{"status":{"supportedFeatures":[]}}'
"${kube[@]}" annotate gatewayclass "$class" llmcp.io/percentage-mirror-supported=true --overwrite
wait_for 'the acknowledged sampled mirror' snapshot '.status.canary.gateway.shadow.ready == true and (.status.canary.currentWeight // 0) == 0'
route '.spec.rules[1].filters[0].requestMirror.percent == 25 and .spec.rules[1].backendRefs[1].weight == 0'

identity="namespace=\"$namespace\",model_deployment=\"$model\""
shim='llmcp_inference_requests_started_total'
primary="sum($shim{$identity,variant=\"primary\"}) or vector(0)"
candidate="sum($shim{$identity,variant=\"canary\"}) or vector(0)"
mirrored="sum(llmcp_shadow_requests_total{$identity})"
busy="sum(llmcp_shadow_requests_total{$identity,outcome=\"busy\"})"
aggregate="sum(llmcp_evaluation_samples{$identity})"
wait_for 'shadow metrics scrape' since "$mirrored" 0
wait_for 'stable shim scrape' since "sum(llmcp_shim_info{$identity,variant=\"primary\"})" 1
before=$(scalar "$primary")
requests=$(send 512 16)
wait_for 'all client requests in primary metrics' since "$primary" "$((before + requests))"
wait_for 'shadow traffic received' funded "$mirrored"
wait_for 'bounded overload observed' funded "$busy"
test "$(scalar "$candidate")" == 0
copies=$(scalar "$mirrored")
dropped=$(scalar "$busy")
samples=$(scalar "$aggregate")
jq -n --argjson requests "$requests" --argjson copies "$copies" --argjson dropped "$dropped" --argjson samples "$samples" '
  {clientRequests: $requests, matchingPrimaryResponses: $requests, primaryRequestStarts: $requests,
   canaryRequestStarts: 0, mirrorCopies: $copies, overloadDrops: $dropped, scored: $samples,
   configuredPercent: 25, measuredPercent: (100 * $copies / $requests)}
  | select(.measuredPercent >= 19 and .measuredPercent <= 31)
' -e | tee "$evidence/sampling.json"

expired() {
  prom "$aggregate" | jq -e '.data.result | length == 0' >/dev/null
}
wait_for 'expired shadow evidence' expired
snapshot '(.status.canary.currentWeight // 0) == 0'
"${fixture[@]}" annotate modeldeployment "$model" llmcp.io/abort=true --overwrite
wait_for 'rollback and evaluator retirement' route '.spec.rules | length == 1'
"${fixture[@]}" wait --for=delete deployment -l app.kubernetes.io/component=shadow-evaluator --timeout=100s
send 16 >/dev/null
jq -n '{defaultDisabled:true, unsupportedVisible:true, expiredEvidence:true, detachedOnAbort:true}' | tee "$evidence/lifecycle.json"

verify_quality() {
  local outcome=$1 wrong=$2
  model=shadow-$outcome
  host=$model.example.test
  sed "s/shadow-model/$model/g" test/gateway/shadow-model.yaml | "${fixture[@]}" apply -f -
  "${fixture[@]}" wait modeldeployment/"$model" --for=condition=Ready --timeout=150s
  wait_for 'the new primary-only route' snapshot '.status.canary.gateway.routeReady == true'
  jq --arg wrong "$wrong" '
    .qualityGate.minSamples = 4 | .retention = "30s" | .maxConcurrency = 4 |
    {spec:{engine:{contextSize:1024,env:[{name:"LLMCP_QUALITY_WRONG",value:$wrong}]},
      rollout:{canary:{analysis:{failureThreshold:1},trafficRouting:{gatewayAPI:{shadowEvaluation:.}}}}}}
  ' "$evidence/policy.json" >"$evidence/$outcome-policy.json"
  "${fixture[@]}" patch modeldeployment "$model" --type=merge --patch-file "$evidence/$outcome-policy.json"
  wait_for 'the mirror and its scoped evaluator' snapshot '.status.canary.gateway.shadow.ready == true and .status.canary.availableSince != null'
  send 160 4 >/dev/null
  if [[ "$outcome" == pass ]]; then
    wait_for 'passed quality check and filterless live route' snapshot '
      .status.canary.gateway.shadow.reason == "ShadowComplete" and
      .status.canary.gateway.shadow.result.verdict == "Pass" and
      .status.canary.currentWeight == 50'
    route '(.spec.rules | length == 1) and .spec.rules[0].backendRefs[1].weight == 50'
  else
    wait_for 'failed shadow score and stable recovery' snapshot '
      .status.phase == "Available" and
      (.status.rolloutReports | any(.quality.verdict == "Fail" and .outcome == "RolledBack"))'
    route '(.spec.rules | length == 1) and .spec.rules[0].backendRefs[1].weight == 0'
    send 16 >/dev/null
  fi
  "${fixture[@]}" get modeldeployment "$model" -o json | jq '
    {phase: .status.phase, currentWeight: (.status.canary.currentWeight // 0),
     stable: .status.stableRevision, shadow: .status.canary.gateway.shadow, reports: .status.rolloutReports}
  ' | tee "$evidence/$outcome.json"
}

verify_quality reject true
verify_quality pass false
