#!/usr/bin/env bash
# Verify the PR-14a external evaluation path against real Prometheus on Kind.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

context=${QUALITY_TEST_CONTEXT:?set QUALITY_TEST_CONTEXT to a dedicated kind-llmcp-quality-* context}
case "$context" in
  kind-llmcp-quality-*) ;;
  *) printf 'Use a dedicated kind-llmcp-quality-* context\n' >&2; exit 1 ;;
esac
kube=(kubectl --context "$context")
"${kube[@]}" get nodes -o json | jq -e --arg prefix "kind://docker/${context#kind-}/" '
  (.items | length) > 0 and all(.items[]; (.spec.providerID // "") | startswith($prefix))
' >/dev/null

evidence=${QUALITY_TEST_EVIDENCE:-$(mktemp -d)}
mkdir -p "$evidence"
namespace=llmcp-quality-check
model=ticket-classifier
fixture=("${kube[@]}" -n "$namespace")
pids=()
namespace_created=false

cleanup() {
  local status=$?
  trap - EXIT
  for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done
  for pid in "${pids[@]}"; do wait "$pid" 2>/dev/null || true; done
  if [[ "$namespace_created" == true ]]; then
    if (( status != 0 )); then
      "${fixture[@]}" get modeldeployment,deployment,pod -o yaml >"$evidence/failure.yaml" || true
      "${fixture[@]}" get events --sort-by=.lastTimestamp >"$evidence/events.txt" || true
    fi
    "${kube[@]}" delete namespace "$namespace" --wait=false >&2 || true
  fi
  printf 'Quality test evidence: %s\n' "$evidence"
  exit "$status"
}
trap cleanup EXIT

wait_for() {
  local description=$1
  shift
  local deadline=$((SECONDS + 150))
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

report_for_candidate() {
  "${fixture[@]}" get "modeldeployment/$model" -o json | jq -e --arg revision "$revision" '
    .status.rolloutReports[]? | select(.candidateRevision == $revision)
  '
}

"${kube[@]}" create namespace "$namespace"
namespace_created=true
"${fixture[@]}" apply -f test/quality/model.yaml
"${fixture[@]}" wait "modeldeployment/$model" --for=jsonpath='{.status.phase}'=Available --timeout=2m
stable_revision=$("${fixture[@]}" get "modeldeployment/$model" -o jsonpath='{.status.lastGoodRevision}')
[[ -n "$stable_revision" ]]
open_forward "deployment/$model-primary" 8000 baseline
python3 test/quality/fixture.py evaluate --endpoint "http://127.0.0.1:$port" >"$evidence/stable-evaluation.json"
jq -e '.sampleCount == 4 and .score == 1 and all(.cases[]; .httpStatus == 200)' \
  "$evidence/stable-evaluation.json" >/dev/null

"${fixture[@]}" patch "modeldeployment/$model" --type=merge -p \
  '{"spec":{"engine":{"env":[{"name":"LLMCP_QUALITY_WRONG","value":"true"}]}}}'
candidate_ready() {
  "${fixture[@]}" get "modeldeployment/$model" -o json | jq -ce '
    .status.canary | select(.readyReplicas == 1 and (.evaluationRun | length) > 0)
    | {revision, evaluationRun}
  ' >"$evidence/identity.json"
}
wait_for 'ready candidate identity' candidate_ready
revision=$(jq -er .revision "$evidence/identity.json")
evaluation_run=$(jq -er .evaluationRun "$evidence/identity.json")
[[ "$revision" != "$stable_revision" ]]

# Separate normal serving requests pass through the shim for the operational gate.
# Direct engine requests below are synthetic evaluations and stay out of its metrics.
chat='{"model":"ticket-classifier","messages":[{"role":"user","content":"Can we change the default profile icon next week?"}]}'
for variant in primary canary; do
  open_forward "deployment/$model-$variant" 8080 "traffic-$variant"
  (
    while true; do
      curl -fsS --max-time 3 -H 'Content-Type: application/json' --data "$chat" \
        "http://127.0.0.1:$port/v1/chat/completions" >/dev/null 2>&1 || true
      sleep 0.25
    done
  ) &
  pids+=("$!")
done

quality_pending() {
  local after=${2:-}
  report_for_candidate | jq -e --arg after "$after" '
    select(.decision == "Held" and .quality.verdict == "Inconclusive" and .quality.reason == "EvidenceMissing"
      and .operational.verdict == "Pass" and .quality.checkedAt > $after)
  ' >"$1"
}
wait_for 'quality gate to hold promotion without an evaluation result' quality_pending "$evidence/pending-report.json"
jq -e --arg revision "$stable_revision" '.status.lastGoodRevision == $revision' \
  < <("${fixture[@]}" get "modeldeployment/$model" -o json) >/dev/null

evaluate_run() {
  python3 test/quality/fixture.py evaluate --endpoint "http://127.0.0.1:$port" \
    --namespace "$namespace" --model-deployment "$model" --revision "$revision" --run "$1" \
    --metrics "$2" >"$3"
}

publish_metrics() {
  "${fixture[@]}" create configmap quality-evaluator-result --from-file="result.prom=$1" \
    --dry-run=client -o yaml | "${fixture[@]}" apply -f -
}

# A passing score from a different run must never release this candidate.
wrong_run="$evaluation_run-unrelated"
open_forward "deployment/$model-primary" 8000 wrong-run
evaluate_run "$wrong_run" "$evidence/wrong-run.prom" "$evidence/wrong-run-evaluation.json"
publish_metrics "$evidence/wrong-run.prom"
"${fixture[@]}" apply -f test/quality/metrics.yaml
wrong_run_scraped() {
  "${fixture[@]}" exec deployment/quality-evaluator-metrics -- python3 -c '
import json
import sys
from urllib.parse import urlencode
from urllib.request import urlopen
query = "llmcp_evaluation_score{evaluation_run=" + json.dumps(sys.argv[1]) + "}"
with urlopen("http://prometheus-operated.monitoring.svc:9090/api/v1/query?" + urlencode({"query": query}), timeout=3) as response:
    matches = json.load(response)["data"]["result"]
if len(matches) != 1 or float(matches[0]["value"][1]) != 1:
    sys.exit(1)
print(json.dumps(matches[0]))
' "$wrong_run" >"$evidence/wrong-run-scrape.json" 2>/dev/null
}
wait_for 'Prometheus to scrape the unrelated passing evaluation' wrong_run_scraped
scraped_at=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
wait_for 'quality gate to ignore the unrelated passing evaluation' quality_pending "$evidence/wrong-run-report.json" "$scraped_at"

open_forward "deployment/$model-canary" 8000 evaluation
evaluate_run "$evaluation_run" "$evidence/result.prom" "$evidence/candidate-evaluation.json"
jq -e '.sampleCount == 4 and .score == 0 and all(.cases[]; .httpStatus == 200 and (.correct | not))' \
  "$evidence/candidate-evaluation.json" >/dev/null
publish_metrics "$evidence/result.prom"
"${fixture[@]}" rollout restart deployment/quality-evaluator-metrics

rolled_back() {
  "${fixture[@]}" get "modeldeployment/$model" -o json |
    jq -e --arg stable "$stable_revision" --arg rejected "$revision" '
      .status.phase == "Available" and .status.lastGoodRevision == $stable and .status.readyReplicas == 2
      and .status.canary.failedRevision == $rejected
    ' >/dev/null &&
    [[ -z "$("${fixture[@]}" get "deployment/$model-canary" --ignore-not-found -o name)" ]]
}
wait_for 'failed quality verdict and restored stable revision' rolled_back
report_for_candidate | jq -e '
  select(.decision == "Rejected" and .outcome == "RolledBack" and .quality.verdict == "Fail"
    and .reason == "CandidateQualityRejected"
    and .quality.sampleCount == 4 and .quality.score == "0" and .operational.verdict == "Pass"
    and any(.operational.checks[]; .name == "server-error-rate" and .verdict == "Pass" and .value == "0"))
' >"$evidence/rejected-report.json"
open_forward "deployment/$model-primary" 8000 recovered
python3 test/quality/fixture.py evaluate --endpoint "http://127.0.0.1:$port" >"$evidence/recovered-evaluation.json"
jq -e '.sampleCount == 4 and .score == 1 and all(.cases[]; .httpStatus == 200)' \
  "$evidence/recovered-evaluation.json" >/dev/null
"${fixture[@]}" get events --sort-by=.lastTimestamp >"$evidence/events.txt"
grep -q CanaryRolledBack "$evidence/events.txt"
printf 'PASS four incorrect HTTP 200 responses caused quality rejection while the original revision recovered\n'
