# Shadow evaluation before live traffic

Opt in when a fixed dataset misses request patterns that show up in production. The Gateway samples eligible requests while the candidate has zero live weight. The evaluator sends a bounded copy to the candidate engine and scores its first assistant message. When the required sample count and score pass, the controller withdraws the mirror, waits for acknowledgement and drain, and starts the normal canary ladder. A failing score uses the configured canary failure threshold and restores the stable revision.

## Configuration

Build `Dockerfile.shadow` and make the image available on the cluster. Pin its digest for deployments where the evaluation must be reproducible. On the Gateway canary, set `shadowEvaluation` inside `spec.rollout.canary.trafficRouting.gatewayAPI`. Keep the canary analysis provider configured so it can read the score.

```yaml
shadowEvaluation:
  image: llmcp-shadow-evaluator:verify
  samplePercent: 25
  maxConcurrency: 1
  maxRequestBytes: 4096
  maxOutputTokens: 32
  timeout: 2s
  retention: 30s
  contentPattern: '^\{"priority": "(urgent|routine)"\}$'
  qualityGate:
    datasetVersion: live-ticket-sample-v1
    evaluatorVersion: ticket-format-v1
    minSamples: 60
    minScore: "950m"
    maxAge: 1m
```

This policy checks the shape of a ticket classification. Choose a pattern and threshold that reflect the application's actual acceptance criteria. The score is scoped to the candidate revision, its evaluation run, and the configured policy versions.

The GatewayClass needs `HTTPRouteRequestPercentageMirror` and `HTTPRouteMethodMatching`. When the implementation omits its feature report, a platform administrator can declare verified support on that GatewayClass with the annotation `llmcp.io/percentage-mirror-supported: "true"`. A class that reports features must include both. An unsupported or rejected mirror is visible in `status.canary.gateway.shadow` and holds the candidate at zero live weight. [Gateway API v1.3 release notes](https://github.com/kubernetes-sigs/gateway-api/blob/main/CHANGELOG/1.3-CHANGELOG.md) · [Envoy Gateway v1.10 mirroring](https://gateway.envoyproxy.io/v1.10/tasks/traffic/http-request-mirroring/)

## Request and evidence boundaries

- The Gateway samples POST requests to `/v1/chat/completions`. The evaluator accepts eligible non-streaming JSON with plain-text messages. It skips tool-enabled, multimodal, and oversized requests, discards incoming credentials, and uses its own candidate request limits. The Gateway sends the primary's response to the client. The evaluator scores the candidate's output against the configured rule.
- The candidate gets a revision-specific engine Service. Those calls bypass the serving shim, so they stay out of request-start counters, observed request shares, and the built-in decision queries. Engine-native diagnostics can include shadow work. The stage reserves candidate capacity from the ModelDeployment's replica budget.
- Enable the feature only where the Gateway and evaluator may process a copy of the request body. The evaluator keeps aggregate scores in memory for the configured window and emits no prompt, response, or client credential data in metrics. Prometheus stores the scraped aggregates according to its own retention. Limit access to the evaluator Service to trusted Gateway and monitoring workloads.
- The evaluator drops excess copies immediately. Failed candidate calls, missing samples, and expired evidence hold the shadow stage. The normal canary still needs its operational checks when live traffic begins. Any separately configured quality gate or evaluator Job still applies before promotion.

## Reproduce the Kind check

Use a dedicated cluster named `llmcp-shadow-check`, the [Envoy and Prometheus setup](gateway-routing.md#reproduce-the-kind-run), and the current controller.

```bash
docker build -f Dockerfile.shadow -t llmcp-shadow-evaluator:verify .
docker build -t llmcp-shadow-engine:verify test/quality
docker build -f Dockerfile.shim -t llmcp-quality-shim:verify .
fixture_model=$(mktemp -d)
printf 'placeholder for deterministic test engine\n' > "$fixture_model/model.gguf"
docker build -f Dockerfile.model -t llmcp-quality-model:verify "$fixture_model"
kind load docker-image --name llmcp-shadow-check llmcp-shadow-evaluator:verify \
  llmcp-shadow-engine:verify llmcp-quality-shim:verify llmcp-quality-model:verify
```

```bash
export SHADOW_TEST_CONTEXT=kind-llmcp-shadow-check
export SHADOW_TEST_EVIDENCE=$(mktemp -d)
bash hack/verify/shadow-evaluation.sh
```

The script measures 512 deterministic chat requests, compares Gateway response bodies to the primary's expected answer, and reads the primary, candidate, and shadow counters from Prometheus. It covers default-off routing, unsupported capability, overload, evidence expiry, abort, and the passing and failing quality paths.

The single-slot overload run recorded a **24.4% sample** at the Gateway. The primary handled all 512 tracked client requests and the candidate shim recorded zero production request starts. The evaluator completed three copies and dropped 122 at its concurrency limit. The overload run used a high minimum sample count to hold the Gateway at zero candidate weight throughout the measurement. [Captured run](shadow-evaluation-evidence.json)

The separate decision tests scored **0/32** for the rejected candidate and **40/40** for the passing one. The rejected rollout restored the original primary. The passing rollout drained the mirror and proceeded to the 50% live canary rung.
