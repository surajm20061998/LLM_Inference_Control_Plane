# Improvement implementation status

This is the execution record for [the improvement plan](../improvement_plan.md).
The original audit baseline is `69c8e35`. Work resumed on 2026-09-06 after usage interruptions.

| Package | Current state | Remaining acceptance work |
|---|---|---|
| PR-01 ServiceMonitor errors | Implemented; full unit/envtest suite passed | Live apply-failure fixture remains part of the isolated cluster evidence |
| PR-02 resource metric identity | Producer, every built-in consumer, schema handshake, rules and dashboards implemented; suite 07 authored and linted | Live two-resource Prometheus isolation run and capture |
| PR-03 replica rung readiness | Proportional routing, whole-generation readiness, fresh rung windows and insufficient-capacity hold implemented; suite 08 authored and linted | Live 25/50/75 ladder run and capture |
| PR-04 revision/configuration safety | Versioned workload payload, legacy decoder/adoption, active-rollout hold, effective defaults and reserved settings implemented. An installed Kind upgrade preserved legacy history and recovered serving after an explicit abort. [Upgrade rehearsal](kind-upgrade.md) | — |
| PR-05 stream telemetry | Usage-aware tokens, chunk/inter-chunk telemetry and bounded SSE parsing implemented. The [CPU user manual](user-manual.md#grafana-inference-slo-example) captures live Grafana SLOs, Prometheus targets, and the llama.cpp Web UI on Kind. | — |
| PR-06 monitoring resync | Periodic discovery and owned-resource repair implemented; guarded suite 09 and its dedicated CI job are authored and linted | First live late-install/drift CI run |
| PR-07 exposure and customer evidence | Display-only observed request share, a genuine local request capture, grounded README diagrams and Mermaid CI gate implemented | Prometheus dashboard captures and full live R1 Chainsaw evidence |
| PR-08 Prometheus authentication and TLS | Implemented Secret-backed bearer and basic auth, custom CA trust, and mutual TLS for both query paths. Kind verified scoped Secret access, an HTTP 401 hold, and password and client certificate rotation without restarting the manager | — |
| PR-09 request-level canary weighting | Gateway API v1 routing, fixed candidate capacity, acknowledged traffic shifts and persisted capacity handoffs. Live Kind passed the 25/50/75 ladder, streamed abort, scoped 5xx rollback, listener policy, quota exhaustion and manager restarts during both promotion handoff stages. [Gateway runbook](gateway-routing.md) | — |
| PR-10 PVC model delivery | Prepopulated read-only files and directories render through the shared delivery code. Real llama.cpp streamed from one NFS-backed claim on two Kind workers, and writes failed on both. [Shared storage rehearsal](shared-storage.md) | Validate the deployment's storage class before a pilot |
| PR-11 persistent Hugging Face staging | Kind verified rollback to a cached artifact and, across two workers, one publication and reuse by both replacement pods with the Hub client offline. [Shared storage rehearsal](shared-storage.md) | Validate the deployment's storage class before a pilot |
| PR-12 pod placement and runtime | Placement and scratch volumes are revisioned. Upgraded llama.cpp served on the selected node with scratch mounts in Kind. CI passed for `2833827` | Real NVIDIA scheduling and image runtime acceptance |
| PR-13a per-revision engine rendering | Primary and candidate each resolve their own profile from saved workload data. Mixed-engine abort after reconciler restart passes envtest with a test profile | Actual vLLM and SGLang profiles and GPU acceptance |
| PR-13b–c GPU engine candidates | Unregistered vLLM and SGLang adapters render the pinned images through the controller pod builder. Both have an executable runtime probe | Run the probe on trusted GPU hardware, then complete API registration and rollout acceptance |
| PR-14a candidate quality gate and reports | Required external Prometheus evidence is scoped to the candidate revision, evaluation run, dataset, and evaluator. Live Kind verified the HTTP-200 quality rejection and stable recovery | — |
| PR-14b controller-owned evaluator Jobs | Kind verified promotion after a passing Job and controller restart, rollback after a failed score, and isolation from shim counters. A passing Job also read its dataset from an NFS-backed PVC and allowed promotion. [Shared storage rehearsal](shared-storage.md#read-the-results) | — |
| PR-15 sampled shadow evaluation | Implemented a zero-weight Gateway mirror with bounded evaluator replay. Kind verified sampled traffic, exact primary request accounting, overload, expiry, abort, and both quality outcomes | — |
| PR-16 scale-to-zero | Opt-in native activator and controller-owned replica lifecycle. Kind covered cold SSE, bounded admission, stale demand, restart recovery, and the Gateway rollout floor | — |

Release evidence applies to the tested combinations. The deterministic fixture with
a real Gateway verifies routing, streaming and controller behavior. Accelerator
and shared-storage support have their own acceptance runs. Kustomize manages the
installer-owned dashboard ConfigMaps. Per-ModelDeployment reconciliation repairs
the resources that the ModelDeployment owns.

## 2026-12-07 multi-node shared storage evidence

Two Kind workers streamed real Qwen3 output from the same read-only GGUF claim and both rejected a write. A separate cache claim had one Hub publication and two cache hits after replacing both Pods with the Hub client offline. All six streams completed. The evaluator mounted its dataset claim read-only, scored four of four cases correctly and allowed the candidate to become primary. The fixture uses static NFSv4.1 `ReadWriteMany` volumes. [Shared storage rehearsal](shared-storage.md) · [Captured results](kind-acceptance-evidence.json)

`make verify` passed. The unchanged basic-serving and rolling-update rollback Chainsaw suites passed on Kind. The shim's streaming and TTFT regressions passed 20 repetitions each.

## 2026-12-06 Kind upgrade and Gateway failures

The installed upgrade from `69c8e35` to `f02de01` retained three unversioned revisions, held an active canary at 25%, and recovered serving after an explicit abort. Envoy denied a cross-namespace route until the listener selector matched. The controller held its acknowledged 25% route when a four-Pod quota denied surge and completed promotion after raising the quota and replacing the manager during `PromoteToPrimary`. All 414 model-list probes succeeded and all 64 final HTTP/2 samples went to primary. [Upgrade rehearsal](kind-upgrade.md) · [Gateway failures](gateway-routing.md#rehearse-listener-and-handoff-failures) · [Captured results](kind-acceptance-evidence.json)

## 2026-12-04 Gateway canary evidence

The isolated Kind run measured 64, 128, and 192 candidate requests in samples of 256
at the 25%, 50%, and 75% rungs. HTTP/1.1 and HTTP/2 each reused one connection per
sample. Three stable pods and the same candidate pod stayed in service throughout
the ladder. After the manual abort and the separate injected-5xx rollback, recovery
samples contained zero candidate requests and the stable revision returned to four
replicas. All six streams active during the manual abort finished.

In the promotion test, the manager restarted after the Gateway acknowledged a 50%
capacity transfer. A new manager Pod running the same image resumed the handoff and
settled the candidate revision on four ready primary pods. All 384 model-list probes
succeeded, and the 189 capacity samples peaked at five pods. The controller checks
live Pod occupancy before allocating surge so a terminating pod still uses its slot.

[Reproduction commands](gateway-routing.md) · [Captured metrics and versions](gateway-routing-evidence.json)

## 2026-12-04 candidate quality evidence

The Kind fixture sent four synthetic support tickets to a candidate classifier.
All four responses returned HTTP 200 with valid JSON and incorrect categories.
The operational error gate passed at zero. The required external evaluation
scored 0/4, the revision was rejected, and the restored primary scored 4/4.
Prometheus also scraped a passing evaluation for a different run. The controller
kept the candidate held until it received evidence for the current run.

[Evaluation contract and reproduction commands](quality-gates.md) · [Captured rollout report](quality-gate-evidence.json)

## 2026-12-04 owned evaluator Job evidence

The 4/4 evaluation finished under the same Job UID after a manager replacement.
Approval promoted the candidate to two ready primary pods. A separate candidate
returned four HTTP 200 responses with zero correct classifications and rolled back
to the promoted revision. The passing Job sent four requests through its dedicated
engine Service. The shim reported 335 starts for the 335 ordinary client requests.
Both Jobs completed with service-account token mounting disabled and received a
one-hour TTL after their reports were durable.

[Evaluator Job runbook](evaluation-jobs.md) · [Captured Kind reports](evaluation-jobs-evidence.json)

## 2026-12-04 persistent model staging evidence

On single-node Kind 1.35.8, two llama.cpp `server-b10731` pods used one
ReadWriteOnce claim for Qwen3 at Hub commit
`50968a4468ef4233ed78cd7c3de230dd1d61a56b`. One init container published the
Q4_K_M artifact and the other reused it. A probe confirmed Hub egress was
blocked before both pods were replaced. The replacement init containers
reported PVC reuse, the Service returned the `qwen3` model, and a streaming
chat response ended with `[DONE]`. An update to an uncached file exceeded the
40-second progress deadline and reverted to revision `75887d7787` with both
replicas ready. Local tests cover restart after interruption and concurrent
publication.

[Persistent Hub setup](hub-cache.md)

## 2026-12-04 secured Prometheus evidence

Kind ran Prometheus 3.10.0 with TLS and basic authentication. The autoscaler
held two replicas before the named Secret permission was granted and again
after Prometheus returned HTTP 401. The next valid Secret restored
`AutoscalingActive` with the same manager Pod UID. The named Secret grant
left the Prometheus server key inaccessible to the controller. The canary
held at 50% while its authenticated query returned HTTP 401. After the Secret
was corrected, the candidate shim query returned 1 and passed its threshold.
Manual approval promoted revision `758d474bb7` to two ready replicas. With
mutual TLS enabled, an untrusted replacement client certificate held autoscaling.
A newly signed client certificate restored `AutoscalingActive` with the same
manager Pod UID and zero restarts. Local HTTPS tests also verified bearer auth,
hostname and CA verification, and rejection of redirects.

[Secured Prometheus queries](prometheus-auth.md)

## 2026-12-04 shadow evaluation evidence

Envoy Gateway 1.10.0 mirrored 125 of 512 chat requests at a configured 25% sample.
All 512 responses matched the primary's expected answer. Prometheus recorded
512 primary starts and zero production starts on the candidate. The overloaded
single-slot evaluator scored three copies and dropped 122. The fixture exercised
default-off routing, unsupported Gateway capability, evidence expiry, and mirror
withdrawal on abort.

A separate unhealthy candidate scored 0/32 and rolled back to the original
primary at zero live candidate weight. A healthy candidate scored 40/40, drained
the mirror, and reached the first live rung at 50%. Tests also verify that
queries select the acknowledged candidate's revision and evaluation run.

[Shadow evaluation runbook](shadow-evaluation.md) · [Captured run](shadow-evaluation-evidence.json)

## 2026-12-05 request activation evidence

The KEDA spike woke a `ModelDeployment` through `/scale` and streamed to
completion. KEDA created an HPA targeting the same resource. PR-16 uses an
LLMCP activator and leaves replica decisions in the existing controller.

The native Kind fixture verified two concurrent cold streams, one upstream
forward per request, and HTTP 429 for excess demand. The two admitted cold
requests waited an average of 17.18 seconds with the deterministic fixture.
A long-running stream and an unavailable demand endpoint kept serving capacity
up. Quota, image, and PVC failures each returned HTTP 503. A conflicting HPA
held the workload warm. Removing it restored scale-to-zero. Envoy Gateway
streamed from zero and held two ready replicas at the 50% canary rung through
the idle window. After abort, the model returned to zero.

The manager restart preserved zero serving replicas, and a replacement activator
accepted and forwarded a new cold stream. Disabling activation from zero
restored direct serving, removed the activator resources, and preserved the
control Secret. Kind used locally compiled Linux images while Docker Hub's Go
base-image fetch was stalled.

[Activation runbook](activation.md) · [Ownership decision](adr/0009-native-activation.md) · [Captured Kind results](activation-evidence.json)

## 2026-12-03 multi-engine foundation

The controller resolves the stable and candidate profiles from their own revisions.
The model renderer supplies each engine with a local artifact path or a writable cache
directory, and attaches the matching pod volumes. The existing revision format records
the PVC name and path. Publish new model versions at different paths and keep older
paths for rollback.

`make test`, `make lint`, Mermaid rendering and Chainsaw schema validation passed.
The mixed-profile envtest verifies the saved engine image, command, readiness probe,
shim health path and PVC mount through an abort after a reconciler restart. In a
single-node Kind cluster, the pinned llama.cpp image served normal and streaming chat
requests with Qwen3 weights from OCI, Hugging Face and a prepopulated PVC. The PVC also
served after a pod restart and remained bound after its ModelDeployment was deleted.

All eight standard Chainsaw suites passed on the updated controller in Kind with
Prometheus. The optional monitoring resync suite also passed in its own disposable
cluster. The workflow's streaming check measured a p95 TTFT-to-duration ratio of
0.20 against its limit of 0.50. Regenerating the CRD, RBAC, deepcopy code and API
reference reproduced their previous checksums.

## 2026-12-04 GPU runtime conformance

The pushed placement/runtime slice passed [Tests](https://github.com/surajm20061998/LLM_Inference_Control_Plane/actions/runs/47248507633), [Lint](https://github.com/surajm20061998/LLM_Inference_Control_Plane/actions/runs/47248507507) and [Kind E2E](https://github.com/surajm20061998/LLM_Inference_Control_Plane/actions/runs/47248507491). The local CPU smoke also verified an expected `Insufficient nvidia.com/gpu` scheduling condition in a cluster without that resource.

The [runtime conformance guide](gpu-runtime.md) gives the commands to boot and test
each pinned candidate. Local verification covers deterministic Pod rendering, input
validation, and the harness against mocked Kubernetes and HTTP responses. A real
GPU run is the remaining gate for engine runtime support.

## Current verification record

On 2026-09-10 the regenerated manifests and API reference were deterministic and the
following checks passed:

```text
GOCACHE=/tmp/llmcp-final-gocache make test               # every package; 89 controller specs
make lint                                                # 0 issues
GOCACHE=/tmp/llmcp-final-race-gocache go test -race ./cmd/shim ./internal/analysis -count=1
KUBEBUILDER_ASSETS="$(pwd)/bin/k8s/1.36.2-darwin-arm64" \
  go test ./internal/controller -run TestController -count=1 -ginkgo.focus='Legacy revision migration'
make docs-mermaid-check                                  # 8 README diagrams render
make chainsaw-lint                                       # suites 01-09 valid
git diff --check
```

The full unit/envtest run passed every package, including the controller suite against
Kubernetes 1.36.2 envtest binaries. The generated CRD, RBAC, deepcopy output and API
reference were regenerated twice and retained identical SHA-256 values. A live isolated
Kind run and the remaining dashboard screenshots were attempted but not claimed:
Docker Desktop's client was available while its server returned `EOF`, including with
host access. Those cluster-only evidence items remain open rather than being replaced
by mock dashboard values. The nightly workflow now contains the live lanes, but it is
not evidence until GitHub Actions has executed it successfully.

## 2026-10-08 nightly lane: root causes and live Kind evidence

`e2e-monitoring.yml` had failed every scheduled run since it was added. Each
suite hid the next, because the canary step runs under `set -e`; running them
one by one on Kind found these faults:

| Where | Fault | Fix |
|---|---|---|
| 03 | Never changed the spec, so no canary could start (a first revision is not canaried) | Ship a healthy new revision before asserting `Canarying` |
| 09 | Guarded on `kubectl config current-context`, which is always `chainsaw` inside Chainsaw | Context check in the Makefile; node `providerID` check in the suite |
| 08 | `length(null)` on cleared checks is a JMESPath type error, which Chainsaw does not retry | Empty-list fallback inside `length()`; guarded by `TestChainsawExpressionsAreNullSafe` |
| 04, 07 | `failedRevision != ''` is true when status.canary is absent, so it could pass vacuously | Also exclude `null` |
| controller | A canary rollback was reported as `RolloutStalled`; `CanaryRolledBack` never fired | `StallReverted` keys the stall event |
| controller | After a rollback the phase stayed `Progressing` forever | Converged rollback reports `Progressing=False/RevisionRejected`, phase `Available` |
| controller | The pass after a rollback planned from a stale cache read, recreated the canary, and its conflict retry overwrote the rollback | Uncached `APIReader` read; `updateStatus` refuses a stale plan |
| analysis | `error-rate` matched no series for a variant with zero 5xx, so a healthy canary was Inconclusive forever | Traffic-tied zero: `(5xx or 0 * total) / total` |

Every new unit/envtest guard was checked by reintroducing the bug it catches.
Local Kind (Docker 8 GiB / 6 CPU), each job's steps run verbatim from the workflow
(the canary suites in one `set -e` pass, final code):

```text
09-observability-resync   PASS (612s)
03-canary-promote         PASS (181s)
04-canary-rollback        PASS (89s)
07-metric-isolation       PASS (138s)
08-canary-ladder          PASS (151s)
make verify-ttft          PASS (ttft_p95/duration_p95 = 0.200 < 0.50)
make verify               PASS (0 lint issues, every package)
```

Not yet evidence: a green GitHub Actions run of the workflow, which needs these
changes pushed.

## PR-04 revision/configuration safety

The hardening now:

- fails closed when the recorded stable revision is missing instead of rendering the
  live candidate under the stable revision label;
- pins `status.stableRevision`, `status.lastGoodRevision`, and the active canary's
  target, stable, and failed revisions during history pruning;
- rejects llama.cpp arguments and environment variables that could override
  controller-owned model, endpoint, concurrency, metrics, cache, or credential
  settings;
- uses the API-key environment name expected by the pinned llama.cpp image;
- writes a `v2` revision envelope and keeps an explicit decoder for the original
  unversioned bytes;
- adopts an equivalent steady legacy workload without inventing a rollout, preserves
  sticky legacy failures, and holds an active old-telemetry rung for explicit abort
  without changing its Deployments, counters, readiness target, or timestamps;
- removes Service-only port from new workload identity and includes startup timeout;
- freezes effective engine image, shim image, defaults and derived thread count in
  the rollback payload.

Verification on 2026-09-10:

```text
GOCACHE=/tmp/llmcp-revision-gocache go test ./internal/revision ./internal/engine -count=1
ok  github.com/surajm20061998/LLM_Inference_Control_Plane/internal/revision
ok  github.com/surajm20061998/LLM_Inference_Control_Plane/internal/engine

KUBEBUILDER_ASSETS="$(pwd)/bin/k8s/1.36.2-darwin-arm64" \
  go test ./internal/controller -run TestController -count=1 \
  -ginkgo.focus='Legacy revision migration'
ok  github.com/surajm20061998/LLM_Inference_Control_Plane/internal/controller

GOCACHE=/tmp/llmcp-final-gocache make test
ok  github.com/surajm20061998/LLM_Inference_Control_Plane/cmd/shim
ok  github.com/surajm20061998/LLM_Inference_Control_Plane/internal/analysis
ok  github.com/surajm20061998/LLM_Inference_Control_Plane/internal/canary
ok  github.com/surajm20061998/LLM_Inference_Control_Plane/internal/controller
ok  github.com/surajm20061998/LLM_Inference_Control_Plane/internal/engine
ok  github.com/surajm20061998/LLM_Inference_Control_Plane/internal/observability
ok  github.com/surajm20061998/LLM_Inference_Control_Plane/internal/revision
```

The wire contract and field classification are recorded in
[ADR 0008](adr/0008-versioned-workload-revisions.md). Legacy hashes are never
recalculated. Adoption requires canonical legacy bytes, matching persisted identity,
unchanged legacy-recorded workload fields, and compatible live Deployment evidence.
If that evidence is absent or contradictory, migration fails closed instead of
guessing. The envtest fixture exercises the API server, Deployments and
ControllerRevision objects in process. The remaining PR-04 evidence is a packaged
old-controller-to-new-controller upgrade on a disposable Kind cluster.
