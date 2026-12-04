#!/usr/bin/env bash
# Run from the repository root. See docs/gpu-runtime.md.
set -euo pipefail

mode=${1:-}
if [[ "$mode" != "" && "$mode" != "--render" ]] || [[ $# -gt 1 ]]; then
  printf 'Usage: bash hack/verify/gpu-runtime.sh [--render]\n' >&2
  exit 2
fi

manifest=$(go run ./hack/gpu-runtime \
  --engine "${GPU_SMOKE_ENGINE:?set GPU_SMOKE_ENGINE to vllm or sglang}" \
  --namespace "${GPU_SMOKE_NAMESPACE:?set GPU_SMOKE_NAMESPACE}" \
  --claim "${GPU_SMOKE_CLAIM:?set GPU_SMOKE_CLAIM}" \
  --model-path "${GPU_SMOKE_MODEL_PATH:?set GPU_SMOKE_MODEL_PATH}" \
  --model-revision "${GPU_SMOKE_MODEL_REVISION:?set GPU_SMOKE_MODEL_REVISION}" \
  --runtime-class "${GPU_SMOKE_RUNTIME_CLASS:-}")

if [[ "$mode" == "--render" ]]; then
  printf '%s\n' "$manifest"
  exit 0
fi

context=${GPU_SMOKE_CONTEXT:?set GPU_SMOKE_CONTEXT to the isolated GPU cluster}
namespace=$GPU_SMOKE_NAMESPACE
kube=(kubectl --context "$context" --namespace "$namespace")
"${kube[@]}" get namespace "$namespace" -o json |
  jq -e '.metadata.labels["llmcp.io/gpu-smoke"] == "true"' >/dev/null || {
    printf 'Use a GPU test namespace labeled llmcp.io/gpu-smoke=true\n' >&2
    exit 1
  }
"${kube[@]}" get pvc "$GPU_SMOKE_CLAIM" -o json |
  jq -e '.status.phase == "Bound" and (.spec.volumeMode // "Filesystem") == "Filesystem"' >/dev/null || {
    printf 'The prepared filesystem PVC must be bound in %s\n' "$namespace" >&2
    exit 1
  }
"${kube[@]}" get nodes -l 'kubernetes.io/os=linux,kubernetes.io/arch=amd64' -o json |
  jq -e 'any(.items[]; ((.status.allocatable["nvidia.com/gpu"] // "0") | tonumber) >= 1)' >/dev/null || {
    printf 'No linux/amd64 node advertises an allocatable NVIDIA GPU\n' >&2
    exit 1
  }

work=$(mktemp -d)
pod=
forward=
cleanup() {
  local result=$?
  if [[ -n "$forward" ]]; then
    kill "$forward" 2>/dev/null || true
    wait "$forward" 2>/dev/null || true
  fi
  if [[ -n "$pod" ]]; then
    if (( result != 0 )); then
      "${kube[@]}" describe "pod/$pod" >&2 || true
      "${kube[@]}" logs "pod/$pod" -c engine --tail=100 >&2 || true
    fi
    "${kube[@]}" delete "pod/$pod" --ignore-not-found --wait=false >&2 || true
  fi
  rm -f "$work/port-forward" "$work/stream" "$work/metrics"
  rmdir "$work"
}
trap cleanup EXIT

pod=$(printf '%s\n' "$manifest" | "${kube[@]}" create -f - -o jsonpath='{.metadata.name}')
printf 'Checking %s in %s/%s on %s\n' "$GPU_SMOKE_ENGINE" "$namespace" "$pod" "$context"
"${kube[@]}" wait --for=condition=Ready "pod/$pod" --timeout=20m
"${kube[@]}" port-forward --address 127.0.0.1 "pod/$pod" :8000 >"$work/port-forward" 2>&1 &
forward=$!
local_port=
for ((attempt=0; attempt<30; attempt++)); do
  local_port=$(sed -nE 's/^Forwarding from 127\.0\.0\.1:([0-9]+) .*/\1/p' "$work/port-forward")
  [[ -n "$local_port" ]] && break
  kill -0 "$forward" 2>/dev/null || break
  sleep 1
done
if [[ -z "$local_port" ]]; then
  sed -n '1,20p' "$work/port-forward" >&2
  exit 1
fi

url="http://127.0.0.1:$local_port"
request='{"model":"llmcp-gpu-smoke","messages":[{"role":"user","content":"Say hello in one sentence."}],"max_tokens":16,"temperature":0}'
curl -fsS --max-time 15 "$url/v1/models" |
  jq -e 'any(.data[]; .id == "llmcp-gpu-smoke")' >/dev/null
curl -fsS --max-time 60 -H 'content-type: application/json' --data "$request" "$url/v1/chat/completions" |
  jq -e '.model == "llmcp-gpu-smoke" and (.choices | length) > 0 and .usage.completion_tokens > 0' >/dev/null
streaming=$(jq -c '. + {stream: true, stream_options: {include_usage: true}}' <<<"$request")
curl -fsS --max-time 60 -H 'content-type: application/json' --data "$streaming" "$url/v1/chat/completions" |
  tr -d '\r' >"$work/stream"
grep -Fxq 'data: [DONE]' "$work/stream"
sed -n '/^data: {/s/^data: //p' "$work/stream" |
  jq -se 'any(.[]; (.usage.completion_tokens // 0) > 0)' >/dev/null
curl -fsS --max-time 15 "$url/metrics" >"$work/metrics"
grep -Eq "^${GPU_SMOKE_ENGINE}[:_]" "$work/metrics"

"${kube[@]}" get "pod/$pod" -o json |
  jq -er --arg revision "$GPU_SMOKE_MODEL_REVISION" '
    {node: .spec.nodeName, imageID: .status.containerStatuses[0].imageID,
     modelRevision: .metadata.annotations["llmcp.io/smoke-model-revision"]}
    | select((.node // "") != "" and (.imageID // "") != "" and .modelRevision == $revision)'
printf 'PASS %s model listing, chat, SSE usage, and native metrics\n' "$GPU_SMOKE_ENGINE"
