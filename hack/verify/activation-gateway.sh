#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

context=${ACTIVATION_TEST_CONTEXT:?set ACTIVATION_TEST_CONTEXT to a dedicated kind-llmcp-activation-* context}
case "$context" in kind-llmcp-activation-*) ;; *) exit 2 ;; esac
k=(kubectl --context "$context")
"${k[@]}" get nodes -o json | jq -e --arg node "kind://docker/${context#kind-}/" '
  (.items | length) > 0 and all(.items[]; (.spec.providerID // "") | startswith($node))
' >/dev/null
ns=llmcp-activation-gateway
n=("${k[@]}" -n "$ns")
evidence=${ACTIVATION_GATEWAY_EVIDENCE:-$(mktemp -d)}
mkdir -p "$evidence"
forward=
class_created=false

cleanup() {
  local status=$?
  trap - EXIT
  if [[ -n "$forward" ]]; then kill "$forward" 2>/dev/null || true; wait "$forward" 2>/dev/null || true; fi
  if ((status != 0)); then
    "${n[@]}" get md,httproute,gateway,deploy,pod,svc -o yaml >"$evidence/failure.yaml" || true
  fi
  "${k[@]}" delete namespace "$ns" --wait=false >&2 || true
  if [[ "$class_created" == true ]]; then "${k[@]}" delete gatewayclass "$ns" --wait=false >&2 || true; fi
  printf 'Gateway activation evidence saved to %s\n' "$evidence"
  exit "$status"
}
"${k[@]}" create namespace "$ns"
trap cleanup EXIT

wait_for() {
  local description=$1
  shift
  local deadline=$((SECONDS + 150))
  until "$@"; do
    if ((SECONDS >= deadline)); then printf 'Timed out waiting for %s\n' "$description" >&2; return 1; fi
    sleep 1
  done
}
check() { "${n[@]}" get md wake-model -o json | jq -e "$1" >/dev/null; }
dormant() {
  check '.status.activation.phase == "Dormant" and .status.canary.gateway.routeReady == true' &&
    "${n[@]}" get deploy wake-model-primary -o json | jq -e '.spec.replicas == 0 and (.status.replicas // 0) == 0' >/dev/null
}

"${k[@]}" create -f - <<'YAML'
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: llmcp-activation-gateway
spec:
  controllerName: gateway.envoyproxy.io/gatewayclass-controller
YAML
class_created=true
token=$(openssl rand -hex 32)
"${n[@]}" create secret generic activation-control --from-literal="token=$token"
"${n[@]}" apply -f - <<'YAML'
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: activation-control
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    resourceNames: ["activation-control"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: activation-control
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: activation-control}
subjects:
  - {kind: ServiceAccount, namespace: llmcp-system, name: llmcp-controller-manager}
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyProxy
metadata:
  name: activator-proxy
spec:
  provider:
    type: Kubernetes
    kubernetes:
      envoyService: {type: ClusterIP}
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: activator-gateway
spec:
  gatewayClassName: llmcp-activation-gateway
  infrastructure:
    parametersRef: {group: gateway.envoyproxy.io, kind: EnvoyProxy, name: activator-proxy}
  listeners:
    - {name: http, protocol: HTTP, port: 80}
YAML
"${n[@]}" create --dry-run=client -f test/activation/model.yaml -o json | jq '
  .spec.replicas = 2 | .spec.engine.env[2].value = "80" |
  .spec.rollout = {
    type:"Canary", progressDeadline:"180s",
    canary:{stepWeights:[50], scale:{replicas:1}, trafficRouting:{
      mode:"GatewayAPI", gatewayAPI:{gatewayRef:{name:"activator-gateway"},sectionName:"http",hostnames:["activation.example.test"]}
    }}
  }
' | "${n[@]}" apply -f -
"${n[@]}" wait gateway/activator-gateway --for=condition=Programmed --timeout=120s
wait_for 'acknowledged Gateway at zero replicas' dormant
proxy=$("${k[@]}" -n envoy-gateway-system get service -l "gateway.envoyproxy.io/owning-gateway-namespace=$ns,gateway.envoyproxy.io/owning-gateway-name=activator-gateway" -o name)
"${k[@]}" -n envoy-gateway-system port-forward "$proxy" :80 >"$evidence/forward.log" 2>&1 &
forward=$!
port_from() { awk '/Forwarding from 127.0.0.1:/ {split($3,p,":"); print p[2]; exit}' "$evidence/forward.log" | grep -E '^[0-9]+$'; }
wait_for 'Gateway port-forward' port_from >/dev/null
port=$(port_from)
chat() {
  curl -fsSN --max-time 40 "http://127.0.0.1:$port/v1/chat/completions" -H 'Host: activation.example.test' \
    -H 'Content-Type: application/json' -d '{"model":"wake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}'
}
chat >"$evidence/gateway-cold.sse"
grep -F 'data: [DONE]' "$evidence/gateway-cold.sse"
wait_for 'zero again after the Gateway stream' dormant

"${n[@]}" patch md wake-model --type merge -p '{"spec":{"engine":{"contextSize":1536}}}'
dormant
chat >"$evidence/canary-wake.sse"
grep -F 'data: [DONE]' "$evidence/canary-wake.sse"
wait_for 'weighted canary with a pinned floor' check '
  .status.canary.currentWeight == 50 and .status.activation.reason == "RolloutFloor"
'
sleep 6
check '.status.activation.phase == "Active" and .status.readyReplicas == 2'
"${n[@]}" get svc wake-model-primary wake-model-canary -o json | jq -e '
  (.items | length) == 2 and .items[0].spec.selector == .items[1].spec.selector and
  ([.items[].spec.ports[0].targetPort] | sort) == ["candidate","http"]
' >/dev/null
"${n[@]}" annotate md wake-model llmcp.io/abort=true --overwrite
wait_for 'idle after canary abort' dormant
jq -n '{gatewaySSEFromZero:true, weightedCanary:50, retainedReadyReplicas:2, returnedToZeroAfterAbort:true}' | tee "$evidence/result.json"
