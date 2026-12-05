<div align="center">

# LLM Inference Control Plane

### Operationally safe rollouts and demand-aware scaling for self-hosted LLM inference on Kubernetes

[![Tests](https://github.com/surajm20061998/LLM_Inference_Control_Plane/actions/workflows/test.yml/badge.svg)](https://github.com/surajm20061998/LLM_Inference_Control_Plane/actions/workflows/test.yml)
[![E2E Tests](https://github.com/surajm20061998/LLM_Inference_Control_Plane/actions/workflows/test-e2e.yml/badge.svg)](https://github.com/surajm20061998/LLM_Inference_Control_Plane/actions/workflows/test-e2e.yml)
[![Lint](https://github.com/surajm20061998/LLM_Inference_Control_Plane/actions/workflows/lint.yml/badge.svg)](https://github.com/surajm20061998/LLM_Inference_Control_Plane/actions/workflows/lint.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
![API](https://img.shields.io/badge/API-v1alpha1-orange.svg)
![Kubernetes](https://img.shields.io/badge/Kubernetes-operator-326CE5?logo=kubernetes&logoColor=white)

LLMCP turns one `ModelDeployment` into an OpenAI-compatible inference service, then watches the signals Kubernetes readiness cannot see: time to first token, errors, request pressure, and queueing. A candidate can remain healthy and return HTTP 200 while becoming much slower; LLMCP can detect that regression and restore the last known-good revision.

[Quick start](#five-minute-quick-start) · [Architecture](#architecture) · [Canary workflow](#how-a-canary-decision-is-made) · [Use cases](#where-it-fits) · [Metrics](docs/metrics.md) · [Current scope](#current-scope-and-limitations) · [Demo guide](docs/demo.md) · [API reference](docs/api.md)

</div>

> [!IMPORTANT]
> **Canary gates cover serving health and optional output quality.** Built-in gates cover latency, HTTP errors, traffic evidence, queueing, and throughput. A controller-owned Job or external evaluator can supply a dataset-specific score that the candidate must pass before promotion.

![A live OpenAI-compatible streaming request completing through the LLMCP shim while HTTP and TTFT metrics are recorded](docs/assets/runtime-request.png)

<p align="center"><sub>Reproduced from the repository's deterministic engine and shim binaries. The fake engine makes timing repeatable; the request proxy and exported metrics are the production code path.</sub></p>

## Why this exists

A Kubernetes Deployment can tell whether a new pod starts and stays ready. It cannot tell whether a model upgrade, engine change, or resource adjustment made inference noticeably worse for users.

LLMCP adds that missing control loop:

1. keep the last known-good revision serving;
2. start the candidate beside it;
3. collect comparable, engine-independent request metrics;
4. require enough traffic to make a decision;
5. advance, pause, promote, or roll back from measured evidence.

The key user-facing signal is **time to first token (TTFT)**. It captures how long an interactive caller waits before a streamed response begins, without confusing longer requested outputs with a slower service.

## Where it fits

| Team | Situation | What LLMCP provides |
|---|---|---|
| **Platform engineering** | Offer a private, OpenAI-compatible model endpoint on an existing Kubernetes platform | One namespaced resource owns the model source, llama.cpp runtime, Service, rollout policy, metrics, and status. |
| **SRE / ML infrastructure** | Release new model weights, an engine image, context settings, or resource limits | A stable/candidate rollout with TTFT and error gates, sticky failed-revision state, automatic rollback, and an auditable Kubernetes Event. |
| **Capacity engineering** | Inference begins queueing before CPU becomes an actionable signal | A built-in queue-depth or concurrency autoscaler that changes the total fleet size while rollout logic decides how that capacity is split. |
| **Release governance** | Promotion needs an operator checkpoint | An optional final approval gate using the `llmcp.io/promote` annotation, plus an explicit abort control. |

These scenarios map directly to the [`ModelDeployment` API](api/v1alpha1/modeldeployment_types.go), the [canary state machine](internal/canary/state.go), the [autoscaling recommendation core](internal/autoscale/recommend.go), and the [generated observability resources](internal/controller/observability.go).

## Architecture

The controller uses ordinary Kubernetes resources and keeps the request path separate from the decision path. This diagram shows the default Replica routing path.

```mermaid
flowchart TB
    author[Platform engineer or GitOps] -->|applies| api[Kubernetes API]
    api --> md[ModelDeployment]
    md --> reconciler[LLMCP reconciler]

    reconciler --> revision[ControllerRevision history]
    reconciler --> primary[Primary Deployment]
    reconciler -. during canary .-> canary[Canary Deployment]
    reconciler --> serving[ClusterIP serving Service]
    reconciler --> metrics[Headless metrics Service]
    reconciler -. optional .-> monitor[ServiceMonitor and PrometheusRule]
    manager[Manager startup] -. publishes .-> dashboards[Grafana dashboard ConfigMaps]

    serving --> primary
    serving -. replica-based share .-> canary
    primary --> pod1[shim → llama.cpp]
    canary --> pod2[shim → llama.cpp]
    pod1 -->|llmcp_* metrics| metrics
    pod2 -->|llmcp_* metrics| metrics
    metrics --> prometheus[Prometheus]
    monitor --> prometheus
    prometheus --> analysis[Canary analyzer]
    prometheus --> autoscaler[Built-in autoscaler]
    analysis --> reconciler
    autoscaler -->|desired total replicas| reconciler
    dashboards --> grafana[Grafana]
    prometheus --> grafana

    classDef control fill:#ede9fe,stroke:#7c3aed,color:#1f2937
    classDef workload fill:#e0f2fe,stroke:#0284c7,color:#1f2937
    classDef observe fill:#dcfce7,stroke:#16a34a,color:#1f2937
    class md,reconciler,revision,analysis,autoscaler,manager control
    class primary,canary,pod1,pod2,serving workload
    class metrics,monitor,prometheus,dashboards,grafana observe
```

The reconciliation order is visible in [`ModelDeploymentReconciler.Reconcile`](internal/controller/modeldeployment_controller.go): validate the resource, resolve or safely adopt its revision identity, record new history, sample autoscaling, compute the rollout plan, apply child resources, reconcile observability, then publish status and Events. Dashboards are operator-wide assets published once when the [manager starts](cmd/main.go); per-deployment `ServiceMonitor` and `PrometheusRule` resources are reconciled continuously.

### Request and telemetry path

With the serving shim enabled, inference requests pass through it before reaching the engine. The serving Service and Gateway backends target the shim.

```mermaid
flowchart LR
    client[OpenAI-compatible client] -->|HTTP :8080| service[ModelDeployment Service]
    service -->|HTTP :8080| shim[llmcp shim<br/>native sidecar]
    shim -->|loopback :8000| engine[llama.cpp server]
    engine -->|streamed SSE| shim
    shim -->|streamed response| client

    shim -->|request starts, TTFT, inter-chunk gaps,<br/>reported usage, in-flight, queue depth| shimmetrics[shim metrics :9090]
    engine -. diagnostic metrics .-> enginemetrics[engine metrics :8000/metrics]
    shimmetrics --> headless[Headless metrics Service]
    enginemetrics --> headless
    headless --> prometheus[Prometheus]
```

The [`cmd/shim`](cmd/shim) reverse proxy measures streaming responses and exports the canonical `llmcp_*` metrics used by analysis and autoscaling. Every workload series carries `namespace`, `model_deployment`, `model`, and `variant`; automated queries use the first two as resource identity and deliberately do not fall back to legacy model-only data. It is rendered as a [Kubernetes native sidecar](internal/controller/shim.go), so readiness includes the measurement path. The exact telemetry semantics are documented in [Metrics and decision evidence](docs/metrics.md).

## How a canary decision is made

```mermaid
sequenceDiagram
    participant User as Engineer or GitOps
    participant API as ModelDeployment
    participant C as LLMCP controller
    participant K as Kubernetes workloads
    participant P as Prometheus
    participant J as Evaluator Job

    User->>API: Change model, engine, startup, or shim configuration
    C->>C: Resolve runtime defaults and record a ControllerRevision
    C->>K: Keep stable primary and create candidate canary
    K-->>C: Every candidate replica for this rung becomes ready
    opt Gateway API mode
        C->>C: Wait for Gateway acknowledgement of the new weight
    end
    C->>C: Start a fresh warm-up and full analysis window
    C->>P: Verify resource-scoped shim identity
    C->>P: Require request-rate evidence and query checks
    P-->>C: Verdict is Pass, Fail, Inconclusive, or Error
    opt Required quality check at promotion
        alt Controller-owned evaluator
            C->>J: Run the pinned evaluator against the candidate only
            J-->>C: Completed Job with scored sample count and results
        else External evaluator
            C->>P: Read the result scoped to this candidate revision
            P-->>C: Score, sample count, and completion time
        end
    end
    alt Required checks pass
        C->>K: Advance a rung or promote candidate
    else Operational regression reaches threshold or output quality fails
        C->>K: Restore stable revision and remove candidate
        C->>API: Record failed revision and rollback Event
    else Required quality evidence is missing or unusable
        C->>C: Hold promotion
    else Insufficient operational evidence
        C->>C: Follow configured inconclusive policy
    else Metrics provider failure
        C->>C: Hold and retry
        Note over C,K: Error limit aborts rollout back to stable
    end
```

The analyzer deliberately distinguishes four outcomes:

| Verdict | Meaning | Default rollout behavior |
|---|---|---|
| `Pass` | Every configured check passed with sufficient traffic | Advance or promote. |
| `Fail` | A measured value breached its threshold | Increment the failed-check budget; roll back at the threshold. |
| `Inconclusive` | There was not enough evidence, commonly too little traffic | Track separately and follow the configured wait/rollback/promote policy. |
| `Error` | Prometheus could not provide a valid measurement | Never count it as evidence that the release is bad; hold initially and abort safely to the stable revision at the consecutive-error limit. |

This behavior is implemented in [`analysis.Analyzer`](internal/analysis/analyzer.go), [`analysis.Evaluate`](internal/analysis/evaluate.go), and the pure [`canary.Next`](internal/canary/state.go) state transition function.

The four results deliberately use three separate budgets:

```mermaid
flowchart LR
    sample[Prometheus round] --> classify{Evidence result}
    classify -->|all checks within bounds| pass[Pass]
    classify -->|measured regression| fail[Fail budget]
    classify -->|too little or incomplete evidence| inconclusive[Inconclusive budget]
    classify -->|provider or query failure| error[Consecutive error budget]
    pass --> advance[Advance rung or promote]
    fail -->|threshold reached| rollback[Restore stable revision]
    fail -->|budget remains| hold1[Hold current rung]
    inconclusive --> policy[Configured wait, rollback, or promote policy]
    error -->|below limit| hold2[Hold and retry]
    error -->|limit reached| rollback
```

Provider/schema readiness is checked before this classification. A pinned legacy shim or incomplete resource-scoped window holds the candidate under `MetricScopeReady=False` without spending any of the three decision budgets.

### Release lifecycle and restart safety

```mermaid
flowchart TD
    first[First specification] --> bootstrap[Roll primary directly]
    bootstrap --> stable[Record last-good revision]
    stable --> change[Serving-affecting specification changes]
    change --> candidate[Create candidate at first rung]
    candidate --> ready{All candidate replicas ready?}
    ready -->|no| wait[Wait; do not analyse]
    wait --> ready
    ready -->|yes| window[Warm-up plus complete lookback]
    window --> gates[Scoped operational gates]
    gates -->|Pass and more rungs| candidate
    gates -->|Pass at final rung| approval{Approval required?}
    approval -->|no| promote[Promote candidate]
    approval -->|yes| pause[Pause for promote or abort annotation]
    pause -->|promote| promote
    pause -->|abort| rollback[Restore recorded stable revision]
    gates -->|Failure or error policy| rollback
    promote --> stable
    rollback --> sticky[Remember failed revision]
    sticky -->|new specification| change
```

The position, counters, readiness target, metric-schema handshake, and rollback identities live in status rather than controller memory. Leader changes and manager restarts therefore resume the same rollout. Versioned history freezes effective runtime images and defaults, while legacy revision bytes remain decodable by their stored identity. A steady equivalent legacy workload is adopted without inventing a release; a legacy rollout using the old telemetry shape is held unchanged with an explicit abort instruction instead of being restarted under a new hash. Missing or contradictory history fails closed. The wire contract and upgrade behavior are documented in [ADR 0008](docs/adr/0008-versioned-workload-revisions.md).

### Canary traffic and capacity

`Replica` mode puts both variants behind one Service. With four replicas it changes the split from 3 primary and 1 canary to 2 and 2, then 1 and 3. Kubernetes balances connections, so actual request share can differ when clients reuse connections.

`GatewayAPI` mode uses an `HTTPRoute` with separate primary and canary Services. The operator owns the route and references a Gateway you manage. Set `scale.replicas: 1` to keep one candidate pod throughout the ladder.

```mermaid
flowchart LR
    client[Inference client] --> gateway[User-managed Gateway]
    gateway --> route[LLMCP HTTPRoute]
    route -->|75 / 50 / 25%| stable[Primary Service<br/>3 pods]
    route -->|25 / 50 / 75%| candidate[Canary Service<br/>1 pod]
    stable --> metrics[Scoped shim metrics]
    candidate --> metrics
    metrics -->|Advance or roll back| controller[LLMCP controller]
    controller -->|Apply next weight| route
```

`status.canary.currentWeight` reports the configured pod ratio in Replica mode and the acknowledged route weight in Gateway mode. `status.canary.observedWeight` reports measured request-start share from a fresh Prometheus window. Gateway weights are relative allocations and individual samples vary. [Gateway API traffic splitting](https://gateway-api.sigs.k8s.io/guides/user-guides/traffic-splitting/)

In a Kind run with Envoy Gateway 1.10.0 and the deterministic test engine, the same candidate pod served all three rungs. Each protocol reused one client connection for 256 requests per rung.

| Requested candidate share | HTTP/1.1 candidate requests | HTTP/2 candidate requests | Primary / canary pods |
|---:|---:|---:|---:|
| 25% | 64 / 256 | 64 / 256 | 3 / 1 |
| 50% | 128 / 256 | 128 / 256 | 3 / 1 |
| 75% | 192 / 256 | 192 / 256 | 3 / 1 |
| 0% after rollback | 0 / 64 | 0 / 64 | 4 / 0 |

After an abort at 75%, the Gateway returned new traffic to the original primary and all six in-flight SSE responses finished. In a separate run, an injected candidate-only 5xx regression triggered automatic rollback and sent 0 of 64 recovery requests to the rejected candidate.

With real llama.cpp and Qwen3 on CPU, Envoy routed **32, 64, and 96 of 128** model-list probes to the same candidate Pod at the 25%, 50%, and 75% rungs. Reducing that Pod's CPU at 75% raised its streaming p95 TTFT from **0.74 s to 7.38 s**. The two-second gate triggered automatic rollback to three ready stable replicas, and the candidate received **0 of 128** recovery probes. [CPU canary demo](docs/demo-cpu-canary.md)

### Shadow evaluation before live canary traffic

An opt-in Gateway mirror samples eligible chat requests to a bounded evaluator while clients keep receiving the primary's answers. The evaluator calls the candidate engine directly and scores the response against a configured content rule. A passing result withdraws and drains the mirror before the normal canary ladder begins. [Configuration and Kind fixture](docs/shadow-evaluation.md)

```mermaid
flowchart LR
    client[Chat client] --> gateway[Gateway]
    gateway -->|Responds to clients| primary[Primary serving shim]
    gateway -.->|Sampled request copies| evaluator[Shadow evaluator]
    evaluator -->|Bounded replay| candidate[Candidate engine]
    evaluator -->|Scoped aggregate score| prometheus[Prometheus]
    prometheus --> controller[Rollout controller]
    controller -->|Advance after score and drain| gateway
```

In Kind, Envoy mirrored **125 of 512 requests (24.4%)** at a 25% setting. All 512 clients received the expected primary answer. Prometheus counted 512 primary request starts and zero production starts on the candidate. With one evaluator slot, overload dropped 122 copies while client requests completed. [Captured run](docs/shadow-evaluation-evidence.json)

The promotion test restarted the controller during an acknowledged capacity handoff. Its replacement finished promoting the candidate to four primary pods. All 384 model-list probes succeeded, and the 189 capacity samples peaked at five workload pods. [Weighted rollout runbook](docs/gateway-routing.md) · [Live Kind evidence](docs/gateway-routing-evidence.json)

### Output quality can block promotion

Set `prePromotionEvaluation` to run a digest-pinned evaluator with a read-only dataset. The Job calls the candidate's engine through its own Service, keeping evaluation requests out of the shim's operational metrics. The per-revision report records the Job identity, sample count, scores, and rollout outcome.

| Live Kind case | HTTP 200 responses | Correct classifications | Rollout outcome |
|---|---:|---:|---|
| Passing Job | 4 of 4 | 4 of 4 | Promoted after approval, with the same Job surviving a controller restart |
| Failing Job | 4 of 4 | 0 of 4 | Rolled back to the promoted revision, which scored 4 of 4 again |

The failing revision passed its HTTP error check at 0%. The score triggered rollback. During the passing run, 335 ordinary calls accounted for all 335 shim request starts, while four evaluator requests used the candidate engine directly. [Evaluator Job runbook](docs/evaluation-jobs.md) · [Live Kind evidence](docs/evaluation-jobs-evidence.json) · [External Prometheus evaluation](docs/quality-gates.md)

## Demand-aware autoscaling

The built-in autoscaler and canary controller have separate responsibilities: autoscaling chooses **how much total capacity exists**; rollout logic chooses **how that capacity is divided**.

```mermaid
flowchart LR
    traffic[Concurrent requests] --> shim[shim gauges<br/>queue depth · in flight]
    shim --> prometheus[Prometheus window]
    prometheus --> recommend[autoscale.Recommend]
    recommend -->|tolerance + stabilization| total[spec.replicas<br/>desired total]
    total --> split[canary.Split]
    split --> primary[Primary replicas]
    split --> canary[Canary replicas]
```

Queue depth answers a direct operational question: are requests waiting because all configured engine slots are busy? The recommendation function applies a dead band and asymmetric stabilization before changing `.spec.replicas`. With built-in autoscaling and activation off, an external HPA can target the same `/scale` subresource.

### Wake a model from zero replicas

An internal assistant used a few times a day can release its idle serving capacity while keeping the same URL. With opt-in activation, the first requests wait in a bounded queue while the controller wakes the model. The workload returns to zero after a full idle window, with a serving floor during canaries and active streams. [Configuration and verification](docs/activation.md)

```mermaid
flowchart LR
    client[Client or Gateway] --> activator[Request activator]
    activator -->|Pending and in-flight requests| controller[ModelDeployment controller]
    controller -->|Wake serving replicas| pods[Serving pods]
    controller -->|Open gate after readiness| activator
    activator -->|Forward and stream| pods
```

With the deterministic test engine in Kind, two concurrent cold requests streamed to completion, a third received HTTP 429, and the workload stayed up while a stream was active. Through Envoy Gateway, a cold request also streamed from zero. A 50% canary kept two replicas ready through the idle window and returned to zero after abort. [Kind evidence](docs/activation-evidence.json)

With real llama.cpp and Qwen3 on a CPU-only Kind node, five cold/warm pairs reached first text in **7.27 s cold** and **0.31 s warm** at the median. The serving Pod was gone **16.79 s** after the final response, including the configured 15-second idle window. [Internal assistant demo](docs/demo-internal-assistant.md)

## Model delivery

```mermaid
flowchart LR
    subgraph OCI[Recommended: OCI model image]
        image[Versioned model image] --> init[model-init container]
        init -->|copies selected file| volume[Shared model volume]
    end

    subgraph HF[Convenience: Hugging Face]
        hub[Hub repository + file] -->|llama.cpp download| cache[Pod-local emptyDir cache]
    end

    subgraph HFP[Persistent Hugging Face staging]
        pinned[Hub commit + file] --> stager[Hub stager init container]
        stager -->|publish once| snapshot[Snapshot on user PVC]
    end

    subgraph PVC[Existing persistent volume claim]
        claim[Prepopulated GGUF file] -->|read-only mount| local[Model path under /models]
    end

    volume --> engine1[llama.cpp]
    cache --> engine2[llama.cpp]
    local --> engine3[llama.cpp]
    snapshot -->|read-only mount| engine4[llama.cpp]
```

OCI delivery copies the file from a versioned image. Hugging Face delivery defaults to a per-pod download. A pinned Hub commit and a cache PVC let replacement pods reuse the completed artifact, including during rollback. For a prepopulated filesystem PVC, set `spec.model.source.persistentVolumeClaim.claimName` and `path`. For example, `/snapshots/v1/model.gguf` on the claim appears at `/models/snapshots/v1/model.gguf` in the engine container. [Persistent Hub setup](docs/hub-cache.md) · [Model delivery renderer](internal/controller/modeldelivery.go)

Use a new path for new weights and retain old paths for rollback. The operator mounts the claim read-only and leaves its lifecycle to you. Make sure the serving user can read the file and that the storage driver's access mode allows stable and canary pods to mount it wherever they are scheduled.

## Pod placement and runtime storage

Use `spec.placement` to select nodes, configure affinity and tolerations, spread a serving fleet across topology domains, or reference an existing PriorityClass or RuntimeClass. A topology spread rule counts the primary and canary pods of the same `ModelDeployment` within its namespace. To schedule an NVIDIA GPU request, set `spec.engine.resources.limits.nvidia.com/gpu` to a whole number on a cluster with the device plugin. If you also supply an explicit request, it must equal the limit. [Kubernetes GPU scheduling](https://kubernetes.io/docs/tasks/manage-gpus/scheduling-gpus/)

`spec.serving.runtime` can add size-limited scratch volumes at `/tmp`, `/cache`, and `/dev/shm` using `tmpSizeLimit`, `cacheSizeLimit`, and `sharedMemorySizeLimit`. Only the engine receives these mounts. `/dev/shm` is memory-backed and its contents count against memory usage. Placement and runtime settings roll forward and back with the workload revision. [Kubernetes emptyDir volumes](https://kubernetes.io/docs/concepts/storage/volumes/#emptydir), [revision format](docs/adr/0008-versioned-workload-revisions.md)

## Five-minute quick start

The fastest path uses the deterministic fake engine. It exercises the real llama.cpp profile, generated workloads, native shim, Service, status, and request path without downloading a model.

### Prerequisites

- Docker Desktop or another Docker-compatible runtime
- `kubectl`, [kind](https://kind.sigs.k8s.io/), GNU Make, and Go 1.26+
- approximately 4 CPU cores and 6 GiB available to Docker for the basic demo

```bash
# Create a three-node cluster with its local image registry.
make kind-up

# Build the controller, shim, deterministic engine, and placeholder model;
# install the CRD; and deploy the controller.
make dev-deploy

# Create a two-replica OpenAI-compatible inference service.
kubectl apply -f config/samples/inference_v1alpha1_modeldeployment.yaml
kubectl wait modeldeployment/demo --for=condition=Ready --timeout=300s
kubectl get modeldeployment,deployments,pods,services
```

Send a streaming request from inside the cluster:

```bash
kubectl run llmcp-client --rm -i --restart=Never \
  --image=curlimages/curl:8.11.1 -- \
  curl -sN -H 'Content-Type: application/json' \
  -d '{"model":"demo-model","stream":true,"messages":[{"role":"user","content":"Explain a Kubernetes operator in one sentence."}]}' \
  http://demo.default.svc:8080/v1/chat/completions
```

For the full Prometheus-backed rollback demonstration:

```bash
make loadgen-image
make monitoring-install
make e2e-chainsaw SUITE=04-canary-rollback
```

See the [guided demo](docs/demo.md) for the real Qwen3 path, Grafana dashboards, canary failure injection, autoscaling, and cleanup.

## A `ModelDeployment` at a glance

```yaml
apiVersion: inference.llmcp.io/v1alpha1
kind: ModelDeployment
metadata:
  name: private-chat
spec:
  replicas: 4
  model:
    name: qwen3-0.6b
    source:
      image:
        image: registry.example.com/models/qwen3-0.6b:q4km
        path: /weights/model.gguf
  engine:
    type: llamacpp
    maxConcurrency: 4
    resources:
      requests: {cpu: "1", memory: 1Gi}
      limits: {cpu: "2", memory: 2Gi}
  rollout:
    type: Canary
    canary:
      stepWeights: [25, 50, 75]
      trafficRouting: {mode: Replica}
      analysis:
        minRequestRate: "500m"
        provider:
          type: Prometheus
          address: http://prometheus-operated.monitoring.svc:9090
        metrics:
          - name: ttft-regression
            builtin: ttft-p95
            compareToPrimary: true
            thresholdRange: {max: "1500m"}
```

The full field reference is generated from the Go API types in [`docs/api.md`](docs/api.md). Production examples should pin image digests and configure credentials through Secrets.

## Observability built in

When the corresponding CRDs are installed, each `ModelDeployment` can own:

- a `ServiceMonitor` for shim and optional engine metrics;
- a `PrometheusRule` containing TTFT and availability recording rules;
- multi-window burn-rate alerts plus a no-traffic alert;
- three embedded Grafana dashboards: **Control Plane**, **Canary**, and **Inference SLO**.

The controller periodically rechecks optional monitoring discovery and repairs its owned monitoring children after deletion or drift. Apply failures are surfaced as `MetricsRegistered=False`; they no longer report a false success. The SLO model and operational response are documented in the [SLO runbook](docs/slo.md). Dashboard definitions are versioned with the controller under [`internal/observability/dashboards`](internal/observability/dashboards).

## Current scope and limitations

LLMCP is an early `v1alpha1` project. Its current boundary is explicit:

| Capability | Current state |
|---|---|
| Inference engine | **Implemented:** llama.cpp. The deterministic fake engine is test infrastructure, not a public engine type. |
| Model sources | OCI image, per-pod Hugging Face download, pinned Hub artifacts staged on a PVC, and read-only mounts from prepopulated filesystem PVCs. |
| Service exposure | In-cluster `ClusterIP` or HTTP/HTTPS through an existing Gateway. The platform team manages listeners, certificates, and external access. |
| Canary routing | Default replica-based distribution or independent request weights through Gateway API v1. The Gateway path has live Kind evidence with Envoy Gateway 1.10.0. |
| Shadow evaluation | Optional Gateway sampling at zero live candidate weight, with bounded replay, separate quality evidence, and a drain before weighted traffic. |
| Safety signals | Operational Prometheus checks, custom PromQL, and optional required quality scores from a controller-owned Job or an external evaluator. |
| Metric identity | **Implemented:** built-in decisions, recording rules, alerts, and dashboards are isolated by namespace and ModelDeployment name. This is metric isolation, not an authorization or multi-tenant security boundary; custom PromQL must use the documented identity variables. |
| Stream throughput | **Implemented:** content-chunk rate and explicit server-reported output-token rate with a configurable usage-sample floor. Missing usage is not estimated. Deprecated `output_tokens`/TPOT series retain their original chunk-based approximation for compatibility only. |
| Rollback history | Versioned workload snapshots preserve effective engine/shim images, startup timeout and derived runtime defaults. The v3 format records placement and scratch-volume settings. Active legacy telemetry migration requires an explicit abort. |
| Autoscaling | Built-in scaling adjusts the awake replica budget. An optional request activator scales idle deployments to zero and wakes them for bounded queued requests. |
| Workload placement | Per-revision node selectors, affinity, tolerations, topology spread, PriorityClass and RuntimeClass. NVIDIA GPU quantities are validated and passed to Kubernetes. |
| Prometheus access | Canary analysis and built-in autoscaling can query HTTPS endpoints with Secret-backed bearer or basic auth, custom CA trust, and mutual TLS. |

The researched implementation sequence is maintained in [`improvement_plan.md`](improvement_plan.md). Planned features are intentionally not presented as current product behavior.

## Design documentation

| Document | Question answered |
|---|---|
| [User manual](docs/user-manual.md) | How do I start the UIs, call a model, manage workloads, and find the available commands? |
| [Demo guide](docs/demo.md) | How can I demonstrate serving, metrics, rollback, autoscaling, and SLOs? |
| [API reference](docs/api.md) | What does every CRD field mean? |
| [SLO runbook](docs/slo.md) | How are the generated alerts calculated and handled? |
| [Metrics contract](docs/metrics.md) | What does each shim metric measure, and how are decisions isolated? |
| [Secured Prometheus queries](docs/prometheus-auth.md) | How do I configure TLS, grant scoped Secret access, and rotate credentials? |
| [Persistent Hub staging](docs/hub-cache.md) | How do I pin and reuse model weights across restarts and rollback? |
| [Weighted rollout runbook](docs/gateway-routing.md) | How do I run the fixed-capacity Gateway canary and verify rollback? |
| [Shadow evaluation runbook](docs/shadow-evaluation.md) | How do I sample traffic and score a candidate before it serves clients? |
| [Scale-to-zero runbook](docs/activation.md) | How do I wake a cold model on demand and keep in-flight streams safe? |
| [Candidate quality gates](docs/quality-gates.md) | How do I require a dataset-specific score and audit the decision? |
| [Evaluator Jobs](docs/evaluation-jobs.md) | How do I run a pinned evaluator against a candidate before promotion? |
| [Improvement execution status](docs/implementation-status.md) | Which researched changes are implemented and which release gates remain? |
| [ADR 0001](docs/adr/0001-spike-closed-loop.md) | What did the feasibility spike measure? |
| [ADR 0002](docs/adr/0002-model-weight-delivery.md) | Why package production model weights separately? |
| [ADR 0003](docs/adr/0003-metrics-shim.md) | Why is a reverse-proxy sidecar necessary? |
| [ADR 0004](docs/adr/0004-canary-analysis.md) | Why are there four analysis verdicts? |
| [ADR 0005](docs/adr/0005-autoscaling.md) | How is total capacity calculated and owned? |
| [ADR 0006](docs/adr/0006-slo-and-dashboards.md) | Why use TTFT and burn-rate alerts? |
| [ADR 0007](docs/adr/0007-hardening-and-ci.md) | Which invariants are enforced by CI and lint? |
| [ADR 0008](docs/adr/0008-versioned-workload-revisions.md) | Which fields define a restorable workload revision? |
| [ADR 0009](docs/adr/0009-native-activation.md) | Why does the controller own replicas during request activation? |

## Development and verification

```bash
make test              # unit tests plus envtest API-server integration
make lint              # static analysis
make docs-mermaid-check # render every README Mermaid diagram with the pinned parser
make chainsaw-lint     # validate real-cluster suite definitions
make e2e-up            # local kind cluster, images, and controller
make e2e-chainsaw      # standard real-cluster behavior suites
make e2e-observability-resync # destructive optional-API test; dedicated cluster only
make verify            # all checks that do not require an existing cluster
```

The tiers prove different things: unit tests exercise the pure decision cores; envtest verifies API machinery and reconciliation against a real API server and etcd; [Chainsaw suites](test/chainsaw) verify pods, Services, `/scale`, a stock HPA, and full-cluster behavior.

## License

Licensed under the [Apache License 2.0](LICENSE).
