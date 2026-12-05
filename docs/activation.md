# Scale to zero between requests

Enable activation to keep the serving URL available when the model has zero replicas. The always-on activator queues the first request and reports demand to the controller. The controller warms the backend and opens admission after the serving Service responds to its health probe. Cold request waiting is measured separately from inference through the shim.

## Enable activation

Build and publish the activator image with `Dockerfile.activator`. Set a positive awake replica budget and give the activator a named control credential in the ModelDeployment namespace.

```yaml
spec:
  replicas: 1
  serving:
    activation:
      image: registry.example/llmcp-activator:release
      tokenSecretRef:
        name: activation-control
        key: token
      idleTimeout: 5m
      waitTimeout: 90s
      maxPending: 32
      maxRequestBytes: 262144
      maxBufferedBytes: 4194304
```

Pin the image by digest for deployment. Generate a random bearer token of at least 32 bytes and put it in the named Secret. Grant the controller `get` on that one Secret using a namespace Role and RoleBinding, following the [scoped Secret access example](prometheus-auth.md#grant-read-access). The activator mounts the token and reads it on each management request.

The activator's private control port requires the bearer token and a NetworkPolicy selects the manager Pods in the controller namespace. Use a CNI that enforces NetworkPolicy. The production Service and the Gateway's weighted backends pass through the activator. The Gateway must support the HTTPRoute request timeout field. The controller disables that timeout for activated routes so the cold queue's deadline and SSE lifecycle can apply. [Gateway API request timeouts](https://gateway-api.sigs.k8s.io/guides/user-guides/http-timeouts/)

Reserve the controller-created backend Services for internal forwarding. When enabling activation for an existing workload, drain connections that entered through the old direct serving path before relying on automatic scale-down. The activator measures the requests that pass through it.

An external HPA targeting the ModelDeployment, its serving Deployments, or the activator prevents it from entering zero. Remove that HPA before relying on activation. The built-in autoscaler can adjust the awake budget after activation reaches `Active` and keeps its minimum of at least one replica. [Ownership decision](adr/0009-native-activation.md)

## Lifecycle and limits

| Phase | Behavior |
| --- | --- |
| Dormant | The workload is scaled to zero. The activator can accept a bounded queue. |
| Activating | Fresh demand wakes the configured replica budget. Status reports the readiness deadline. |
| Active | The gate forwards client requests. A paused canary or capacity handoff keeps its serving floor. |
| Draining | The controller verifies that the closed gate has no pending or in-flight requests before committing zero. |

A new deployment starts dormant and waits for its first request before allocating model replicas. Enabling activation on an already serving deployment holds its existing capacity during the routing change.

A stale demand observation keeps the existing serving capacity. Client cancellation releases a queued request. The activator returns HTTP 429 with `Retry-After` when capacity is full and 503 when a cold request reaches its deadline. Oversized bodies receive 413. Each admitted request is forwarded once, and SSE is flushed as it arrives. Set client deadlines beyond `waitTimeout` when callers should receive the activator's timeout response. The in-memory queue is lost if the activator Pod crashes. On graceful shutdown, the activator gives active streams up to 20 seconds to finish.

The authenticated control endpoint exports `llmcp_activation_queue_wait_seconds` for cold requests that reached a backend and `llmcp_activation_requests_total` for the forwarding, overflow, and timeout outcomes. These observations are separate from the shim's warm inference TTFT and production request totals. To scrape the activator from Prometheus, grant its Pods control-port access and supply the scoped bearer credential.

## Disable activation before downgrading

Settle any canary or capacity handoff, then stop admitting new traffic and let active requests finish. Remove `spec.serving.activation` while preserving the positive replica budget. Wait for `.status.activation` to clear, verify the desired serving pods are ready, and send a request through the original Service or Gateway before resuming traffic. The controller removes the activator's owned resources and preserves the named Secret. If the deployment was dormant, allow time for the model to load before resuming traffic or downgrading the controller.

## Reproduce the Kind checks

Use a dedicated cluster named `llmcp-activation-check`. The `14-scale-zero` Chainsaw suite creates its own fixture namespace, named credential and access grant. It exercises cancellation, concurrent cold requests, bounded overload, long-running SSE, stale demand, controller and activator restarts, quota, image, and PVC failures, and restoration of direct serving after activation is disabled.

```bash
activation_workspace=$(mktemp -d)
export KUBECONFIG="$activation_workspace/kubeconfig"
export ACTIVATION_TEST_CONTEXT=kind-llmcp-activation-check
kind create cluster --name llmcp-activation-check --image kindest/node:v1.35.8
controller_image=llmcp-activation-controller:verify
docker build -t "$controller_image" .
docker build -t llmcp-activator:verify -f Dockerfile.activator .
docker build -t localhost:5001/llmcp-fakeengine:dev -f Dockerfile.fakeengine .
docker build -t llmcp-quality-shim:verify -f Dockerfile.shim .
fixture_model="$activation_workspace/model"
mkdir "$fixture_model"
printf 'placeholder for deterministic test engine\n' > "$fixture_model/model.gguf"
docker build -f Dockerfile.model -t llmcp-quality-model:verify "$fixture_model"
kind load docker-image --name llmcp-activation-check "$controller_image" llmcp-activator:verify \
  localhost:5001/llmcp-fakeengine:dev llmcp-quality-shim:verify llmcp-quality-model:verify
make install deploy IMG="$controller_image"
kubectl --context "$ACTIVATION_TEST_CONTEXT" -n llmcp-system \
  rollout status deployment/llmcp-controller-manager --timeout=3m

export ACTIVATION_TEST_EVIDENCE="$activation_workspace/service"
make e2e-scale-zero
```

Install the pinned Envoy Gateway chart from the [Gateway runbook](gateway-routing.md#reproduce-the-kind-run) to run the separate weighted routing check. The fixture uses the same controller and model images.

```bash
export ACTIVATION_GATEWAY_EVIDENCE="$activation_workspace/gateway"
bash hack/verify/activation-gateway.sh
```

The captured run used Kubernetes 1.35.8, Gateway API 1.6.1, and Envoy Gateway 1.10.0. The timing and failure measurements use a deterministic engine on isolated Kind. [Captured run](activation-evidence.json)
