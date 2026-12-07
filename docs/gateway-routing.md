# Request-weighted canary routing

Gateway mode controls exposure through a Gateway API v1 `HTTPRoute`. Set a canary ladder and a fixed candidate count to vary client exposure without changing the candidate's capacity. The controller creates two variant-specific ClusterIP Services and an HTTPRoute in the ModelDeployment namespace. The platform team supplies the Gateway, listeners, certificates, and access controls. For a Gateway in another namespace, its listener must allow routes from the ModelDeployment namespace. [Cross-namespace routing](https://gateway-api.sigs.k8s.io/guides/user-guides/multiple-ns/)

```yaml
spec:
  replicas: 4
  rollout:
    type: Canary
    canary:
      stepWeights: [25, 50, 75]
      scale:
        replicas: 1
      trafficRouting:
        mode: GatewayAPI
        gatewayAPI:
          gatewayRef:
            name: inference
            namespace: gateways
          sectionName: https
          hostnames: [model.example.com]
          handoffSurgeReplicas: 1
```

Send inference to the Gateway hostname throughout the rollout. The ModelDeployment's direct ClusterIP selects the primary only in Gateway mode. It bypasses the weights and can have no endpoints while the primary is being rebuilt. The headless metrics Service continues to select both variants.

With this configuration, the ladder has three primary pods and one candidate pod at every rung. At 75%, one candidate pod must be able to handle most of the incoming requests. Use scoped latency and error checks and choose a capacity that can handle the intended exposure. The operator holds an undersized split that leaves no stable replica.

## Observe a rung or handoff

| Field | What to check |
|---|---|
| `status.canary.desiredWeight` | The requested percentage for the current rung or handoff step. |
| `status.canary.currentWeight` | The weight from an acknowledged route. Check `TrafficRoutingReady` for whether it matches the current intent. |
| `status.canary.observedWeight` | Measured request-start share from a fresh, resource-scoped Prometheus window. |
| `status.canary.gateway` | Route UID and generation, desired and ready capacity, temporary surge, handoff stage, and the active drain deadline. |

