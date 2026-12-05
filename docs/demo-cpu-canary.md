# CPU canary for an internal support assistant

A platform team increases the context window of an internal ticket-routing model from 1,024 to 1,536 tokens. It exposes the candidate at 25%, 50%, and 75% through Envoy Gateway while keeping two stable Pods and one candidate Pod. Both revisions use the real llama.cpp `server-b10731` CPU engine and the same Qwen3 0.6B Q4_K_M weights. [Demo fixture](../test/gateway/cpu-canary.yaml)

At the 75% rung, the demo reduces the candidate engine's CPU limit from one CPU to 50 millicores using the Pod `resize` subresource. The harness checks that the same engine is still ready and its restart count is unchanged. Prometheus measures time to first token from streaming support requests. The rollout fails on the first measured candidate p95 above two seconds. The controller can restore and acknowledge the stable route without an abort annotation. [In-place resource resize](https://kubernetes.io/docs/tasks/configure-pod-container/resize-container-resources/)

## Measured on Kind

| Requested candidate share | Candidate probes | Stable probes | Ready stable / candidate Pods |
| ---: | ---: | ---: | ---: |
| 25% | 32 / 128 | 96 / 128 | 2 / 1 |
| 50% | 64 / 128 | 64 / 128 | 2 / 1 |
| 75% | 96 / 128 | 32 / 128 | 2 / 1 |
| 0% after rollback | 0 / 128 | 128 / 128 | 3 / 0 |

![Envoy observed the configured candidate share at all three rungs. Candidate p95 TTFT reached 7.38 seconds against a 2-second limit and the controller restored stable-only traffic.](assets/cpu-canary-rollout.svg)

The same candidate Pod served all three rungs and remained ready with zero engine restarts after the CPU resize. Its Prometheus p95 TTFT rose from **0.74 s** to **7.38 s**. The controller rejected revision `5578f4965b` after **32.49 s** from the start of the resize, emitted `CanaryRolledBack`, and restored three ready replicas on revision `6b988c969b`. The acknowledged route sent all 128 recovery probes to stable. A streaming chat probe ended with `[DONE]`. [Captured checks, Pod identity, and final route](demo-cpu-canary-evidence.json)

Across the background traffic, 330 of 336 streaming requests ended with `[DONE]`. The sample prompt expected `Hardware`. Both captured responses returned `Access`. The configured gate evaluated operational latency.

The run used single-node ARM64 Kind 1.35.8, Envoy Gateway 1.10.0, Gateway API 1.6.1, and Prometheus 3.10.0. The controller and shim ran in locally compiled images. [Run versions and digests](demo-cpu-canary-evidence.json)

## How the demo measures exposure

- At each rung, send 128 `GET /v1/models` requests on one HTTP/1.1 connection after the route generation is acknowledged. Match the Envoy access log upstream IPs to the variant labels on the serving Pods.
- Generate separate streaming `POST /v1/chat/completions` traffic while the ladder runs. The shim's namespace- and ModelDeployment-scoped TTFT histograms feed the built-in `ttft-p95` check. Prometheus discovers the ready and warming shim endpoints through the headless metrics Service.
- After the failure, wait for the stable route to settle, the candidate Pod to disappear, and three stable replicas to be ready on the original revision. Repeat the model-list probe sample and a streaming chat request through the same Gateway.

## Run it again

Use a single-node Kind 1.35.8 cluster with an isolated kubeconfig. Prepare the CPU llama.cpp and checksummed GGUF images from the [internal assistant setup](demo-internal-assistant.md#run-it-again). Build the controller and shim under the demo tags below. The same setup describes how to import native layers if a cached multi-platform image is incomplete.

```bash
demo_dir=$(mktemp -d)
export KUBECONFIG="$demo_dir/kubeconfig"
demo_cluster=llmcp-gateway-cpu-demo
demo_context="kind-$demo_cluster"
engine=ghcr.io/ggml-org/llama.cpp:server-b10731
model=localhost:5001/llmcp-model:qwen3-0.6b-q4km

kind create cluster --name "$demo_cluster" --image kindest/node:v1.35.8
docker build -t llmcp-cpu-demo-controller:local .
docker build -f Dockerfile.shim -t llmcp-cpu-demo-shim:local .
kind load docker-image --name "$demo_cluster" llmcp-cpu-demo-controller:local \
  llmcp-cpu-demo-shim:local "$engine" "$model"

make kustomize
repo_root=$PWD
cp -R config "$demo_dir/config"
(cd "$demo_dir/config/manager" && "$repo_root/bin/kustomize" edit set image controller=llmcp-cpu-demo-controller:local)
bin/kustomize build "$demo_dir/config/default" | kubectl --context "$demo_context" apply -f -
kubectl --context "$demo_context" -n llmcp-system rollout status deploy/llmcp-controller-manager --timeout=2m

envoy_chart=oci://docker.io/envoyproxy/gateway-helm@sha256:dcb82a14c04b426615a71d97222c7edf9f5ff58b800d241e71ac5784ae6dc7b7
helm upgrade --install eg "$envoy_chart" --kube-context "$demo_context" \
  --namespace envoy-gateway-system --create-namespace --wait --timeout 5m

kubectl --context "$demo_context" create namespace llmcp-cpu-canary
kubectl --context "$demo_context" -n llmcp-cpu-canary apply -f test/gateway/cpu-canary.yaml
kubectl --context "$demo_context" -n llmcp-cpu-canary wait gateway/cpu-canary --for=condition=Programmed --timeout=3m
kubectl --context "$demo_context" -n llmcp-cpu-canary rollout status deployment/cpu-canary-prometheus --timeout=3m
kubectl --context "$demo_context" -n llmcp-cpu-canary wait modeldeployment/cpu-canary --for=condition=Ready --timeout=3m
python3 hack/verify/cpu-canary-demo.py --context "$demo_context" --output "$demo_dir/results.json"
```

To replay, recreate the fixture on the dedicated cluster so it starts with the original stable configuration. When finished, remove the cluster with `kind delete cluster --name "$demo_cluster" --kubeconfig "$KUBECONFIG"`.
