#!/usr/bin/env bash
# Exercise the test fixture on a dedicated Kind cluster with Envoy Gateway,
# kube-prometheus-stack, and the current controller and CPU fixture images.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

mode=${1:-}
if [[ "$mode" != "" && "$mode" != "--promotion" ]] || [[ $# -gt 1 ]]; then
  printf 'Usage: bash hack/verify/gateway-routing.sh [--promotion]\n' >&2
  exit 2
fi

context=${GATEWAY_TEST_CONTEXT:?set GATEWAY_TEST_CONTEXT to a dedicated kind-llmcp-gateway-* context}
case "$context" in
  kind-llmcp-gateway-*) ;;
  *) printf 'Use a dedicated kind-llmcp-gateway-* context\n' >&2; exit 1 ;;
esac
kube=(kubectl --context "$context")
"${kube[@]}" get nodes -o json | jq -e --arg prefix "kind://docker/${context#kind-}/" '
  (.items | length) > 0 and all(.items[]; (.spec.providerID // "") | startswith($prefix))
' >/dev/null
curl --version | grep -qw HTTP2

namespace=llmcp-gateway-check
gateway=weighted-gateway
model=weighted-model
hostname=weighted-model.example.test
selector="gateway.envoyproxy.io/owning-gateway-namespace=$namespace,gateway.envoyproxy.io/owning-gateway-name=$gateway"
controller_ns=envoy-gateway-system
evidence=${GATEWAY_TEST_EVIDENCE:-$(mktemp -d)}
mkdir -p "$evidence"
scratch=$(mktemp -d)
fixture=("${kube[@]}" -n "$namespace")
workers=()
forward=
namespace_created=false
class_created=false

cleanup() {
  local status=$?
  trap - EXIT
  if (( ${#workers[@]} > 0 )); then
    kill "${workers[@]}" 2>/dev/null || true
    wait "${workers[@]}" 2>/dev/null || true
  fi
  if [[ -n "$forward" ]]; then
    kill "$forward" 2>/dev/null || true
    wait "$forward" 2>/dev/null || true
  fi
  if [[ "$namespace_created" == true ]]; then
    if (( status != 0 )); then
      "${fixture[@]}" get modeldeployment,httproute,gateway,deployment,pod -o yaml >"$evidence/failure.yaml" || true
      "${fixture[@]}" get events --sort-by=.lastTimestamp >"$evidence/events.txt" || true
    fi
    "${kube[@]}" delete namespace "$namespace" --wait=false >&2 || true
  fi
  if [[ "$class_created" == true ]]; then
    "${kube[@]}" delete gatewayclass llmcp-gateway-check --wait=false >&2 || true
  fi
  rm -f "$scratch"/tls.crt "$scratch"/tls.key "$scratch"/port-forward
  rmdir "$scratch"
  printf 'Gateway test evidence: %s\n' "$evidence"
  exit "$status"
}
trap cleanup EXIT

wait_for() {
  local description=$1
  shift
  local deadline=$((SECONDS + 180))
  until "$@"; do
    if (( SECONDS >= deadline )); then
      printf 'Timed out waiting for %s\n' "$description" >&2
      return 1
    fi
    sleep 1
  done
}

"${kube[@]}" create namespace "$namespace"
namespace_created=true
openssl req -x509 -newkey rsa:2048 -sha256 -nodes -days 1 -subj "/CN=$hostname" \
  -addext "subjectAltName=DNS:$hostname" -keyout "$scratch/tls.key" -out "$scratch/tls.crt"
"${fixture[@]}" create secret tls test-tls --cert="$scratch/tls.crt" --key="$scratch/tls.key"
"${kube[@]}" create -f - <<'YAML'
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: llmcp-gateway-check
spec:
  controllerName: gateway.envoyproxy.io/gatewayclass-controller
YAML
class_created=true
"${fixture[@]}" apply -f - <<'YAML'
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyProxy
metadata:
  name: test-proxy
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
  name: weighted-gateway
spec:
  gatewayClassName: llmcp-gateway-check
  infrastructure:
    parametersRef:
      group: gateway.envoyproxy.io
      kind: EnvoyProxy
      name: test-proxy
  listeners:
    - name: https
      hostname: weighted-model.example.test
      protocol: HTTPS
      port: 443
      tls:
        mode: Terminate
        certificateRefs:
          - name: test-tls
YAML
"${fixture[@]}" apply -f test/gateway/weighted-model.yaml
"${fixture[@]}" wait "gateway/$gateway" --for=condition=Programmed --timeout=2m
envoy_service=$("${kube[@]}" -n "$controller_ns" get service -l "$selector" -o json |
  jq -er '.items | select(length == 1) | .[0].metadata.name')
"${kube[@]}" -n "$controller_ns" port-forward --address 127.0.0.1 \
  "svc/$envoy_service" :443 >"$scratch/port-forward" 2>&1 &
forward=$!
forward_ready() { grep -q '^Forwarding from 127\.0\.0\.1:' "$scratch/port-forward"; }
wait_for 'the Envoy port-forward' forward_ready
local_port=$(sed -nE 's/^Forwarding from 127\.0\.0\.1:([0-9]+) .*/\1/p' "$scratch/port-forward")
curl_args=(--silent --show-error --noproxy '*' --cacert "$scratch/tls.crt" \
  --resolve "$hostname:$local_port:127.0.0.1" --max-time 16)
base_url="https://$hostname:$local_port"
chat='{"model":"stub-model","messages":[{"role":"user","content":"Say hello"}],"max_tokens":32,"stream":true}'
model_available() {
  curl "${curl_args[@]}" --fail "$base_url/v1/models" 2>/dev/null |
    jq -e 'any(.data[]; .id == "stub-model")' >/dev/null
}
wait_for 'inference through the stable route' model_available
"${fixture[@]}" wait "modeldeployment/$model" --for=jsonpath='{.status.phase}'=Available --timeout=2m
stable_revision=$("${fixture[@]}" get modeldeployment "$model" -o jsonpath='{.status.lastGoodRevision}')
[[ -n "$stable_revision" ]]

send_chat() {
  curl "${curl_args[@]}" --no-buffer -H 'content-type: application/json' \
    --data "$chat" "$base_url/v1/chat/completions" "$@"
}
for _ in 1 2 3 4; do
  (while true; do send_chat >/dev/null 2>&1 || true; sleep 1; done) &
  workers+=("$!")
done

set_candidate() {
  local error_rate=$1
  local patch
  patch=$(jq -nc --arg error_rate "$error_rate" '{spec:{engine:{env:[
    {name:"LLMCP_FAKE_LOAD_MS",value:"1"},
    {name:"LLMCP_FAKE_TTFT_MS",value:"5"},
    {name:"LLMCP_FAKE_ITL_MS",value:"475"},
    {name:"LLMCP_FAKE_TOKENS",value:"24"},
    {name:"LLMCP_FAKE_ERROR_RATE",value:$error_rate}
  ]}}}')
  "${fixture[@]}" patch "modeldeployment/$model" --type=merge -p "$patch"
}

rung_active() {
  local weight=$1
  "${fixture[@]}" get "modeldeployment/$model" -o json | jq -e --argjson weight "$weight" '
    .status.canary.desiredWeight == $weight
    and .status.canary.currentWeight == $weight
    and .status.canary.gateway.routeReady
    and .status.canary.readyReplicas == 1
  ' >/dev/null
}

assert_capacity() {
  "${fixture[@]}" get "deployment/$model-primary" "deployment/$model-canary" -o json |
    jq -e --arg model "$model" '
      any(.items[]; .metadata.name == ($model + "-primary") and .spec.replicas == 3)
      and any(.items[]; .metadata.name == ($model + "-canary") and .spec.replicas == 1)
    ' >/dev/null
}

sample_protocol() {
  local weight=$1 protocol=$2 curl_option=$3 count=$4 label=${5:-$1}
  local user_agent="llmcp-gateway-${label}-${protocol}"
  local results="$evidence/${label}-${protocol}-connections.txt"
  local access="$evidence/${label}-${protocol}-access.json"
  local pod_ips i transfers=()
  for ((i=0; i<count; i++)); do transfers+=(--output /dev/null "$base_url/v1/models"); done
  curl "${curl_args[@]}" "$curl_option" --user-agent "$user_agent" \
    --write-out '%{http_code} %{http_version} %{num_connects}\n' "${transfers[@]}" >"$results"
  awk -v protocol="$protocol" -v count="$count" '
    $1 != 200 || $2 != protocol { exit 1 }
    { connections += $3 }
    END { if (NR != count || connections != 1) exit 1 }
  ' "$results"
  pod_ips=$("${fixture[@]}" get pods -l "llmcp.io/model-deployment=$model" -o json |
    jq -ce '[.items[] | select(.status.podIP != null)
      | {ip:.status.podIP, variant:.metadata.labels["llmcp.io/variant"]}]')
  read_samples() {
    "${kube[@]}" -n "$controller_ns" logs -l "$selector" -c envoy --tail=-1 |
      jq -Rse --arg agent "$user_agent" --argjson count "$count" '
        split("\n") | map(fromjson? | select(."user-agent" == $agent))
        | select(length == $count)
      ' >"$access"
  }
  wait_for "all $protocol access logs at $weight%" read_samples
  jq -ce --argjson pods "$pod_ips" --argjson weight "$weight" --arg protocol "$protocol" '
    def variant($host): [$pods[] | select(.ip == $host) | .variant][0];
    map(variant(."upstream_host" | split(":")[0])) as $hits
    | select(all($hits[]; . == "primary" or . == "canary"))
    | {requestedWeight:$weight, protocol:$protocol, requests:($hits | length),
       candidateRequests:([$hits[] | select(. == "canary")] | length)}
    | . + {observedPercent:(100 * .candidateRequests / .requests)}
    | select(if $weight == 0 then .observedPercent == 0
        else .observedPercent >= ($weight - 12) and .observedPercent <= ($weight + 12) end)
  ' "$access" | tee -a "$evidence/traffic.jsonl"
}

if [[ "$mode" == "--promotion" ]]; then
  "${fixture[@]}" patch "modeldeployment/$model" --type=merge -p \
    '{"spec":{"rollout":{"canary":{"stepWeights":[25]}}}}'
  set_candidate 0
  wait_for 'a ready candidate at the requested weight' rung_active 25
  assert_capacity
  "${fixture[@]}" wait "modeldeployment/$model" --for=jsonpath='{.status.phase}'=Paused --timeout=2m
  promoted_revision=$("${fixture[@]}" get "deployment/$model-canary" -o json |
    jq -er '.spec.template.metadata.labels["llmcp.io/revision"]')
  [[ "$promoted_revision" != "$stable_revision" ]]

  promotion_health() {
    while true; do
      if model_available; then
        printf 'ok\n'
      else
        printf 'failed\n'
      fi
      sleep 0.5
    done >"$evidence/promotion-requests.txt"
  }
  promotion_capacity() {
    while true; do
      "${fixture[@]}" get deployment,pod -l "llmcp.io/model-deployment=$model" -o json |
        jq -ce '{
          desired: ([.items[] | select(.kind=="Deployment") | .spec.replicas] | add // 0),
          pods: ([.items[] | select(.kind=="Pod")] | length)
        }'
      sleep 1
    done >"$evidence/promotion-capacity.jsonl"
  }
  promotion_health &
  health_pid=$!
  promotion_capacity &
  capacity_pid=$!
  workers+=("$health_pid" "$capacity_pid")
  "${fixture[@]}" annotate "modeldeployment/$model" llmcp.io/promote=true --overwrite

  handoff_draining() {
    "${fixture[@]}" get "modeldeployment/$model" -o json |
      jq -e '.status.canary.gateway
        | select(.stage == "PromoteToCandidate" and .routeReady and .drainUntil != null)' \
        >"$evidence/promotion-before-restart.json"
  }
  wait_for 'the first acknowledged promotion handoff' handoff_draining
  manager=("${kube[@]}" -n llmcp-system)
  manager_identity() {
    "${manager[@]}" get pods -l control-plane=controller-manager -o json |
      jq -ce '[.items[] | select(.metadata.deletionTimestamp == null)
        | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))]
        | select(length == 1) | .[0]
        | {uid:.metadata.uid, imageID:.status.containerStatuses[0].imageID}'
  }
  manager_identity >"$evidence/manager-before.json"
  "${manager[@]}" rollout restart deployment/llmcp-controller-manager
  "${manager[@]}" rollout status deployment/llmcp-controller-manager --timeout=2m
  wait_for 'the replacement manager Pod' manager_identity >"$evidence/manager-after.json"
  jq -se '.[0].uid != .[1].uid and .[0].imageID == .[1].imageID' \
    "$evidence/manager-before.json" "$evidence/manager-after.json" >/dev/null
  "${fixture[@]}" wait "modeldeployment/$model" \
    --for="jsonpath={.status.lastGoodRevision}=$promoted_revision" --timeout=4m
  "${fixture[@]}" get "modeldeployment/$model" -o json >"$evidence/promotion-complete.json"
  jq -e --arg revision "$promoted_revision" '.status
    | .phase == "Available" and .lastGoodRevision == $revision
      and (.canary.gateway.stage // "") == "" and .canary.gateway.routeReady
      and .canary.gateway.primaryReadyReplicas == 4 and .canary.gateway.weight == 0
  ' "$evidence/promotion-complete.json" >/dev/null
  [[ -z "$("${fixture[@]}" get "deployment/$model-canary" --ignore-not-found -o name)" ]]
  kill "$health_pid" "$capacity_pid" 2>/dev/null || true
  wait "$health_pid" "$capacity_pid" 2>/dev/null || true
  awk '$0 != "ok" {exit 1} END {if (NR < 10) exit 1}' "$evidence/promotion-requests.txt"
  jq -se 'length >= 10 and all(.[]; .desired <= 5 and .pods <= 5)
    and (map(.desired) | max) == 5 and (map(.pods) | max) == 5' "$evidence/promotion-capacity.jsonl" >/dev/null
  sample_protocol 0 2 --http2 64 promotion-complete
  printf 'PASS promotion through a controller restart with at most five Pods and uninterrupted model listing\n'
  exit 0
fi

set_candidate 0
canary_uid=
for weight in 25 50 75; do
  wait_for "acknowledged $weight% with a ready candidate" rung_active "$weight"
  assert_capacity
  uid=$("${fixture[@]}" get pods -l "llmcp.io/model-deployment=$model,llmcp.io/variant=canary" -o json |
    jq -er '.items | select(length == 1) | .[0].metadata.uid')
  [[ -z "$canary_uid" || "$uid" == "$canary_uid" ]]
  canary_uid=$uid
  printf '%s\n' "$uid" >"$evidence/$weight-candidate-uid.txt"
  "${fixture[@]}" get "httproute/$model" -o json >"$evidence/$weight-route.json"
  "${fixture[@]}" get "modeldeployment/$model" -o json >"$evidence/$weight-model.json"
  sample_protocol "$weight" 1.1 --http1.1 256
  sample_protocol "$weight" 2 --http2 256
  rung_active "$weight"
done
"${fixture[@]}" wait "modeldeployment/$model" --for=jsonpath='{.status.phase}'=Paused --timeout=2m

# An established SSE response must survive moving new traffic to stable.
stream_pids=()
for i in 1 2 3 4 5 6; do
  send_chat --fail >"$evidence/drain-$i.sse" 2>"$evidence/drain-$i.err" &
  stream_pids+=("$!")
done
stream_active() {
  local file
  for file in "$evidence"/drain-*.sse; do
    if grep -q '"content":' "$file" && ! grep -Fq 'data: [DONE]' "$file"; then return 0; fi
  done
  return 1
}
wait_for 'a stream with an emitted content frame' stream_active
"${fixture[@]}" annotate "modeldeployment/$model" llmcp.io/abort=true --overwrite
stable_route() {
  "${fixture[@]}" get "httproute/$model" -o json | jq -e '
    .metadata.generation as $g
    | all(.spec.rules[].backendRefs[]; .name != "weighted-model-canary" or .weight == 0)
      and any(.status.parents[];
        any(.conditions[]; .type == "Accepted" and .status == "True" and .observedGeneration == $g)
        and any(.conditions[]; .type == "ResolvedRefs" and .status == "True" and .observedGeneration == $g))
  ' >/dev/null
}
wait_for 'the stable-only route after abort' stable_route
stream_active
for pid in "${stream_pids[@]}"; do wait "$pid"; done
for file in "$evidence"/drain-*.sse; do grep -Fq 'data: [DONE]' "$file"; done

rolled_back() {
  [[ -z "$("${fixture[@]}" get "deployment/$model-canary" --ignore-not-found -o name)" ]] &&
    "${fixture[@]}" get "deployment/$model-primary" -o json | jq -e --arg revision "$stable_revision" '
      .spec.replicas == 4 and .status.availableReplicas == 4
      and .spec.template.metadata.labels["llmcp.io/revision"] == $revision
    ' >/dev/null
}
wait_for 'the restored stable Deployment and removed candidate' rolled_back
sample_protocol 0 1.1 --http1.1 64
sample_protocol 0 2 --http2 64
"${fixture[@]}" get "modeldeployment/$model" -o json >"$evidence/rollback-model.json"
"${fixture[@]}" get events --sort-by=.lastTimestamp >"$evidence/rollback-events.txt"
grep -q CanaryAborted "$evidence/rollback-events.txt"
printf 'PASS 25/50/75 request weighting with one candidate pod and rollback with SSE drain\n'

# Exercise the operational gate separately so the ladder can pass every rung
# before the manual abort. The candidate injects 5xx while stable stays healthy.
"${fixture[@]}" annotate "modeldeployment/$model" llmcp.io/abort-
set_candidate 1
wait_for 'acknowledged 25% for the regressed candidate' rung_active 25
assert_capacity
regressed_revision=$("${fixture[@]}" get "deployment/$model-canary" -o json |
  jq -er '.spec.template.metadata.labels["llmcp.io/revision"]')
regression_recorded() {
  "${fixture[@]}" get "modeldeployment/$model" -o json | jq -e --arg revision "$regressed_revision" '
    .status.canary | select(.failedRevision == $revision)
    | select(any(.checks[]?; .name == "server-error-rate" and .verdict == "Fail"))
  ' >"$evidence/regression-verdict.json"
}
wait_for 'the rejected revision in ModelDeployment status' regression_recorded
wait_for 'the stable-only route after a failed check' stable_route
wait_for 'completed rollback after a failed check' rolled_back
sample_protocol 0 2 --http2 64 regression-recovery
"${fixture[@]}" get "modeldeployment/$model" -o json >"$evidence/regression-model.json"
"${fixture[@]}" get events --sort-by=.lastTimestamp >"$evidence/regression-events.txt"
grep -q CanaryRolledBack "$evidence/regression-events.txt"
if grep -Fq "Revision $regressed_revision is serving" "$evidence/regression-events.txt"; then
  printf 'Rollback announced the rejected revision as serving\n' >&2
  exit 1
fi
printf 'PASS automatic rollback of a single candidate after an injected 5xx regression\n'