The next analysis window starts when both planned workloads become ready and the intended Gateway controller acknowledges the current route generation. A missing or stale acknowledgement prevents analysis. A missing Gateway API keeps the operator running and reports the routing condition. [Gateway API status conventions](https://gateway-api.sigs.k8s.io/guides/implementers-guide/)

During promotion, the operator builds capacity on the candidate, transfers traffic, then rebuilds and refills the primary on the new revision. Rollback restores capacity on the recorded stable revision before removing the candidate. Each handoff transfers traffic only after the receiving backend is ready. The operator waits 15 seconds after route acknowledgement before shrinking the sending backend and counts pods that are still terminating against the surge budget. It stores each handoff step before applying the change so a replacement controller can resume it. Streams longer than the drain interval can be interrupted during cleanup. Plan for enough quota for the configured surge, which defaults to one pod.

## Reproduce the Kind run

Use a dedicated cluster, a curl build with HTTP/2 support, and the development images. The fixture uses a deterministic engine and real shim, controller, Envoy, and Prometheus. Reserve local port 5001 for the fixture registry. The commands below give Kind its own kubeconfig and registry name.

```bash
gateway_workspace=$(mktemp -d)
export KUBECONFIG="$gateway_workspace/kubeconfig"
gateway_cluster=llmcp-gateway-check
export GATEWAY_TEST_CONTEXT="kind-$gateway_cluster"
export GATEWAY_TEST_EVIDENCE="$gateway_workspace/evidence"

REGISTRY_NAME="$gateway_cluster-registry" make e2e-up CLUSTER_NAME="$gateway_cluster"
make monitoring-install
envoy_chart=oci://docker.io/envoyproxy/gateway-helm@sha256:dcb82a14c04b426615a71d97222c7edf9f5ff58b800d241e71ac5784ae6dc7b7
helm upgrade --install eg "$envoy_chart" \
  --namespace envoy-gateway-system --create-namespace --wait --timeout 5m
bash hack/verify/gateway-routing.sh
```

The fixture creates its own namespace, GatewayClass, HTTPS listener, short-lived test certificate, and ModelDeployment. It measures which Pod IP Envoy selected for each HTTP/1.1 and HTTP/2 request. Each sample uses one client connection, 256 requests per protocol per rung, and a tolerance of 12 percentage points. It also checks candidate identity and 3/1 capacity, in-flight SSE during manual abort, and automatic rollback after the candidate starts returning 5xx. The script saves its evidence and removes the test namespace and GatewayClass. [Fixture manifest](../test/gateway/weighted-model.yaml)

The fixture uses the default Envoy timeouts and candidate streams that last about 11 seconds. Envoy Gateway documents a default 15-second request timeout. Check the request and stream-idle timeouts on your Gateway for workloads that stream longer. [Envoy Gateway HTTP timeouts](https://gateway.envoyproxy.io/v1.10/tasks/traffic/http-timeouts/)

Run the promotion test after the weighted routing test has removed its fixture namespace and GatewayClass.

```bash
kubectl --context "$GATEWAY_TEST_CONTEXT" wait --for=delete namespace/llmcp-gateway-check --timeout=90s
kubectl --context "$GATEWAY_TEST_CONTEXT" wait --for=delete gatewayclass/llmcp-gateway-check --timeout=90s
GATEWAY_TEST_EVIDENCE="$gateway_workspace/promotion" bash hack/verify/gateway-routing.sh --promotion
```

This test approves a healthy candidate after the 25% rung and restarts the manager after the first acknowledged capacity transfer. It checks that the replacement manager Pod runs the same image, the candidate revision becomes the four-pod primary, the Gateway continues serving model-list requests during the handoff, and sampled workload pod counts stay within the five-pod budget.

The local run used Kubernetes 1.35.8, Envoy Gateway 1.10.0, Gateway API 1.6.1, and kube-prometheus-stack 88.6.2. The evidence records image digests, Pod identities, and the measured traffic and rollback outcomes. [Captured run](gateway-routing-evidence.json) · [Envoy compatibility matrix](https://gateway.envoyproxy.io/news/releases/matrix/)

## Rehearse listener and handoff failures

With the same Kind development images, Prometheus, and pinned Envoy Gateway, run the failure fixture. It can use the disposable `kind-llmcp` demo cluster or a dedicated `kind-llmcp-gateway-*` context. It creates its own listener and workload namespaces and restarts the controller Deployment once, so run it when the demo cluster can tolerate a controller restart.

```bash
GATEWAY_TEST_CONTEXT=kind-llmcp \
  GATEWAY_TEST_EVIDENCE="$(mktemp -d)" \
  bash hack/verify/gateway-routing.sh --failure-paths
```

- The listener in `llmcp-gateway-listeners` rejects the route from `llmcp-gateway-failures` with `NotAllowedByListeners`. The ModelDeployment reports `TrafficRoutingReady=False`. Labeling the workload namespace satisfies the listener selector and the Gateway serves the model.
- A four-Pod quota blocks the extra candidate Pod during promotion. The fixture checks the ReplicaSet's quota denial and verifies that the Gateway continues to serve at the last acknowledged 25% weight. Raising the quota to five allows the handoff to proceed.
- When the new primary receives traffic in `PromoteToPrimary`, the fixture replaces the manager Pod and verifies that the handoff completes, four promoted replicas are ready, and the candidate Deployment is removed. Model-list probes run throughout promotion, and the final route sends all sampled requests to primary.

The script removes the fixture namespaces and GatewayClass and writes `failure-paths-summary.json` to the evidence directory.

On December 6, 2026, Kind held the 25% route at the four-Pod quota and resumed after the quota increased to five. A replacement manager completed the handoff after restarting at `PromoteToPrimary`. All 414 model-list probes succeeded, peak capacity stayed at five Pods, and all 64 final HTTP/2 requests went to primary. [Captured results](kind-acceptance-evidence.json)

If you created a dedicated cluster above, remove it and its registry after inspecting the evidence.

```bash
kind delete cluster --name "$gateway_cluster" --kubeconfig "$KUBECONFIG"
docker rm -f "$gateway_cluster-registry"
```
