# ADR 0009 — One replica owner for request activation

## Decision

Keep replica ownership in the ModelDeployment controller and use a per-deployment request activator. Persist the transition to zero before reconciling the child Deployment. Retain `spec.replicas` as the awake budget and record physical replica counts in status. The activator has no Kubernetes API credentials.

## Spike

The dedicated Kind trial ran KEDA 2.21.0 and HTTP Add-on 0.16.0. An `InterceptorRoute` targeted the serving Service and a `ScaledObject` targeted `inference.llmcp.io/v1alpha1`, kind `ModelDeployment`. The fixture streamed from zero and returned to zero, canceled a cold request, changed the route hostname, and observed HTTP 504 at the configured readiness deadline. The generated HPA targeted the ModelDeployment and belonged to the ScaledObject.

```mermaid
flowchart LR
    subgraph Spike[KEDA spike]
        request[Client request] --> interceptor[HTTP interceptor]
        interceptor --> scaler[KEDA external scaler]
        scaler --> keda[KEDA activation]
        scaler --> hpa[Managed HPA]
        keda --> scale[ModelDeployment scale subresource]
        hpa --> scale
    end
    subgraph Implementation[Native activation]
        client[Client request] --> activator[Bounded request activator]
        controller[ModelDeployment controller] <-->|Demand and admission fence| activator
        controller -->|Owns replica intent| workload[Serving Deployments]
        activator -->|Once ready| workload
    end
```

KEDA is viable as an external autoscaler. Its coordinated KEDA and HPA writes do not give the controller an atomic drain fence or a place to coordinate the existing progressive rollout floor. The native path keeps warm requests and queued requests under one admission counter. A closing gate atomically verifies the last observed activity generation and refuses to drain while requests are pending or in flight. A replacement activator starts closed.

Run the spike only against a dedicated fixture with built-in autoscaling disabled. Install the pinned charts on Kind and use the repository's deterministic model, fake engine, and shim images. [KEDA spike script](../../hack/verify/keda-activation-spike.sh) · [KEDA custom scale targets](https://keda.sh/docs/2.21/reference/scaledobject-spec/) · [HTTP Add-on architecture](https://keda.sh/http-add-on/0.16/concepts/architecture/)

```bash
export ACTIVATION_TEST_CONTEXT=kind-llmcp-activation-check
helm repo add kedacore https://kedacore.github.io/charts
helm upgrade --install keda kedacore/keda --version 2.21.0 --namespace keda \
  --create-namespace --kube-context "$ACTIVATION_TEST_CONTEXT" --wait
helm upgrade --install http-add-on kedacore/keda-add-ons-http --version 0.16.0 --namespace keda \
  --kube-context "$ACTIVATION_TEST_CONTEXT" --wait
bash hack/verify/keda-activation-spike.sh
```
