#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

expected_context=${ACTIVATION_TEST_CONTEXT:?set ACTIVATION_TEST_CONTEXT to a dedicated kind-llmcp-activation-* context}
case "$expected_context" in kind-llmcp-activation-*) ;; *) exit 2 ;; esac
context=${1:-$expected_context}
k=(kubectl --context "$context")
"${k[@]}" get nodes -o json | jq -e --arg node "kind://docker/${expected_context#kind-}/" '
  (.items | length) > 0 and all(.items[]; (.spec.providerID // "") | startswith($node))
' >/dev/null
ns=llmcp-activation-demo
n=("${k[@]}" -n "$ns")
evidence=${ACTIVATION_TEST_EVIDENCE:-$(mktemp -d)}
mkdir -p "$evidence"
public_forward=
admin_forward=
workers=()

cleanup() {
  local status=$?
  trap - EXIT
  for process in "$public_forward" "$admin_forward" ${workers[@]+"${workers[@]}"}; do
    if [[ -n "$process" ]]; then
      kill "$process" 2>/dev/null || true
      wait "$process" 2>/dev/null || true
    fi
  done
  if ((status != 0)); then
    "${n[@]}" get modeldeployment,deploy,pods,svc,networkpolicy -o yaml >"$evidence/failure.yaml" || true
    "${n[@]}" get events --sort-by=.lastTimestamp >"$evidence/events.log" || true
  fi
  "${k[@]}" delete namespace "$ns" --wait=false >&2 || true
  printf 'Activation verification evidence saved to %s\n' "$evidence"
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

phase() {
  "${n[@]}" get md wake-model -o json | jq -e --arg want "$1" '.status.activation.phase == $want' >/dev/null
}

dormant() {
  "${n[@]}" get md wake-model -o json | jq -e '
    .status.activation.phase == "Dormant" and .status.activation.routingReady
  ' >/dev/null && "${n[@]}" get deploy wake-model-primary -o json |
    jq -e '.spec.replicas == 0 and (.status.replicas // 0) == 0' >/dev/null &&
    "${n[@]}" get svc wake-model -o json | jq -e '.spec.selector["llmcp.io/activation"] != null' >/dev/null
}

port_from() {
  awk '/Forwarding from 127.0.0.1:/ {split($3,p,":"); print p[2]; exit}' "$1" | grep -E '^[0-9]+$'
}

start_forwards() {
  for process in "$public_forward" "$admin_forward"; do
    if [[ -n "$process" ]]; then kill "$process" 2>/dev/null || true; wait "$process" 2>/dev/null || true; fi
  done
  control=$("${n[@]}" get svc -o json | jq -er '.items[] | select(.spec.ports[0].name == "control") | .metadata.name')
  "${n[@]}" port-forward svc/wake-model :8080 > "$evidence/public-forward.log" 2>&1 &
  public_forward=$!
  "${n[@]}" port-forward "svc/$control" :9090 > "$evidence/control-forward.log" 2>&1 &
  admin_forward=$!
  wait_for "serving port-forward" port_from "$evidence/public-forward.log" >/dev/null
  wait_for "control port-forward" port_from "$evidence/control-forward.log" >/dev/null
  public_port=$(port_from "$evidence/public-forward.log")
  admin_port=$(port_from "$evidence/control-forward.log")
}

chat() {
  curl -sSN "$@" "http://127.0.0.1:$public_port/v1/chat/completions" -H 'Content-Type: application/json' \
    -d '{"model":"wake-model","stream":true,"messages":[{"role":"user","content":"hello"}]}'
}

admin() {
  curl -fsS --max-time 3 "http://127.0.0.1:$admin_port/$1" -H "Authorization: Bearer $token"
}

pending_two() { admin demand | jq -e '.pending == 2 and .inFlight == 0' >/dev/null; }
first_chunk() { grep -Eq '^data: \{' "$evidence/cold-first.sse"; }

token=$(openssl rand -hex 32)
"${n[@]}" create secret generic activation-control --from-literal="token=$token"
cat >"$evidence/access.yaml" <<'YAML'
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
YAML
"${n[@]}" apply -f "$evidence/access.yaml"
"${n[@]}" apply -f test/activation/model.yaml
wait_for 'the initial dormant deployment' dormant
"${n[@]}" get events -o json | jq -e '
  all(.items[]; .involvedObject.kind != "ReplicaSet" or
    (.involvedObject.name | startswith("wake-model-primary-")) == false or .reason != "SuccessfulCreate")
' >/dev/null
start_forwards
test "$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:$admin_port/demand")" = 401
epoch=$(admin demand | jq -er '.epoch')

cancel=0
chat --max-time 1 >/dev/null 2>/dev/null || cancel=$?
test "$cancel" -eq 28
wait_for 'return to idle after cancellation' dormant
if admin metrics | grep -q 'outcome="forwarded"'; then
  printf 'Canceled request reached the backend\n' >&2
  exit 1
fi

chat --fail --max-time 60 >"$evidence/cold-first.sse" &
workers+=("$!")
chat --fail --max-time 60 >"$evidence/cold-second.sse" &
workers+=("$!")
wait_for 'two cold requests in the queue' pending_two
overflow=$(chat --max-time 4 -D "$evidence/overflow.headers" -o /dev/null -w '%{http_code}')
test "$overflow" = 429
grep -qi '^Retry-After: 1' "$evidence/overflow.headers"
wait_for 'the first SSE chunk' first_chunk
sleep 5
phase Active
admin demand | jq -e '.inFlight > 0' > "$evidence/draining-stream.json"
for process in "${workers[@]}"; do wait "$process"; done
workers=()
grep -F 'data: [DONE]' "$evidence/cold-first.sse"
grep -F 'data: [DONE]' "$evidence/cold-second.sse"
admin metrics >"$evidence/queue.prom"
forwarded=$(awk '/llmcp_activation_requests_total.*outcome="forwarded"/ {print $2}' "$evidence/queue.prom")
test "$forwarded" = 2
wait_count=$(awk '/^llmcp_activation_queue_wait_seconds_count{/ {print $2}' "$evidence/queue.prom")
wait_sum=$(awk '/^llmcp_activation_queue_wait_seconds_sum{/ {print $2}' "$evidence/queue.prom")
test "$wait_count" = 2

# Revoking query permission while active leaves serving replicas in place.
"${n[@]}" delete role activation-control
stale() {
  "${n[@]}" get md wake-model -o json | jq -e '.status.activation.reason == "DemandUnavailable"' >/dev/null
}
wait_for 'unavailable demand' stale
sleep 6
phase Active
"${n[@]}" get deploy wake-model-primary -o json | jq -e '.spec.replicas == 1' >/dev/null
"${n[@]}" apply -f "$evidence/access.yaml"
wait_for 'idle after demand access restored' dormant

"${k[@]}" -n llmcp-system rollout restart deploy/llmcp-controller-manager
"${k[@]}" -n llmcp-system rollout status deploy/llmcp-controller-manager --timeout=90s
wait_for 'dormant intent after manager restart' dormant
"${n[@]}" delete pod -l "llmcp.io/activation=$control" --timeout=45s
wait_for 'replacement activator ready' "${n[@]}" wait pod -l "llmcp.io/activation=$control" --for=condition=Ready --timeout=5s
start_forwards
test "$(admin demand | jq -er '.epoch')" != "$epoch"
chat --fail --max-time 60 >"$evidence/restarted-activator.sse"
grep -F 'data: [DONE]' "$evidence/restarted-activator.sse"
wait_for 'zero after waking through the replacement activator' dormant

expect_cold_failure() {
  local scenario=$1 event=$2
  chat --max-time 60 -o "$evidence/$scenario.txt" -w '%{http_code}' > "$evidence/$scenario-code.txt" &
  local failed=$!
  workers+=("$failed")
  failure_event() {
    "${n[@]}" get events -o json | jq -e --arg pattern "$event" '
      any(.items[]; (.message // "") | contains($pattern))
    ' >/dev/null
  }
  wait_for "$scenario scheduling failure" failure_event
  wait "$failed"
  workers=()
  test "$(cat "$evidence/$scenario-code.txt")" = 503
  wait_for "idle recovery after $scenario" dormant
}

"${n[@]}" create quota activation-test --hard=count/pods=1
expect_cold_failure quota 'exceeded quota'
"${n[@]}" delete quota activation-test

"${n[@]}" patch md wake-model --type merge -p '{"spec":{"engine":{"image":"llmcp-missing-activation-engine:verify","imagePullPolicy":"Never"}}}'
expect_cold_failure image 'not present with pull policy of Never'
"${n[@]}" patch md wake-model --type=json -p '[
  {"op":"replace","path":"/spec/engine/image","value":"localhost:5001/llmcp-fakeengine:dev"},
  {"op":"replace","path":"/spec/model/source","value":{"persistentVolumeClaim":{"claimName":"activation-missing","path":"/model.gguf"}}}
]'
expect_cold_failure pvc 'persistentvolumeclaim "activation-missing" not found'

# Restore the healthy source and disable activation atomically while dormant.
restore=$("${n[@]}" create --dry-run=client -f test/activation/model.yaml -o json | jq -c '[
  {op:"replace",path:"/spec/model/source",value:.spec.model.source},
  {op:"remove",path:"/spec/serving/activation"}
]')
"${n[@]}" patch md wake-model --type=json -p "$restore"
direct_ready() {
  "${n[@]}" get md wake-model -o json | jq -e '.status.activation == null and .status.readyReplicas == 1' >/dev/null &&
    "${n[@]}" get svc wake-model -o json | jq -e '.spec.selector["llmcp.io/activation"] == null' >/dev/null &&
    "${n[@]}" get deploy,svc,networkpolicy -o json | jq -e --arg name "$control" '
      all(.items[]; (.metadata.name | startswith($name)) | not)
    ' >/dev/null
}
wait_for 'direct serving and activator cleanup' direct_ready
kill "$public_forward" 2>/dev/null || true
wait "$public_forward" 2>/dev/null || true
"${n[@]}" port-forward svc/wake-model :8080 > "$evidence/public-forward.log" 2>&1 &
public_forward=$!
wait_for 'restored direct port-forward' port_from "$evidence/public-forward.log" >/dev/null
public_port=$(port_from "$evidence/public-forward.log")
chat --fail --max-time 30 >"$evidence/direct-after-disable.sse"
grep -F 'data: [DONE]' "$evidence/direct-after-disable.sse"
"${n[@]}" get secret activation-control -o name >/dev/null

jq -n --argjson count "$wait_count" --argjson sum "$wait_sum" '{
  startedDormantWithoutEnginePods:true, coldSSE:2, forwarded:2, coldQueueWaitMeanSeconds:($sum / $count),
  excessHTTP:429, heldDuringStream:true, canceledBeforeForward:true,
  staleDemandHeldCapacity:true, controllerRestartPreservedZero:true, activatorRestartWokeBackend:true,
  failureHTTP:{quota:503,image:503,pvc:503}, disabledFromZeroRestoredDirectServing:true,
  disabledRemovedOwnedActivationResources:true, disabledPreservedControlSecret:true}' | tee "$evidence/result.json"
