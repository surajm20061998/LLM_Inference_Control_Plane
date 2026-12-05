# Low-traffic internal assistant on Kind

An employee asks an internal IT assistant how to get VPN access. Requests arrive sporadically, so the platform team keeps the Service address available and releases the model's serving pod during quiet periods. A small activator pod stays running. The first request after idle waits for the model to load. Follow-up requests can use the same ready pod.

The fixture serves Qwen3 0.6B Q4_K_M from a checksummed GGUF in an OCI model image. The pinned llama.cpp `server-b10731` runs one slot on CPU. The assistant receives a fictional help-desk policy in its system prompt. [ModelDeployment fixture](../config/samples/internal_assistant.yaml)

## Measured on Kind

Five cold/warm pairs ran on single-node ARM64 Kind with Kubernetes 1.35.8. The engine requested one CPU and 1 GiB and had a two-CPU, 2 GiB limit. All ten requests returned HTTP 200 and ended with `[DONE]`. Each answer streamed 28 text frames, with a median of about 0.28 seconds from first text to completion in both paths.

| Client timing | Cold from zero, median (range) | Warm follow-up, median (range) |
| --- | ---: | ---: |
| First visible text | 7.27 s (7.08–7.99 s) | 0.312 s (0.310–0.313 s) |
| Full response through `[DONE]` | 7.56 s (7.36–8.27 s) | 0.594 s (0.590–0.607 s) |
| Activator queue | 6.95 s (6.74–7.67 s) | No queue entry |

![Cold and warm reply timelines. Median first text arrived at 7.27 seconds and 0.312 seconds respectively.](assets/assistant-demo-latency.svg)

From the end of the warm reply to physical zero, the median was **16.79 seconds** (16.73–17.00 seconds) with a configured 15-second idle window. The next cold request started a fresh engine Pod. The controller, activator, and shim ran in locally built Linux images from `ccd137a`. [Timing samples and captured answer](demo-internal-assistant-evidence.json)

The model answered “IT Service Desk,” “IT Manager,” and “within one business day after approval” in every stream. The supplied policy names the employee's own manager and the **Access Requests** menu. The generated answer assigned approval to the wrong role and omitted the menu.

## Measurement method

Each pair begins with the ModelDeployment `Dormant`, the serving Deployment's desired replicas at zero, and no engine Pod remaining. Send one chat request and repeat the same request immediately on the same ready Pod. Then wait for the next physical zero. Use the public Service for both requests and read the authenticated activator metrics separately.

- **First visible text** starts when the client sends the request and ends at the first SSE frame containing answer text. It includes the queue and inference time.
- **Activator wait** comes from the change in the activator's cold-request histogram. The warm request must leave that histogram unchanged.
- **Streaming** is verified with timestamps for each text frame and the final `[DONE]` marker. Role-only events and reported token usage are recorded separately.
- **Return to zero** starts at the warm stream's `[DONE]` and ends at the first poll confirming `Dormant` and no serving Pod. Polling includes a 250 ms delay between Kubernetes API requests.

