#!/usr/bin/env bash
# Rehearse the installed revision format and telemetry migration on Kind.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
repo=$PWD

context=${UPGRADE_TEST_CONTEXT:?set UPGRADE_TEST_CONTEXT to a fresh kind-llmcp-upgrade-* context}
case "$context" in
  kind-llmcp-upgrade-*) ;;
  *) printf 'Use a dedicated kind-llmcp-upgrade-* context\n' >&2; exit 1 ;;
esac
legacy=${UPGRADE_TEST_LEGACY_SOURCE:?set UPGRADE_TEST_LEGACY_SOURCE to the extracted baseline checkout}
legacy=$(cd "$legacy" && pwd)
evidence=${UPGRADE_TEST_EVIDENCE:-$(mktemp -d)}
mkdir -p "$evidence"
evidence=$(cd "$evidence" && pwd)
cluster=${context#kind-}
kube=(kubectl --context "$context")
"${kube[@]}" get nodes -o json | jq -e --arg prefix "kind://docker/$cluster/" '
  (.items | length) == 1 and all(.items[]; (.spec.providerID // "") | startswith($prefix))
' >/dev/null
if [[ -n $("${kube[@]}" get namespace llmcp-system --ignore-not-found -o name) ]]; then
  printf 'The fixture requires a fresh cluster without an existing LLMCP controller\n' >&2
  exit 1
fi

fixture=("${kube[@]}" -n llmcp-upgrade-check)
manager=("${kube[@]}" -n llmcp-system)
deployment=deployment/llmcp-controller-manager
revision_label='llmcp.io/revision'
shim=llmcp-upgrade-shim:fixture
scratch=$(mktemp -d)
forward=''

cleanup() {
  local status=$?
  trap - EXIT
  if [[ -n "$forward" ]]; then
    kill "$forward" 2>/dev/null || true
    wait "$forward" 2>/dev/null || true
  fi
  if (( status != 0 )); then
    "${fixture[@]}" get modeldeployment,controllerrevision,deployment,pod -o yaml > "$evidence/failure.yaml" || true
    "${manager[@]}" logs "$deployment" --tail=100 > "$evidence/manager.log" || true
  fi
  rm -rf "$scratch"
  printf 'Upgrade evidence: %s\n' "$evidence"
  exit "$status"
}
trap cleanup EXIT

await() {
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

install_manager() {
  local source=$1 image=$2 target=$3
  cp -R "$source/config" "$scratch/$target"
  (cd "$scratch/$target/manager" && "$repo/bin/kustomize" edit set image "controller=$image")
  "$repo/bin/kustomize" build "$scratch/$target/default" | "${kube[@]}" apply -f -
  "${manager[@]}" rollout status "$deployment" --timeout=3m
  "${manager[@]}" get pods -l control-plane=controller-manager -o json > "$evidence/$target-manager.json"
  jq -e --arg image "$image" 'any(.items[].status.containerStatuses[]?;
    .ready and (.image | ltrimstr("docker.io/library/")) == $image)' \
    "$evidence/$target-manager.json" >/dev/null
}

models() {
  local name=$1 destination=$2
  "${fixture[@]}" port-forward "service/$name" :8080 > "$scratch/forward" 2>&1 &
  forward=$!
  await "port-forward for $name" grep -q '^Forwarding from 127.0.0.1:' "$scratch/forward"
  local port
  port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) -> .*/\1/p' "$scratch/forward")
  curl -fsS --max-time 5 "http://127.0.0.1:$port/v1/models" > "$destination"
  jq -e 'any(.data[]; .id == "demo-model")' "$destination" >/dev/null
  curl -fsSN --max-time 10 "http://127.0.0.1:$port/v1/chat/completions" \
    -H 'Content-Type: application/json' \
    -d '{"model":"demo-model","messages":[{"role":"user","content":"Hello"}],"stream":true,"max_tokens":4}' \
    > "${destination%.json}.sse"
  grep -Fxq 'data: [DONE]' "${destination%.json}.sse"
  kill "$forward"
  wait "$forward" 2>/dev/null || true
  forward=''
}

md_has() {
  "${fixture[@]}" get "md/$1" -o json | jq -e "$2" >/dev/null
}

create_model() {
  local name=$1
  "${fixture[@]}" create --dry-run=client -f "$legacy/config/samples/inference_v1alpha1_modeldeployment.yaml" -o json |
    jq --arg name "$name" --arg shim "$shim" '
      .metadata.name = $name |
      del(.metadata.namespace) |
      .spec.engine.image = "llmcp-upgrade-engine:fixture" |
      .spec.engine.imagePullPolicy = "IfNotPresent" |
      .spec.model.source.image.image = "llmcp-upgrade-model:fixture" |
      .spec.model.source.image.pullPolicy = "IfNotPresent" |
      .spec.serving.shim.image = $shim |
      if $name == "active-upgrade" then
        .spec.replicas = 4 |
        .spec.rollout = {type:"Canary", progressDeadline:"900s", autoRollback:true, canary:{
          stepWeights:[25,50], analysis:{initialDelay:"10m", provider:{type:"Prometheus",address:"http://unused.llmcp-upgrade-check.svc:9090"},
          metrics:[{name:"error-rate", builtin:"error-rate", thresholdRange:{max:"100m"}}]}}}
      else . end
    ' | "${fixture[@]}" create -f -
  await "$name legacy stable revision" md_has "$name" '.status.phase == "Available" and (.status.lastGoodRevision | length) > 0'
}

kind load docker-image --name "$cluster" llmcp-upgrade-manager:69c8e35 llmcp-upgrade-manager:current \
  llmcp-upgrade-engine:fixture llmcp-upgrade-model:fixture
docker tag llmcp-upgrade-shim:69c8e35 "$shim"
kind load docker-image --name "$cluster" "$shim"
install_manager "$legacy" llmcp-upgrade-manager:69c8e35 legacy
"${kube[@]}" create namespace llmcp-upgrade-check
create_model steady-upgrade
create_model active-upgrade
models steady-upgrade "$evidence/models-before.json"

"${fixture[@]}" patch md/active-upgrade --type=merge -p '{"spec":{"engine":{"contextSize":8192}}}'
await 'legacy canary' md_has active-upgrade '.status.phase == "Canarying" and (.status.canary.revision | length) > 0'
"${fixture[@]}" rollout status deployment/active-upgrade-canary --timeout=3m
await 'legacy canary warm-up window' md_has active-upgrade '.status.canary.currentWeight == 25 and .status.canary.availableSince != null'
"${fixture[@]}" get md/steady-upgrade md/active-upgrade -o json > "$evidence/before.json"
"${fixture[@]}" get deployment/active-upgrade-primary deployment/active-upgrade-canary -o json > "$evidence/workloads-before.json"
"${fixture[@]}" get controllerrevision -l llmcp.io/model-deployment -o json > "$evidence/history-before.json"
jq -e '.items | length == 3 and all(.[]; (.data | has("version") | not))' "$evidence/history-before.json" >/dev/null

# Side-load the successor of the matched pair under the same test-only tag.
# Existing Pods keep their running image. A replacement Pod uses the scoped shim.
docker tag llmcp-upgrade-shim:current "$shim"
kind load docker-image --name "$cluster" "$shim"
install_manager "$repo" llmcp-upgrade-manager:current current

await 'active old-telemetry hold' md_has active-upgrade '
  .status.phase == "Canarying" and any(.status.conditions[];
    .type == "MetricScopeReady" and .status == "False" and (.message | contains("pre-migration telemetry")))'
"${fixture[@]}" get md/steady-upgrade md/active-upgrade -o json > "$evidence/held.json"
"${fixture[@]}" get deployment/active-upgrade-primary deployment/active-upgrade-canary -o json > "$evidence/workloads-held.json"
jq -es 'map(.items | map({name: .metadata.name, uid: .metadata.uid, generation: .metadata.generation, template: .spec.template})) | .[0] == .[1]' \
  "$evidence/workloads-before.json" "$evidence/workloads-held.json" >/dev/null
jq -es 'map(.items[] | select(.metadata.name == "active-upgrade") | .status.canary |
  {revision, step, currentWeight, failedChecks, consecutiveErrors, consecutiveInconclusive,
   startTime, availableSince, lastAnalysisTime,
   readinessTarget: (.readinessTarget | select((.deploymentUID // "") != "") // null)}) | .[0] == .[1]' \
  "$evidence/before.json" "$evidence/held.json" >/dev/null

"${fixture[@]}" annotate md/active-upgrade llmcp.io/abort=true --overwrite
stable=$(jq -er '.items[] | select(.metadata.name=="active-upgrade") | .status.lastGoodRevision' "$evidence/before.json")
candidate=$(jq -er '.items[] | select(.metadata.name=="active-upgrade") | .status.canary.revision' "$evidence/before.json")
await 'restored last good revision and sticky rejection' md_has active-upgrade \
  ".status.phase == \"Available\" and .status.stableRevision == \"$stable\" and .status.lastGoodRevision == \"$stable\" and .status.canary.failedRevision == \"$candidate\""
"${fixture[@]}" wait deployment/active-upgrade-canary --for=delete --timeout=2m
"${fixture[@]}" rollout status deployment/active-upgrade-primary --timeout=3m
"${fixture[@]}" rollout status deployment/steady-upgrade-primary --timeout=3m
models active-upgrade "$evidence/models-recovered.json"
models steady-upgrade "$evidence/models-steady-after.json"

"${fixture[@]}" get md/steady-upgrade md/active-upgrade -o json > "$evidence/after.json"
"${fixture[@]}" get controllerrevision -l llmcp.io/model-deployment -o json > "$evidence/history-after.json"
jq -es 'map(.items | map({name:.metadata.name, uid:.metadata.uid, data}) | sort_by(.name)) | .[0] == .[1]' \
  "$evidence/history-before.json" "$evidence/history-after.json" >/dev/null
jq -es 'map(.items[] | select(.metadata.name == "steady-upgrade") | .status.lastGoodRevision) | .[0] == .[1]' \
  "$evidence/before.json" "$evidence/after.json" >/dev/null
for name in steady-upgrade active-upgrade; do
  "${fixture[@]}" get deployment "$name-primary" -o json |
    jq -e --arg key "$revision_label" --arg ns '--namespace=llmcp-upgrade-check' --arg identity "--model-deployment=$name" '
      .spec.template.metadata.labels[$key] as $revision |
      any(.spec.template.spec.initContainers[]; .name == "shim" and (.args | index($ns)) and (.args | index($identity))) |
      . and ($revision | length > 0)
    ' >/dev/null
done
printf 'Legacy revision preserved, legacy canary held, explicit abort restored %s, and both Services respond.\n' "$stable"
