#!/usr/bin/env bash
# Exercise NFS-backed serving, Hub cache, and evaluation on multiple Kind nodes.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

context=${STORAGE_TEST_CONTEXT:?set STORAGE_TEST_CONTEXT to the disposable Kind context}
case "$context" in
  kind-*) ;;
  *) printf 'Select a Docker-backed Kind test context\n' >&2; exit 1 ;;
esac
cluster=${context#kind-}
kube=(kubectl --context "$context")
namespace=llmcp-shared-storage
fixture=("${kube[@]}" -n "$namespace")
server="$cluster-storage-nfs"
weights=${STORAGE_TEST_MODEL_FILE:-.build/models/Qwen3-0.6B-Q4_K_M.gguf}
repo=unsloth/Qwen3-0.6B-GGUF
file=Qwen3-0.6B-Q4_K_M.gguf
hub_revision=50968a4468ef4233ed78cd7c3de230dd1d61a56b
registry=${STORAGE_TEST_REGISTRY:-localhost:5001}
stager="$registry/llmcp-storage-stager"
evaluator=${STORAGE_TEST_EVALUATOR:?set STORAGE_TEST_EVALUATOR to the fixture evaluator digest reference}
[[ "$evaluator" =~ @sha256:[0-9a-f]{64}$ ]]
test -s "$weights"
evidence=${STORAGE_TEST_EVIDENCE:-$(mktemp -d)}
mkdir -p "$evidence"

nodes=$("${kube[@]}" get nodes -o json)
workers=$(jq -ce --arg prefix "kind://docker/$cluster/" '
  .items | select(all(.[]; (.spec.providerID // "") | startswith($prefix)))
  | [ .[] | select(.metadata.labels["node-role.kubernetes.io/control-plane"] == null)
      | .metadata.name ] | sort | .[0:2] | select(length == 2)
' <<<"$nodes")
node_ips=()
while IFS= read -r node; do
  ip=$(docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' "$node")
  [[ "$ip" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]
  node_ips+=("$ip")
done < <(jq -r '.items[].metadata.name' <<<"$nodes")
[[ -z "$("${kube[@]}" get namespace "$namespace" --ignore-not-found -o name)" ]]
if docker container inspect "$server" >/dev/null 2>&1 || docker volume inspect "$server" >/dev/null 2>&1; then
  printf 'Existing NFS fixture %s must be cleared first\n' "$server" >&2
  exit 1
fi

namespace_created=false
volume_created=false
pids=()
cleanup() {
  local status=$? pid
  trap - EXIT
  for pid in "${pids[@]+"${pids[@]}"}"; do
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  done
  if [[ "$namespace_created" == true ]]; then
    "${fixture[@]}" get events --sort-by=.lastTimestamp >"$evidence/events.txt" || true
    if (( status != 0 )); then
      "${fixture[@]}" get md,deploy,pod,job,pvc -o yaml >"$evidence/failure.yaml" || true
    fi
    if ! "${kube[@]}" delete namespace "$namespace" --timeout=120s; then
      printf 'Leave %s running until the fixture Pods unmount their PVCs\n' "$server" >&2
      exit 1
    fi
    "${kube[@]}" delete pv -l "llmcp.io/storage-fixture=$namespace" --ignore-not-found || status=1
  fi
  if [[ "$volume_created" == true ]]; then
    if docker container inspect "$server" >/dev/null 2>&1; then
      docker logs "$server" >"$evidence/nfs.log" 2>&1 || true
      # Stop the kernel workers before removing the container and its export.
      docker exec "$server" rpc.nfsd 0 >/dev/null 2>&1 || true
      docker rm -f "$server" >/dev/null || status=1
    fi
    docker volume rm "$server" >/dev/null || status=1
  fi
  printf 'Shared storage evidence: %s\n' "$evidence"
  exit "$status"
}
trap cleanup EXIT

wait_for() {
  local timeout=$1 description=$2
  shift 2
  local deadline=$((SECONDS + timeout))
  until "$@"; do
    if (( SECONDS >= deadline )); then
      printf 'Timed out waiting for %s\n' "$description" >&2
      return 1
    fi
    sleep 1
  done
}

open_forward() {
  local resource=$1 logfile="$evidence/$2-forward.txt"
  "${fixture[@]}" port-forward --address 127.0.0.1 "$resource" :8080 >"$logfile" 2>&1 &
  forward_pid=$!
  pids+=("$forward_pid")
  wait_for 20 "port-forward to $resource" grep -q '^Forwarding from 127\.0\.0\.1:' "$logfile"
  port=$(sed -nE 's/^Forwarding from 127\.0\.0\.1:([0-9]+) .*/\1/p' "$logfile")
}

create_claim() {
  local claim=$1 path=$2 pv="$namespace-$1"
  jq -n --arg pv "$pv" --arg claim "$claim" --arg ns "$namespace" --arg path "$path" --arg server "$nfs_ip" '
    {apiVersion:"v1",kind:"PersistentVolume",metadata:{name:$pv,labels:{"llmcp.io/storage-fixture":$ns}},
      spec:{capacity:{storage:"1Gi"},accessModes:["ReadWriteMany"],storageClassName:"",
        persistentVolumeReclaimPolicy:"Retain",claimRef:{namespace:$ns,name:$claim},mountOptions:["nfsvers=4.1"],
        nfs:{server:$server,path:$path}}}
  ' | "${kube[@]}" create -f -
  jq -n --arg pv "$pv" --arg claim "$claim" '
    {apiVersion:"v1",kind:"PersistentVolumeClaim",metadata:{name:$claim},
      spec:{accessModes:["ReadWriteMany"],storageClassName:"",volumeName:$pv,resources:{requests:{storage:"1Gi"}}}}
  ' | "${fixture[@]}" create -f -
  "${fixture[@]}" wait "pvc/$claim" --for=jsonpath='{.status.phase}'=Bound --timeout=30s
}

docker volume create "$server" >/dev/null
volume_created=true
docker run -d --privileged --name "$server" --network kind \
  --mount "type=volume,src=$server,dst=/srv/llmcp" llmcp-kind-nfs:verify "${node_ips[@]}" >/dev/null
nfs_ip=$(docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' "$server")
server_ready() { docker exec "$server" cat /proc/fs/nfsd/threads 2>/dev/null | grep -qx '4'; }
wait_for 20 'local NFSv4 server' server_ready
docker cp "$weights" "$server:/srv/llmcp/weights/model.gguf"
docker cp test/quality/classification-v1.json "$server:/srv/llmcp/dataset/classification-v1.json"
docker exec "$server" chmod 0644 /srv/llmcp/weights/model.gguf /srv/llmcp/dataset/classification-v1.json

"${kube[@]}" create namespace "$namespace"
namespace_created=true
create_claim weights /weights
create_claim cache /cache
create_claim dataset /dataset
"${fixture[@]}" get pvc -o json | jq '[.items[] | {name:.metadata.name,phase:.status.phase,accessModes:.status.accessModes}]' >"$evidence/claims.json"

real_model() {
  local source=$1 name=$2
  "${fixture[@]}" apply --dry-run=client -f config/samples/qwen3_llamacpp.yaml -o json |
    jq --argjson source "$source" --argjson workers "$workers" --arg name "$name" '
      .metadata.name=$name | .spec.replicas=2 | .spec.model.source=$source
      | .spec.placement={affinity:{nodeAffinity:{requiredDuringSchedulingIgnoredDuringExecution:{
          nodeSelectorTerms:[{matchExpressions:[{key:"kubernetes.io/hostname",operator:"In",values:$workers}]}]}}},
          topologySpreadConstraints:[{maxSkew:1,topologyKey:"kubernetes.io/hostname",whenUnsatisfiable:"DoNotSchedule"}]}
      | .spec.engine.resources.requests.cpu="500m" | .spec.engine.resources.limits.cpu="1"
      | .spec.rollout.maxSurge=0 | .spec.rollout.maxUnavailable=1 | .spec.serving.startupTimeout="240s"
    ' | "${fixture[@]}" apply -f -
}

serving_revision() {
  "${fixture[@]}" get "md/$1" -o json | jq -er --arg previous "${2:-}" '
    select(.metadata.generation == .status.observedGeneration and .status.phase == "Available"
      and .status.readyReplicas == 2 and .status.lastGoodRevision != $previous) | .status.lastGoodRevision
  '
}

two_nodes() {
  "${fixture[@]}" get pods -l "llmcp.io/model-deployment=$1,llmcp.io/revision=$2" -o json |
    jq -e --argjson workers "$workers" --arg claim "$3" '
      [.items[] | select(.metadata.deletionTimestamp == null)] | select(length == 2)
      | select((map(.spec.nodeName) | sort) == $workers)
      | select(all(.[];
          any(.status.conditions[]?; .type == "Ready" and .status == "True")
          and any(.spec.volumes[]; .persistentVolumeClaim.claimName == $claim)
          and any(.spec.containers[]; .name == "engine" and any(.volumeMounts[];
              .mountPath == "/models" and .readOnly == true))))
      | map({pod:.metadata.name,uid:.metadata.uid,node:.spec.nodeName,
          engineImage:(.spec.containers[] | select(.name=="engine").image)})
    '
}

serve_on_both_nodes() {
  local phase=$1 pods=$2 pod
  while IFS= read -r pod; do
    open_forward "pod/$pod" "$phase-$pod"
    curl -fsS --max-time 10 "http://127.0.0.1:$port/v1/models" | jq -e '.data[0].id == "qwen3-0.6b"' >/dev/null
    curl -fsSN --max-time 45 -H 'Content-Type: application/json' \
      --data '{"model":"qwen3-0.6b","messages":[{"role":"user","content":"What is 2 + 2? /no_think"}],"stream":true,"max_tokens":32}' \
      "http://127.0.0.1:$port/v1/chat/completions" >"$evidence/$phase-$pod.sse"
    grep -Fxq 'data: [DONE]' "$evidence/$phase-$pod.sse"
    grep -Eq '"content":"[^"]+' "$evidence/$phase-$pod.sse"
    kill "$forward_pid"
    wait "$forward_pid" 2>/dev/null || true
  done < <(jq -r '.[].pod' "$pods")
}

real_model '{"persistentVolumeClaim":{"claimName":"weights","path":"/model.gguf","readOnly":true}}' pvc-model
wait_for 240 'read-only PVC revision' serving_revision pvc-model >"$evidence/weights-revision.txt"
read -r weights_revision <"$evidence/weights-revision.txt"
wait_for 30 'read-only model Pods on separate nodes' two_nodes pvc-model "$weights_revision" weights >"$evidence/weights-pods.json"
while IFS= read -r pod; do
  if "${fixture[@]}" exec "$pod" -c engine -- touch /models/llmcp-write-probe >"$evidence/$pod-readonly.txt" 2>&1; then
    printf 'A write to the model claim unexpectedly succeeded\n' >&2
    exit 1
  fi
  grep -qi 'read-only file system' "$evidence/$pod-readonly.txt"
done < <(jq -r '.[].pod' "$evidence/weights-pods.json")
serve_on_both_nodes weights "$evidence/weights-pods.json"
"${fixture[@]}" delete md pvc-model --cascade=foreground --timeout=2m
printf 'PASS read-only GGUF claim served on both Kind workers\n'

real_model "$(jq -n --arg repo "$repo" --arg revision "$hub_revision" --arg file "$file" --arg image "$stager:online" '
  {huggingFace:{repo:$repo,revision:$revision,file:$file,cache:{persistentVolumeClaim:"cache",downloaderImage:$image}}}
')" cached-model
wait_for 300 'initial Hub cache revision' serving_revision cached-model >"$evidence/cache-online-revision.txt"
read -r online_revision <"$evidence/cache-online-revision.txt"
wait_for 30 'Hub cache Pods on separate nodes' two_nodes cached-model "$online_revision" cache >"$evidence/cache-online-pods.json"
while IFS= read -r pod; do
  "${fixture[@]}" logs "$pod" -c model-init
done < <(jq -r '.[].pod' "$evidence/cache-online-pods.json") >"$evidence/cache-online-stager.txt"
[[ $(grep -Fxc 'Published pinned Hub artifact' "$evidence/cache-online-stager.txt") == 1 ]]
[[ $(grep -Fxc 'Reused pinned Hub artifact from PVC' "$evidence/cache-online-stager.txt") == 1 ]]
serve_on_both_nodes cache-online "$evidence/cache-online-pods.json"

"${fixture[@]}" patch md cached-model --type=merge -p "$(jq -n --arg image "$stager:offline" '
  {spec:{model:{source:{huggingFace:{cache:{downloaderImage:$image}}}}}}
')"
wait_for 300 'Hub-offline cache rollout' serving_revision cached-model "$online_revision" >"$evidence/cache-offline-revision.txt"
read -r offline_revision <"$evidence/cache-offline-revision.txt"
wait_for 30 'offline cache Pods on separate nodes' two_nodes cached-model "$offline_revision" cache >"$evidence/cache-offline-pods.json"
jq -se '[.[0][].uid] as $before | [.[1][].uid] | all(.[]; . as $id | ($before | index($id)) == null)' \
  "$evidence/cache-online-pods.json" "$evidence/cache-offline-pods.json" >/dev/null
while IFS= read -r pod; do
  "${fixture[@]}" logs "$pod" -c model-init
done < <(jq -r '.[].pod' "$evidence/cache-offline-pods.json") >"$evidence/cache-offline-stager.txt"
[[ $(grep -Fxc 'Reused pinned Hub artifact from PVC' "$evidence/cache-offline-stager.txt") == 2 ]]
serve_on_both_nodes cache-offline "$evidence/cache-offline-pods.json"
"${fixture[@]}" delete md cached-model --cascade=foreground --timeout=2m
printf 'PASS one cross-node cache publication and offline reuse after rollout\n'

"${fixture[@]}" apply --dry-run=client -f test/quality/model.yaml -o json |
  jq --arg evaluator "$evaluator" --arg registry "$registry" '
    del(.spec.rollout.canary.analysis.qualityGate)
    | .spec.model.source.image.image=($registry+"/llmcp-model:dev")
    | .spec.engine.image=($registry+"/llmcp-storage-engine:verify")
    | .spec.rollout.canary.prePromotionEvaluation={image:$evaluator,
        dataset:{version:"classification-v1",persistentVolumeClaim:{name:"dataset"}},
        timeout:"90s",minSamples:4,scores:[{name:"accuracy",min:"1"}]}
  ' | "${fixture[@]}" apply -f -
wait_for 120 'stable ticket classifier' serving_revision ticket-classifier >"$evidence/evaluator-stable-revision.txt"
"${fixture[@]}" patch md ticket-classifier --type=merge -p '{"spec":{"engine":{"env":[{"name":"LLMCP_QUALITY_RELEASE","value":"pvc-acceptance"}]}}}'
"${fixture[@]}" rollout status deployment/ticket-classifier-primary --timeout=60s
wait_for 120 'candidate Deployment' "${fixture[@]}" get deployment/ticket-classifier-canary -o name
"${fixture[@]}" rollout status deployment/ticket-classifier-canary --timeout=60s

chat='{"model":"ticket-classifier","messages":[{"role":"user","content":"Can we change the default profile icon next week?"}]}'
for variant in primary canary; do
  open_forward "deployment/ticket-classifier-$variant" "evaluator-$variant"
  (
    while curl -fsS --max-time 3 -H 'Content-Type: application/json' --data "$chat" \
      "http://127.0.0.1:$port/v1/chat/completions" >/dev/null 2>&1; do
      sleep 0.3
    done
  ) &
  pids+=("$!")
done

promoted_report() {
  "${fixture[@]}" get md ticket-classifier -o json | jq -e '
    .status as $status | $status.rolloutReports[]?
    | select(.candidateRevision == $status.lastGoodRevision and $status.phase == "Available"
        and .decision == "PromotionAllowed" and .outcome == "Promoted"
        and .quality.verdict == "Pass" and .quality.sampleCount == 4)
  '
}
wait_for 180 'PVC-backed evaluator to allow promotion' promoted_report >"$evidence/evaluator-report.json"
job=$(jq -er .quality.jobName "$evidence/evaluator-report.json")
"${fixture[@]}" get "job/$job" -o json | jq -e '
  select(.status.succeeded == 1) | .spec.template.spec as $pod
  | select(any($pod.volumes[]; .name == "dataset" and .persistentVolumeClaim.claimName == "dataset"
      and .persistentVolumeClaim.readOnly == true)
    and any($pod.containers[].volumeMounts[]; .name == "dataset" and .mountPath == "/dataset" and .readOnly == true))
  | {name:.metadata.name,uid:.metadata.uid,pvc:"dataset",mountPath:"/dataset",readOnly:true}
' >"$evidence/evaluator-job.json"
"${fixture[@]}" logs "job/$job" -c evaluator | jq -e '
  select(.successfulHTTPResponses == 4 and .correctOutputs == 4 and .serviceAccountTokenMounted == false)
' >"$evidence/evaluator-result.json"
printf 'PASS evaluator Job read four cases from its PVC and allowed promotion\n'