The test requests a fresh prompt evaluation with `cache_prompt: false` and disables model thinking through the chat template. Cold samples use a new engine Pod and cached local image layers. The experiment covers one request at a time with one small model. [llama.cpp server options](https://github.com/ggml-org/llama.cpp/blob/b10731/tools/server/README.md)

## Run it again

Use a disposable Kind cluster and a separate kubeconfig. Build and load the three control-plane images, the CPU engine, and the GGUF model image into the Kind node.

```bash
demo_dir=$(mktemp -d)
export KUBECONFIG="$demo_dir/kubeconfig"
demo_cluster=llmcp-activation-assistant
demo_context="kind-$demo_cluster"
demo_namespace=llmcp-assistant-demo
engine_image=ghcr.io/ggml-org/llama.cpp:server-b10731
model_image=localhost:5001/llmcp-model:qwen3-0.6b-q4km

kind create cluster --name "$demo_cluster" --image kindest/node:v1.35.8
docker build -t llmcp-assistant-manager:demo .
docker build -f Dockerfile.activator -t llmcp-assistant-activator:demo .
docker build -f Dockerfile.shim -t llmcp-assistant-shim:demo .
docker pull "$engine_image"
make model-download MODEL_CACHE="$demo_dir/weights"
mkdir "$demo_dir/model"
cp "$demo_dir/weights/Qwen3-0.6B-Q4_K_M.gguf" "$demo_dir/model/model.gguf"
docker build -f Dockerfile.model -t "$model_image" "$demo_dir/model"

kind load docker-image --name "$demo_cluster" llmcp-assistant-manager:demo \
  llmcp-assistant-activator:demo llmcp-assistant-shim:demo "$model_image" "$engine_image"
```

If the cached engine's image index points to unavailable layers for another architecture, export just the Kind node's platform and import that archive into the dedicated node. The example uses `linux/arm64`.

```bash
docker image save --platform linux/arm64 -o "$demo_dir/assistant-images.tar" \
  llmcp-assistant-manager:demo llmcp-assistant-activator:demo llmcp-assistant-shim:demo \
  "$model_image" "$engine_image"
docker exec --privileged -i "$demo_cluster-control-plane" ctr --namespace k8s.io images import \
  --platform linux/arm64 --digests --snapshotter=overlayfs - < "$demo_dir/assistant-images.tar"
```

Install the controller and give its service account access to just the demo Secret. Reconcile the fixture and run one cold request and one warm request per pair.

```bash
make kustomize
repo_root=$PWD
cp -R config "$demo_dir/config"
(cd "$demo_dir/config/manager" && "$repo_root/bin/kustomize" edit set image controller=llmcp-assistant-manager:demo)
bin/kustomize build "$demo_dir/config/default" | kubectl --context "$demo_context" apply -f -
kubectl --context "$demo_context" -n llmcp-system rollout status deploy/llmcp-controller-manager --timeout=120s
kubectl --context "$demo_context" create namespace "$demo_namespace"
kubectl --context "$demo_context" -n "$demo_namespace" create secret generic activation-control \
  --from-literal="token=$(openssl rand -hex 32)"
kubectl --context "$demo_context" -n "$demo_namespace" create role activation-control \
  --verb=get --resource=secrets --resource-name=activation-control
kubectl --context "$demo_context" -n "$demo_namespace" create rolebinding activation-control \
  --role=activation-control --serviceaccount=llmcp-system:llmcp-controller-manager
kubectl --context "$demo_context" -n "$demo_namespace" apply -f config/samples/internal_assistant.yaml
kubectl --context "$demo_context" -n "$demo_namespace" wait --for=condition=Ready \
  modeldeployment/internal-assistant --timeout=120s

python3 hack/verify/assistant-demo.py --context "$demo_context" --namespace "$demo_namespace" \
  --pairs 5 --output "$demo_dir/results.json"
```

To show it live, open separate terminals with the demo kubeconfig, context, and namespace variables from the setup. Watch the ModelDeployment phase and the real Pods. Forward `svc/internal-assistant` to `localhost:8080`. From the repository root, send the recorded request with `curl -N` while the Deployment is dormant, then repeat it immediately while the pod is warm.

```bash
kubectl --context "$demo_context" -n "$demo_namespace" get modeldeployment internal-assistant -w \
  -o custom-columns=ACTIVATION:.status.activation.phase,AWAKE_BUDGET:.spec.replicas,READY:.status.readyReplicas
kubectl --context "$demo_context" -n "$demo_namespace" get pods -w
kubectl --context "$demo_context" -n "$demo_namespace" port-forward svc/internal-assistant 8080:8080
jq '.request' docs/demo-internal-assistant-evidence.json | curl -sSN \
  -H 'Content-Type: application/json' --data-binary @- localhost:8080/v1/chat/completions
```

When finished, delete the dedicated demo cluster with `kind delete cluster --name "$demo_cluster" --kubeconfig "$KUBECONFIG"`.
