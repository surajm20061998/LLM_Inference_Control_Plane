#!/usr/bin/env bash
# Verify controller-owned candidate evaluation Jobs against real Prometheus on Kind.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

context=${EVALUATION_TEST_CONTEXT:?set EVALUATION_TEST_CONTEXT to a dedicated kind-llmcp-evaluation-* context}
case "$context" in
  kind-llmcp-evaluation-*) ;;
  *) printf 'Use a dedicated kind-llmcp-evaluation-* context\n' >&2; exit 1 ;;
esac
image=${EVALUATION_TEST_IMAGE:?set EVALUATION_TEST_IMAGE to the evaluator image pinned by digest}
[[ "$image" =~ @sha256:[0-9a-f]{64}$ ]]
kube=(kubectl --context "$context")
"${kube[@]}" get nodes -o json | jq -e --arg prefix "kind://docker/${context#kind-}/" '
  (.items | length) > 0 and all(.items[]; (.spec.providerID // "") | startswith($prefix))
' >/dev/null

evidence=${EVALUATION_TEST_EVIDENCE:-$(mktemp -d)}
mkdir -p "$evidence"
scratch=$(mktemp -d)
namespace=llmcp-evaluation-check
model=ticket-classifier
dataset=classification-v1
fixture=("${kube[@]}" -n "$namespace")
manager=("${kube[@]}" -n llmcp-system)
pids=()
traffic_pids=()
namespace_created=false

cleanup() {
  local status=$?
  trap - EXIT
  for pid in "${traffic_pids[@]+"${traffic_pids[@]}"}" "${pids[@]+"${pids[@]}"}"; do
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  done
  if [[ "$namespace_created" == true ]]; then
    "${fixture[@]}" get events --sort-by=.lastTimestamp >"$evidence/events.txt" || true
    if (( status != 0 )); then
      "${fixture[@]}" get modeldeployment,deployment,job,pod,service -o yaml >"$evidence/failure.yaml" || true
    fi
    "${kube[@]}" delete namespace "$namespace" --wait=false >&2 || true
  fi
  rm -f "$scratch/pass-stop-traffic" "$scratch/fail-stop-traffic"
  rmdir "$scratch"
  printf 'Evaluation Job test evidence: %s\n' "$evidence"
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

open_forward() {
  local resource=$1 remote_port=$2 logfile="$evidence/$3-forward.txt"
  "${fixture[@]}" port-forward --address 127.0.0.1 "$resource" ":$remote_port" >"$logfile" 2>&1 &
  pids+=("$!")
  wait_for "port-forward to $resource:$remote_port" grep -q '^Forwarding from 127\.0\.0\.1:' "$logfile"
  port=$(sed -nE 's/^Forwarding from 127\.0\.0\.1:([0-9]+) .*/\1/p' "$logfile")
}

model_status() {
  "${fixture[@]}" get "modeldeployment/$model" -o json
}

report_for_candidate() {
  model_status | jq -e --arg revision "$revision" '
    .status.rolloutReports[]? | select(.candidateRevision == $revision)
  '
}

candidate_ready() {
  model_status | jq -e --arg stable "$stable_revision" '
    .status.canary | select(.readyReplicas == 1 and (.revision | length) > 0 and .revision != $stable)
    | .revision
  ' >"$evidence/$scenario-revision.json"
}

candidate_job() {
  "${fixture[@]}" get jobs -o json | jq -e --arg uid "$model_uid" --arg revision "$revision" '
    [.items[] | select(any(.metadata.ownerReferences[]?; .uid == $uid and .controller == true))
      | select(any(.spec.template.spec.containers[].env[]?;
          .name == "LLMCP_EVALUATION_CANDIDATE_REVISION" and .value == $revision))]
    | select(length == 1) | .[0]
  '
}

assert_job() {
  local job_spec=$1 endpoint
  jq -e --arg image "$image" --arg dataset "$dataset" '
    .spec.template.spec as $pod
    | .spec.backoffLimit == 0 and ($pod.automountServiceAccountToken == false)
      and $pod.restartPolicy == "Never" and ($pod.containers | length) == 1
      and $pod.containers[0].image == $image and $pod.containers[0].terminationMessagePolicy == "File"
      and any($pod.containers[0].volumeMounts[]; .mountPath == "/dataset" and .readOnly == true)
      and any($pod.volumes[]; .configMap.name == $dataset)
      and any($pod.containers[0].env[]; .name == "LLMCP_EVALUATION_RESULT_PATH" and .value == "/dev/termination-log")
  ' "$job_spec" >/dev/null
  endpoint=$(jq -er '.spec.template.spec.containers[0].env[]
    | select(.name == "LLMCP_EVALUATION_ENDPOINT") | .value' "$job_spec")
  endpoint=${endpoint#http://}
  service=${endpoint%%.*}
  service=${service%%:*}
  "${fixture[@]}" get "service/$service" -o json >"$evidence/$scenario-evaluation-service.json"
  jq -e --arg model "$model" --arg revision "$revision" '
    .spec.selector["llmcp.io/model-deployment"] == $model
    and .spec.selector["llmcp.io/variant"] == "canary"
    and .spec.selector["llmcp.io/revision"] == $revision
    and any(.spec.ports[]; .targetPort == "engine" or .targetPort == 8000)
  ' "$evidence/$scenario-evaluation-service.json" >/dev/null
}

manager_identity() {
  "${manager[@]}" get pods -l control-plane=controller-manager -o json |
    jq -ce '[.items[] | select(.metadata.deletionTimestamp == null)
      | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))]
      | select(length == 1) | .[0] | {uid:.metadata.uid, imageID:.status.containerStatuses[0].imageID}'
}

chat='{"model":"ticket-classifier","messages":[{"role":"user","content":"Can we change the default profile icon next week?"}]}'
start_traffic() {
  local variant
  for variant in primary canary; do
    open_forward "deployment/$model-$variant" 8080 "$scenario-traffic-$variant"
    (
      while [[ ! -e "$scratch/$scenario-stop-traffic" ]]; do
        if curl -fsS --max-time 3 -H 'Content-Type: application/json' --data "$chat" \
          "http://127.0.0.1:$port/v1/chat/completions" >/dev/null 2>&1; then
          printf 'ok\n'
        else
          printf 'failed\n'
        fi
        sleep 0.25
      done
    ) >"$evidence/$scenario-$variant-calls.txt" &
    traffic_pids+=("$!")
  done
}

stop_traffic() {
  local pid
  : >"$scratch/$scenario-stop-traffic"
  for pid in "${traffic_pids[@]}"; do wait "$pid"; done
  traffic_pids=()
}

begin_candidate() {
  local name=$1 wrong=$2
  scenario=$name
  "${fixture[@]}" patch "modeldeployment/$model" --type=merge -p "$(jq -n --arg release "$scenario" --arg wrong "$wrong" '
    {spec:{engine:{env:[
      {name:"LLMCP_QUALITY_RELEASE",value:$release},
      {name:"LLMCP_QUALITY_WRONG",value:$wrong}
    ]}}}
  ')"
  wait_for "$scenario candidate readiness" candidate_ready
  revision=$(jq -er . "$evidence/$scenario-revision.json")
  start_traffic
  wait_for "$scenario evaluator Job" candidate_job >"$evidence/$scenario-job-created.json"
  job_name=$(jq -er .metadata.name "$evidence/$scenario-job-created.json")
  job_uid=$(jq -er .metadata.uid "$evidence/$scenario-job-created.json")
  assert_job "$evidence/$scenario-job-created.json"
}

assert_job_result() {
  local expected=$1
  wait_for 'retained evaluator Job after report persistence' retained_job >"$evidence/$scenario-job-complete.json"
  "${fixture[@]}" logs "job/$job_name" -c evaluator >"$evidence/$scenario-evaluation.json"
  jq -e --argjson correct "$expected" '
    .samples == 4 and .successfulHTTPResponses == 4 and .correctOutputs == $correct
    and .serviceAccountTokenMounted == false
  ' "$evidence/$scenario-evaluation.json" >/dev/null
  "${fixture[@]}" get pods -l "batch.kubernetes.io/controller-uid=$job_uid" -o json |
    jq -e '[.items[] | .status.containerStatuses[]?
      | select(.name == "evaluator" and .state.terminated.exitCode == 0)]
      | select(length == 1) | .[0].state.terminated.message | fromjson' \
    >"$evidence/$scenario-termination-result.json"
  jq -e --argjson correct "$expected" '
    .version == 1 and (.runID | length) > 0 and .sampleCount == 4 and .scores.accuracy == $correct / 4
  ' "$evidence/$scenario-termination-result.json" >/dev/null
}

retained_job() {
  "${fixture[@]}" get "job/$job_name" -o json | jq -e --arg uid "$job_uid" '
    select(.metadata.uid == $uid and .status.succeeded == 1 and .spec.ttlSecondsAfterFinished == 3600
      and any(.status.conditions[]?; .type == "Complete" and .status == "True"))
  '
}

running_job() {
  candidate_job | jq -e --arg uid "$job_uid" '
    select(.metadata.uid == $uid and .status.active == 1 and .spec.ttlSecondsAfterFinished == null)
  '
}

settled() {
  local serving=$1
  model_status | jq -e --arg serving "$serving" '
    .status.phase == "Available" and .status.lastGoodRevision == $serving and .status.readyReplicas == 2
  ' >/dev/null &&
    [[ -z "$("${fixture[@]}" get "deployment/$model-canary" --ignore-not-found -o name)" ]]
}

initial_stable() {
  model_status | jq -e '.status.phase == "Available" and (.status.lastGoodRevision | length) > 0' >/dev/null
}

"${kube[@]}" create namespace "$namespace"
namespace_created=true
"${fixture[@]}" create configmap "$dataset" --from-file="test/quality/$dataset.json" \
  --from-literal=fixture-delay-seconds=15 --dry-run=client -o json |
  jq '.immutable = true' | "${fixture[@]}" create -f -
"${fixture[@]}" apply --dry-run=client -f test/quality/model.yaml -o json |
  jq --arg image "$image" --arg dataset "$dataset" '
    del(.spec.rollout.canary.analysis.qualityGate)
    | .spec.rollout.canary.requireApproval = true
    | .spec.rollout.canary.prePromotionEvaluation = {
        image:$image, dataset:{version:$dataset,configMap:{name:$dataset}},
        resources:{requests:{cpu:"25m",memory:"32Mi"},limits:{cpu:"200m",memory:"128Mi"}},
        timeout:"90s", minSamples:4, scores:[{name:"accuracy",min:"1"}]
      }
  ' | "${fixture[@]}" apply -f -
wait_for 'initial stable revision' initial_stable
stable_revision=$(model_status | jq -er '.status.lastGoodRevision')
model_uid=$(model_status | jq -er '.metadata.uid')
printf '%s\n' "$stable_revision" >"$evidence/initial-stable-revision.txt"

begin_candidate pass false
# Replace the manager while its one owned Job runs. The new manager must use
# the same Job and promotion must still wait for the result.
jq -e '.spec.ttlSecondsAfterFinished == null' "$evidence/pass-job-created.json" >/dev/null
wait_for 'one running evaluator before manager restart' running_job >"$evidence/pass-job-before-restart.json"
manager_identity >"$evidence/manager-before.json"
"${manager[@]}" rollout restart deployment/llmcp-controller-manager
"${manager[@]}" rollout status deployment/llmcp-controller-manager --timeout=2m
wait_for 'replacement manager Pod' manager_identity >"$evidence/manager-after.json"
jq -se '.[0].uid != .[1].uid and .[0].imageID == .[1].imageID' \
  "$evidence/manager-before.json" "$evidence/manager-after.json" >/dev/null
pass_report_ready() {
  report_for_candidate | jq -e --arg uid "$job_uid" '
    select(.decision == "AwaitingApproval" and .quality.verdict == "Pass"
      and .quality.jobUID == $uid and .quality.sampleCount == 4 and .operational.verdict == "Pass")
  ' >"$evidence/pass-approved-gate.json"
}
wait_for 'passed evaluation awaiting promotion approval' pass_report_ready
[[ "$(model_status | jq -er .status.lastGoodRevision)" == "$stable_revision" ]]
assert_job_result 4

# Compare each counted normal request with the candidate shim counter. The
# evaluator's four successful requests must have bypassed this metric.
stop_traffic
if grep -q '^failed$' "$evidence/pass-canary-calls.txt"; then
  printf 'Unexpected failure in counted candidate shim requests\n' >&2
  exit 1
fi
expected_requests=$(wc -l <"$evidence/pass-canary-calls.txt" | tr -d '[:space:]')
open_forward "deployment/$model-canary" 9090 pass-candidate-metrics
observed_requests=$(curl -fsS --max-time 5 "http://127.0.0.1:$port/metrics" |
  awk '/^llmcp_inference_requests_started_total\{/ {count += $NF} END {printf "%.0f\n", count}')
jq -n --argjson requests "$expected_requests" --argjson shim "$observed_requests" \
  '{ordinaryCandidateRequests:$requests, shimRequestStarts:$shim, evaluationRequests:4}' >"$evidence/traffic-isolation.json"
jq -e '.ordinaryCandidateRequests > 0 and .shimRequestStarts == .ordinaryCandidateRequests' \
  "$evidence/traffic-isolation.json" >/dev/null

"${fixture[@]}" annotate "modeldeployment/$model" llmcp.io/promote=true --overwrite
promoted() {
  settled "$revision" && report_for_candidate | jq -e '
    select(.decision == "PromotionAllowed" and .outcome == "Promoted" and .quality.verdict == "Pass")
  ' >"$evidence/promoted-report.json"
}
wait_for 'new revision to be promoted and serving' promoted
stable_revision=$revision
printf 'PASS passing evaluator Job allowed promotion after manager restart\n'

begin_candidate fail true
rejected() {
  settled "$stable_revision" && model_status | jq -e --arg revision "$revision" '.status.canary.failedRevision == $revision' >/dev/null &&
    report_for_candidate | jq -e --arg uid "$job_uid" '
      select(.decision == "Rejected" and .outcome == "RolledBack" and .quality.verdict == "Fail"
        and .quality.jobUID == $uid and .quality.sampleCount == 4 and .operational.verdict == "Pass"
        and any(.operational.checks[]; .name == "server-error-rate" and .verdict == "Pass" and .value == "0"))
    ' >"$evidence/rejected-report.json"
}
wait_for 'rejected revision to roll back to the original serving revision' rejected
stop_traffic
assert_job_result 0
open_forward "deployment/$model-primary" 8000 recovered
python3 test/quality/fixture.py evaluate --endpoint "http://127.0.0.1:$port" >"$evidence/recovered-evaluation.json"
jq -e '.sampleCount == 4 and .score == 1 and all(.cases[]; .httpStatus == 200)' \
  "$evidence/recovered-evaluation.json" >/dev/null
printf 'PASS failing evaluator Job rejected four wrong HTTP 200 outputs and restored the stable revision\n'
