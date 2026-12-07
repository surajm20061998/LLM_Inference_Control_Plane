# LLM Inference Control Plane user manual

LLMCP operates model serving on Kubernetes. Submit a `ModelDeployment`, let the controller create and maintain the serving workloads, and call the model through an OpenAI-compatible endpoint. llama.cpp is the supported inference engine. A deterministic fake engine is available for trying the control plane without downloading weights.

| I want to… | Interface |
| --- | --- |
| Start the local stack | `make kind-up` and `make dev-deploy` |
| See rollout, latency, and SLO dashboards | `make monitoring-install` and `make grafana` |
| Query metrics and inspect scrape targets | `make prometheus` |
| Deploy, inspect, scale, approve, or abort a release | `kubectl` against `ModelDeployment`, abbreviated `md` |
| Send prompts from a script or application | HTTP `/v1/chat/completions` on the model endpoint |
| Chat from a browser | The optional Web UI from the llama.cpp engine |
| List available Make commands | `make help` |

Management runs through the Kubernetes API. Grafana and Prometheus provide the monitoring UIs. `make build` produces the controller process for maintainers. The examples below use a disposable CPU-only Kind stack.

[Start locally](#1-start-the-local-stack) · [Send requests](#2-send-inference-requests) · [Open the UIs](#3-open-grafana-and-prometheus) · [Run a real model](#4-run-a-real-model-on-cpu) · [Scale and roll out](#5-scale-and-roll-out) · [Customer demos](#6-run-the-customer-demos) · [Troubleshoot](#7-troubleshoot) · [Clean up](#8-stop-or-remove-the-local-stack) · [Command reference](#9-command-reference)

## 1. Start the local stack

Start Docker. Install `kind`, `kubectl`, GNU Make, Go 1.26 or higher, `curl`, and `jq`. The monitoring stack also needs Helm. Customer measurement scripts need Python 3. For the basic three-node cluster, allow about four CPU cores and 6 GiB of Docker memory. The preflight also checks free disk. Real-model and monitoring workloads can require more capacity. [Quick start](../README.md#five-minute-quick-start) · [Preflight script](../hack/preflight.sh)

For a fresh checkout, clone the repository. If you already have a checkout, start from its root.

```bash
git clone https://github.com/surajm20061998/LLM_Inference_Control_Plane.git
cd LLM_Inference_Control_Plane
```

Use a separate kubeconfig for the local stack. The `kind export` step makes an existing `llmcp` cluster available in that file.

```bash
export KUBECONFIG="$PWD/.build/user-manual/kubeconfig"
mkdir -p "$(dirname "$KUBECONFIG")"

if kind get clusters | grep -Fxq llmcp; then
  kind export kubeconfig --name llmcp --kubeconfig "$KUBECONFIG"
  kubectl config use-context kind-llmcp
else
  make preflight CLUSTER_NAME=llmcp
fi

make kind-up CLUSTER_NAME=llmcp
kubectl config use-context kind-llmcp
kubectl get nodes
make dev-deploy
```

`kind-up` connects Kind to the local image registry on port 5001. `dev-deploy` builds the controller, shim, fake engine, and placeholder model images, installs the CRDs, and waits for the controller. It also sets the controller image in the checkout's Kustomize file. **Repeat the `KUBECONFIG` export from the repository root in each new terminal used for this walkthrough.** [Makefile](../Makefile) · [Kind configuration](../hack/kind-config.yaml)

Create the starter in its own namespace. It runs two replicas and serves the alias `demo-model`.

```bash
kubectl create namespace llmcp-demo --dry-run=client -o yaml | kubectl apply -f -
kubectl -n llmcp-demo apply -f config/samples/inference_v1alpha1_modeldeployment.yaml
kubectl -n llmcp-demo wait md/demo --for=condition=Ready --timeout=5m
kubectl -n llmcp-demo get md,deploy,pods,svc
kubectl -n llmcp-demo get md/demo -o jsonpath='{.status.endpoint}{"\n"}'
```

The `Ready` condition and serving Service are the first things to check. The endpoint in status is the base URL for clients inside the cluster. [Starter manifest](../config/samples/inference_v1alpha1_modeldeployment.yaml)

## 2. Send inference requests

Forward the starter Service in a dedicated terminal. Host port `18080` avoids Kind's reserved `8080`. Keep the forward running while calling the API and stop it with `Ctrl+C`.

```bash
export KUBECONFIG="$PWD/.build/user-manual/kubeconfig"
kubectl -n llmcp-demo port-forward svc/demo 18080:8080
```

In another terminal, list aliases, send a regular JSON request, and stream a response. An OpenAI-compatible client can use `http://127.0.0.1:18080/v1` as its base URL and the listed alias as its model.

```bash
export BASE=http://127.0.0.1:18080
curl -fsS "$BASE/v1/models" | jq -r '.data[].id'

curl -fsS "$BASE/v1/chat/completions" \
  -H 'Content-Type: application/json' \
  -d '{"model":"demo-model","max_tokens":32,"messages":[{"role":"user","content":"What does a Kubernetes operator do?"}]}' | jq .

curl -fsSN "$BASE/v1/chat/completions" \
  -H 'Content-Type: application/json' \
  -d '{"model":"demo-model","stream":true,"max_tokens":32,"messages":[{"role":"user","content":"What does a Kubernetes operator do?"}]}'
```

`-N` disables curl output buffering so you can see SSE events as they arrive. The fake engine emits fixture data. Switch to the real model for generated answers. If your serving deployment requires an API key, supply the configured credential in `Authorization: Bearer …`. [Shim implementation](../cmd/shim/proxy.go) · [API reference](api.md)

To make a call from inside Kubernetes, use the Service DNS name. This command creates a short-lived client Pod.

```bash
kubectl -n llmcp-demo run llmcp-client --rm -i --restart=Never \
  --image=curlimages/curl:8.11.1 -- \
  curl -fsSN -H 'Content-Type: application/json' \
    -d '{"model":"demo-model","stream":true,"messages":[{"role":"user","content":"Hello"}]}' \
    http://demo.llmcp-demo.svc:8080/v1/chat/completions
```

A Service port-forward selects one backing Pod. Exercise replica-based routing through the in-cluster Service and request-weighted routing through the configured Gateway hostname and listener. [In-cluster load script](../hack/load/run-load.sh) · [Gateway runbook](gateway-routing.md)

## 3. Open Grafana and Prometheus

Install the bundled local monitoring stack once on `kind-llmcp`. Helm installs kube-prometheus-stack in the `monitoring` namespace, and the Make target configures scraping for the controller.

```bash
export KUBECONFIG="$PWD/.build/user-manual/kubeconfig"
kubectl config current-context
make monitoring-install
kubectl -n monitoring get pods
```

Start one port-forward per terminal. Export the same `KUBECONFIG` in both terminals.

| Command | Open | What to do |
| --- | --- | --- |
| `make grafana` | [Grafana on localhost:3000](http://localhost:3000) | Sign in with `admin` / `admin` for this local stack. If Grafana prompts for a new password, **Skip** continues the disposable demo. Open **Dashboards → LLM Inference**. |
| `make prometheus` | [Prometheus on localhost:9091](http://localhost:9091) | Run PromQL or open **Status → Target health** to check scrape health. |

The credentials are for the local demo. Both forwards bind locally by default. To use different host ports, run the corresponding `kubectl` forward directly. [Monitoring values](../hack/values/kube-prometheus-stack.yaml)

```bash
# Alternatives for the default monitoring release, one per terminal.
kubectl -n monitoring port-forward svc/kps-grafana 13000:80
kubectl -n monitoring port-forward svc/kps-kube-prometheus-stack-prometheus 19091:9090
```

| Grafana dashboard | Use it to see |
| --- | --- |
| **LLMCP — Control Plane** | Reconciliation, deployment phases, and operator activity. |
| **LLMCP — Canary** | Traffic weights, primary versus candidate behavior, and rollout events. |
| **LLMCP — Inference SLO** | TTFT, availability objectives, burn rates, and no-traffic signals for configured SLOs. |

Choose the matching namespace and ModelDeployment on workload dashboards. The starter and Qwen3 samples both get a `PrometheusRule` with default SLOs. For the rate query below, wait for the shim target to be **Up**, send several streaming requests, and allow at least two scrapes within the query window. Local scrapes run every 15 seconds by default. [Dashboard definitions](../internal/observability/dashboards) · [SLO runbook](slo.md)

### Grafana Inference SLO example

![Live Grafana Inference SLO dashboard for llmcp-demo/qwen3, with 100 percent availability and a red time-to-first-token SLI](assets/kind-grafana-slo.jpg)

This Kind run shows why the dashboard tracks availability and time to first token (TTFT) separately. Requests succeeded, while some streams missed the configured TTFT threshold.

### Prometheus target health example

![Live Prometheus target health filtered to qwen3, with three of three targets up in each of the two scrape pools](assets/kind-prometheus-targets.jpg)

Filter by `qwen3` under **Status → Target health**. Each serving replica contributes a shim target on port `9090` and a native llama.cpp target on port `8000`. Both pools report `3 / 3 up` for this sample.

In Prometheus, query admitted requests per second by variant. Change both labels for your workload.

```promql
sum by (variant) (
  rate(llmcp_inference_requests_started_total{namespace="llmcp-demo",model_deployment="demo"}[2m])
)
```

Or query from the terminal while `make prometheus` runs.

```bash
curl -fsSG http://127.0.0.1:9091/api/v1/query \
  --data-urlencode 'query=sum by (variant) (rate(llmcp_inference_requests_started_total{namespace="llmcp-demo",model_deployment="demo"}[2m]))' | jq '.data.result'
```

`localhost:9091` is the workstation URL. The stock examples that query Prometheus from the controller use `http://prometheus-operated.monitoring.svc:9090`. Secured deployments can configure TLS and credentials through the resource fields with a scoped Secret grant. [Metrics contract](metrics.md) · [Secured Prometheus runbook](prometheus-auth.md)

## 4. Run a real model on CPU

`make model-image-real` downloads roughly 400 MB of Qwen3 0.6B GGUF weights, verifies the checksum, and publishes the model image to the local registry. The sample starts three CPU replicas. Run real-model samples one at a time on a laptop. [Qwen3 sample](../config/samples/qwen3_llamacpp.yaml)

```bash
make model-image-real
kubectl -n llmcp-demo apply -f config/samples/qwen3_llamacpp.yaml
kubectl -n llmcp-demo wait md/qwen3 --for=condition=Ready --timeout=5m
kubectl -n llmcp-demo port-forward svc/qwen3 18081:8080
```

With the forward running, open [llama.cpp chat on localhost:18081](http://localhost:18081/). Enter `What is 2 + 2? Answer with just the number. /no_think` and click **Send**. Expect a reply of `4`. The default engine image includes the llama.cpp Web UI, served through the inference shim. With a custom engine image, Web UI availability depends on the build and flags. [Pinned llama.cpp server documentation](https://github.com/ggml-org/llama.cpp/blob/b10731/tools/server/README.md)

![Live llama.cpp Web UI showing Qwen3 0.6B replying with 4 to the manual’s arithmetic prompt](assets/kind-llamacpp-chat.jpg)

For the same model over the API, use the `qwen3-0.6b` alias.

```bash
curl -fsSN http://127.0.0.1:18081/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen3-0.6b","stream":true,"max_tokens":128,"messages":[{"role":"user","content":"List the numbers from 1 through 10, separated by commas. /no_think"}]}'
```

Look for answer text in the `delta.content` events and `data: [DONE]` at the end. `/no_think` tells this Qwen3 sample to skip extended reasoning, which can otherwise consume the smoke test's output budget before the answer begins.

### Bring your own model

Copy the sample to `my-model.yaml`, give the resource a unique name, and set `spec.model.name` to the client alias. Choose one `spec.model.source` and size `spec.engine.resources` for the model. Validate the edited manifest against the installed CRD before applying it.

```bash
cp config/samples/qwen3_llamacpp.yaml my-model.yaml
kubectl explain modeldeployment.spec.model.source --recursive
kubectl explain modeldeployment.spec.engine --recursive
# Edit my-model.yaml before applying it.
kubectl -n llmcp-demo apply --dry-run=server -f my-model.yaml
kubectl -n llmcp-demo apply -f my-model.yaml
```

To package your own GGUF, replace the file path below and use the chosen image tag and `/weights/model.gguf` in `spec.model.source.image`.

```bash
make model-image MODEL_FILE=/absolute/path/to/model.gguf \
  MODEL_IMG=localhost:5001/llmcp-model:my-model-v1
```

Other source choices are per-pod Hugging Face download, pinned Hub artifacts staged on a PVC, and a read-only mount of a prepopulated PVC. vLLM and SGLang have separate GPU conformance probes. The user-facing deployment path documented here uses llama.cpp. [API reference](api.md) · [Hugging Face sample](../config/samples/qwen3_huggingface.yaml) · [Persistent Hub staging](hub-cache.md) · [GPU conformance](gpu-runtime.md)

## 5. Scale and roll out

### Manual scaling and load

For the starter with manual replica ownership, scale the custom resource. The controller updates its owned Deployment.

```bash
kubectl -n llmcp-demo scale md/demo --replicas=3
kubectl -n llmcp-demo rollout status deploy/demo-primary --timeout=5m
kubectl -n llmcp-demo get md/demo
```

Use the in-cluster load Job to send streaming requests through the regular Service. It reads the model alias and port from the resource. By default the task waits for the Job to finish and disables HTTP keep-alive so each connection can be routed independently.

```bash
make loadgen-image
make load MD=demo NAMESPACE=llmcp-demo DURATION=2m CONCURRENCY=4 TOKENS=32
```

For built-in scaling, install monitoring and prepare the real model and load generator images first. On a small cluster, delete the earlier `qwen3` sample from `llmcp-demo` before starting to free CPU capacity.

```bash
kubectl -n llmcp-demo apply -f config/samples/autoscaling_qwen3.yaml
kubectl -n llmcp-demo wait md/qwen3-auto --for=condition=Ready --timeout=5m
make load MD=qwen3-auto NAMESPACE=llmcp-demo CONCURRENCY=24 DURATION=10m
```

Watch replica counts in a separate terminal.

```bash
kubectl -n llmcp-demo get md/qwen3-auto -w -o custom-columns=\
'TARGET:.spec.replicas,READY:.status.readyReplicas,METRIC:.status.autoscaling.currentMetricPerPod,MESSAGE:.status.autoscaling.message'
```

Use one scaling owner. `Builtin` updates the awake replica budget from Prometheus signals. `External` lets a scaler such as an HPA use the `/scale` subresource. Request activation can take the actual workload to zero while keeping a positive awake budget and a listener available to clients. [Autoscaling sample](../config/samples/autoscaling_qwen3.yaml) · [Scale-to-zero runbook](activation.md)

### Change a revision and watch a rollout

Edit your ModelDeployment manifest in version control and reapply it. A revision-changing model or engine setting starts a rollout according to the configured strategy. The basic sample uses `RollingUpdate`.

```bash
kubectl -n llmcp-demo diff -f my-model.yaml
kubectl -n llmcp-demo apply -f my-model.yaml
kubectl -n llmcp-demo get md -w
```

`kubectl diff` exits with code 1 when it finds changes. Keep the custom resource as the source of truth for the owned Deployment. To start with the real replica-based canary sample, prepare the model image and monitoring first, then apply the sample and wait for the stable revision. Use the dedicated Gateway demo in the next section to measure the 25/50/75 request split with a fixed one-Pod canary.

```bash
kubectl -n llmcp-demo apply -f config/samples/canary_qwen3.yaml
kubectl -n llmcp-demo wait md/qwen3-canary --for=condition=Ready --timeout=5m
```

The first apply creates a stable revision. A later workload change creates its candidate. Change the variables below for your own deployment.

```bash
export NS=llmcp-demo
export MD=qwen3-canary
kubectl -n "$NS" get "md/$MD" -o json | jq '.status.canary'
kubectl -n "$NS" get "md/$MD" -o json | jq '.status.rolloutReports // []'
kubectl -n "$NS" get deploy,pods,controllerrevision -l "llmcp.io/model-deployment=$MD"
```

`desiredWeight` is the requested rung. `currentWeight` reflects the effective replica share or acknowledged Gateway weight. `observedWeight` is measured from admitted-request rates when available. Replica-based routing distributes connections through the Service. Gateway routing sets HTTP request weights independently of replica counts. `rolloutReports` records decisions and outcomes when a required quality gate is evaluated. [Canary sample](../config/samples/canary_qwen3.yaml) · [Gateway status](gateway-routing.md#observe-a-rung-or-handoff) · [Quality reports](quality-gates.md#read-the-decision)

Set `spec.rollout.canary.requireApproval: true` in your manifest to require manual approval after the final rung. When the canary asks for approval, run the promote command. To abort an in-flight canary and roll back, run the abort command instead.

```bash
kubectl -n "$NS" annotate "md/$MD" llmcp.io/promote=true --overwrite
```

```bash
kubectl -n "$NS" annotate "md/$MD" llmcp.io/abort=true --overwrite
```

After rollback, compare the primary revision with the last good revision and check that the candidate Deployment was removed. The spec can still describe the failed revision. Apply a corrected manifest to start a new revision.

```bash
kubectl -n "$NS" get "md/$MD" -o json | \
  jq '.status | {phase, stableRevision, lastGoodRevision, failedRevision: .canary.failedRevision}'
kubectl -n "$NS" get deploy "$MD-primary" -o jsonpath='{.spec.template.metadata.labels.llmcp\.io/revision}{"\n"}'
kubectl -n "$NS" get deploy "$MD-canary" --ignore-not-found
kubectl -n "$NS" get events --field-selector "involvedObject.name=$MD" --sort-by=.lastTimestamp
```

## 6. Run the customer demos

Use the dedicated clusters and prerequisites in each runbook before running the listed command. The scripts can create temporary workloads, routing, evaluation, and monitoring resources.

| Scenario | Entry point | What it shows |
| --- | --- | --- |
| Low-traffic internal assistant | `python3 hack/verify/assistant-demo.py --context "$demo_context" --namespace "$demo_namespace" --pairs 5 --output "$demo_dir/results.json"` | Cold and warm streaming requests, idle shutdown, and recorded timings. [Assistant demo](demo-internal-assistant.md) |
| CPU canary with one candidate Pod | `python3 hack/verify/cpu-canary-demo.py --context "$demo_context" --output "$demo_dir/results.json"` | Real llama.cpp 25/50/75 request weighting and automatic rollback after a candidate regression. [CPU canary demo](demo-cpu-canary.md) |
| Gateway rollback and promotion | `bash hack/verify/gateway-routing.sh` and `bash hack/verify/gateway-routing.sh --promotion` | Weighted HTTP/1.1 and HTTP/2 traffic, automatic rollback, and a controller restart during promotion. [Gateway runbook](gateway-routing.md#reproduce-the-kind-run) |
| Gateway listener and handoff failures | `bash hack/verify/gateway-routing.sh --failure-paths` | Cross-namespace listener denial and recovery, Pod quota exhaustion, and a restart during the handoff back to primary. [Gateway failure rehearsal](gateway-routing.md#rehearse-listener-and-handoff-failures) |
| Installed controller upgrade | `bash hack/verify/kind-upgrade.sh` | Upgrade with existing revisions and an active canary, then recover to the last good revision. [Kind upgrade rehearsal](kind-upgrade.md) |
| Operational regression | `make e2e-chainsaw SUITE=04-canary-rollback` | A deterministic slow candidate triggers rollback with Prometheus evidence. This fixture needs the development images, monitoring, and `make loadgen-image`. [Guided demo](demo.md) |
| Candidate quality gate | `bash hack/verify/quality-gate.sh` | A candidate can return HTTP success and still fail the required dataset score. [Quality runbook](quality-gates.md#reproduce-the-kind-test) |
| Controller-owned evaluation | `bash hack/verify/evaluation-jobs.sh` | A pinned evaluator Job scores a candidate before promotion. [Evaluator Jobs runbook](evaluation-jobs.md#run-the-kind-fixture) |
| Shared model and evaluator storage | `bash hack/verify/shared-storage.sh` | Two Kind workers mount a shared model and Hub cache, and an evaluator reads its dataset from a PVC. [Shared storage rehearsal](shared-storage.md) |
| Shadow evaluation | `bash hack/verify/shadow-evaluation.sh` | Opt-in Gateway mirroring at zero live candidate weight, with separate evaluation evidence. [Shadow runbook](shadow-evaluation.md#reproduce-the-kind-check) |
| Request activation | `make e2e-scale-zero` and `bash hack/verify/activation-gateway.sh` | Bounded cold requests and scale-to-zero through the Service and Gateway. [Activation runbook](activation.md#reproduce-the-kind-checks) |

Prometheus can catch operational regressions such as latency or errors. A required evaluator gate checks the examples and scoring criteria you configure. Choose a dataset that represents the output behavior you want to protect. [Quality gate contract](quality-gates.md) · [Evaluator contract](evaluation-jobs.md#evaluator-contract)

## 7. Troubleshoot

Start with the context, resource conditions, and the controller's logs. Substitute the namespace and name for the workload you are investigating.

```bash
export NS=llmcp-demo
export MD=demo
kubectl config current-context
kubectl -n "$NS" describe "md/$MD"
kubectl -n "$NS" get "md/$MD" -o json | jq '.status.conditions'
kubectl -n "$NS" get pods,deploy,svc,endpointslices -o wide
kubectl -n "$NS" get events --sort-by=.lastTimestamp
kubectl -n llmcp-system logs deploy/llmcp-controller-manager -c manager --tail=150
```

Check the primary's workload logs once the Deployment exists. Use the canary Deployment or a specific Pod when investigating that variant. `model-init` is present for image-based delivery.

```bash
kubectl -n "$NS" logs "deploy/$MD-primary" -c engine --tail=100
kubectl -n "$NS" logs "deploy/$MD-primary" -c shim --tail=100
kubectl -n "$NS" logs "deploy/$MD-primary" -c model-init --tail=100
```

| Symptom | What to check |
| --- | --- |
| `kubectl` cannot find `md` | Check the context and run `kubectl get crd modeldeployments.inference.llmcp.io`. Use `make dev-deploy` to install the local controller and CRDs. |
| Pod is `Pending` | `kubectl describe pod` shows scheduler events. Check CPU, memory, placement constraints, and PVC binding. |
| `ImagePullBackOff` | Check the failing image in Pod events. For real Qwen3 on local Kind, `make model-image-real` publishes the model tag the sample expects. |
| Model never becomes ready | Check init and engine logs for paths, access, load failures, and startup timeouts. On the shim serving port, `/llmcp/livez` checks the listener and `/llmcp/healthz` checks engine health. |
| Grafana shows empty graphs | Check Prometheus **Target health**, `MetricsRegistered`, and `kubectl -n "$NS" get servicemonitor`. Choose the matching workload and a time range with traffic. Check `PrometheusRule` and SLO configuration for burn-rate panels. |
| Grafana closes the forward while opening Dashboards | Check `kubectl -n monitoring describe pod -l app.kubernetes.io/name=grafana` for `OOMKilled`. Run `make monitoring-install` from the current checkout to apply the local 768 MiB limit, then restart `make grafana`. |
| Canary stays on one rung | Check `.status.canary`, request volume, and `TrafficRoutingReady` for Gateway mode. Allow time for warm-up, evidence windows, and any required approval or evaluation. |
| Forward stops after a Pod replacement | Restart the forward so `kubectl` can select an available Pod. |
| Cold request returns 429 or 503 | Check `.status.activation`, activator logs, and queue limits. The activator returns 429 for a full cold queue and 503 when a cold request reaches its deadline. |

To inspect raw metrics from one shim, forward its metrics port in one terminal and fetch it in another.

```bash
kubectl -n llmcp-demo port-forward deploy/demo-primary 19090:9090
```

```bash
curl -fsS http://127.0.0.1:19090/metrics | grep '^llmcp_' | head -30
```

## 8. Stop or remove the local stack

`Ctrl+C` stops a port-forward and leaves the processes running in Kubernetes. To delete the walkthrough's resources, delete its namespace. This removes all resources in `llmcp-demo`.

```bash
export KUBECONFIG="$PWD/.build/user-manual/kubeconfig"
kubectl config current-context
kubectl --context kind-llmcp delete namespace llmcp-demo
```

Choose the next action for your disposable local installation. Deleting the CRD deletes all ModelDeployment objects cluster-wide. Deleting the Kind cluster deletes its workloads and volumes.

| Command | Effect |
| --- | --- |
| `make monitoring-uninstall` | Uninstalls the local Prometheus and Grafana Helm release. |
| `make dev-undeploy` | Removes the development controller and LLMCP CRDs from the active context. |
| `make kind-down CLUSTER_NAME=llmcp` | Deletes the named Kind cluster and leaves the registry container running. |
| `make dev-reset CLUSTER_NAME=llmcp` | Recreates the named Kind cluster. Follow it with `make dev-deploy` to reinstall the controller. |

## 9. Command reference

Run `make help` for the current target list. Pass variables after the target, as in `make load MD=demo NAMESPACE=llmcp-demo`. The Makefile records the tool and image version pins. [Makefile](../Makefile)

| Area | Commands | Behavior |
| --- | --- | --- |
| Cluster | `make preflight`, `make kind-up`, `make e2e-up`, `make dev-deploy` | Check host resources, create local Kind and its registry, or build and deploy the stack. `e2e-up` combines those steps. Install monitoring and the load generator image separately as needed. |
| Dev images | `make controller-image`, `make shim-image`, `make fakeengine-image`, `make dev-images` | Build and push the named images. `dev-images` also builds the placeholder model. |
| Weights and load | `make model-download`, `make model-image`, `make model-image-real`, `make loadgen-image`, `make load` | Download or package weights, build the load generator image, or run a streaming load Job. For `make load`, set `MD` and optionally `NAMESPACE`, `DURATION`, `CONCURRENCY`, `TOKENS`, `KEEPALIVE`, and `WAIT`. |
| Monitoring | `make monitoring-install`, `make grafana`, `make prometheus`, `make verify-ttft`, `make monitoring-uninstall` | Install the stack, forward UIs, check the fixture's TTFT-to-duration ratio, or remove the release. [TTFT check and fixture requirements](../hack/verify/ttft-ratio.sh) |
| Controller build | `make build`, `make run`, `make docker-build`, `make docker-push`, `make docker-buildx` | Build `bin/manager`, start a local manager against your kubeconfig, or build and publish the manager image with `IMG=…`. Keep only the intended manager active during local development. |
| Kustomize delivery | `make install`, `make deploy`, `make build-installer`, `make undeploy`, `make uninstall` | Install CRDs, deploy the controller, generate `dist/install.yaml`, or remove cluster resources. The deploy and installer targets take `IMG=…`. |
| Code and tests | `make manifests`, `make generate`, `make fmt`, `make vet`, `make lint`, `make lint-fix`, `make lint-config`, `make test`, `make verify` | Regenerate API artifacts, format or lint Go, run unit and envtest checks, or run combined cluster-independent verification. |
| Docs and fixtures | `make api-docs`, `make api-docs-check`, `make docs-mermaid-check`, `make chainsaw-lint` | Regenerate or check the API reference, render README Mermaid diagrams, or validate Chainsaw fixtures. Mermaid needs Node/npm and Chromium. |
| Standard Kind E2E | `make e2e-chainsaw`, `make e2e-chainsaw SUITE=07-metric-isolation` | Run the standard suite set or one named suite. Start with the dev stack, the required images, and monitoring. [Suite directories](../test/chainsaw) |
| Special Kind E2E | `make e2e-observability-resync`, `make e2e-scale-zero` | Test optional monitoring API discovery or request activation. Resync changes monitoring CRDs and requires a disposable `kind-*observability-resync*` context. Activation requires `ACTIVATION_TEST_CONTEXT` and prepared images. |
| Scaffold Kind E2E | `make setup-test-e2e`, `make test-e2e`, `make cleanup-test-e2e` | Create, test, or delete the separate Ginkgo environment named by `KIND_CLUSTER`, default `llmcp-test-e2e`. |
| Pinned tools | `make kustomize`, `make controller-gen`, `make envtest`, `make setup-envtest`, `make golangci-lint`, `make chainsaw`, `make crd-ref-docs` | Install local tool binaries or prepare the envtest Kubernetes binaries. |

### Kubernetes schema and binary help

Use `kubectl explain` for the installed schema. The Go entry points expose their flags for local development. In normal operation Kubernetes starts the manager, and the controller configures the runtime containers.

```bash
kubectl api-resources --api-group=inference.llmcp.io
kubectl explain modeldeployment.spec --recursive
kubectl explain modeldeployment.status --recursive
go run ./cmd/main.go --help
go run ./cmd/shim --help
go run ./cmd/activator --help
go run ./cmd/shadow --help
go run ./hack/loadgen --help
```

For a direct load generator invocation, supply the target base URL and model alias. This example uses the starter port-forward and therefore measures the selected Pod.

```bash
go run ./hack/loadgen -url http://127.0.0.1:18080 -model demo-model \
  -concurrency 2 -duration 30s -tokens 32 -keepalive=false
```

### Install on a Kubernetes cluster you manage

LLMCP ships Kustomize overlays and can generate a single YAML installer. Helm installs dependencies such as kube-prometheus-stack and Envoy Gateway. For a non-Kind cluster, publish a manager image and make the runtime images pullable from the target cluster. Include the shim and any activator, shadow, stager, or model images referenced by your workloads. Select the intended kubeconfig and replace the example registry with one you control.

```bash
kubectl config current-context
manager_image=registry.example.com/team/llmcp-controller:v0.1.0
make docker-build docker-push IMG="$manager_image"
make deploy IMG="$manager_image"
kubectl -n llmcp-system rollout status deploy/llmcp-controller-manager --timeout=5m
```

For a rendered installer, run `make build-installer IMG="$manager_image"` and apply `dist/install.yaml` with `kubectl apply -f dist/install.yaml` on the chosen cluster. Both rendering paths set the manager image in the checkout's Kustomize file. Configure the runtime image references, Prometheus, and any external Gateway listener for your environment before applying workloads. [Default overlay](../config/default) · [API reference](api.md) · [Gateway setup](gateway-routing.md)
