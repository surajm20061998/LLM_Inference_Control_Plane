# Candidate quality gates

A canary can return HTTP 200 while producing the wrong result. For example, a support-ticket classifier can return valid JSON with an incorrect category. LLMCP can require a score from an external Prometheus evaluation before approving or promoting the candidate. HTTP error, latency, and traffic checks continue to run on the serving path. To run the evaluator in the cluster as part of the rollout, use a controller-owned Job. [Evaluator Jobs](evaluation-jobs.md)

## Configure the gate

Add `qualityGate` to `spec.rollout.canary.analysis` on a canary that uses Prometheus.

```yaml
analysis:
  provider:
    type: Prometheus
    address: http://prometheus-operated.monitoring.svc:9090
  qualityGate:
    datasetVersion: classification-v1
    evaluatorVersion: exact-match-v1
    minSamples: 4
    minScore: "1"
    maxAge: 5m
```

`minScore` sets an inclusive threshold between zero and one, with zero excluded. A score of `950m` means 95%. `minSamples` counts evaluated examples. `maxAge` defaults to five minutes. Use immutable identifiers for the dataset and evaluator, including any scoring-rule changes.

After the candidate becomes ready, `status.canary.revision` identifies the workload and `status.canary.evaluationRun` identifies its Deployment UID and generation. Send the evaluator's requests to the candidate only. Use a separate measurement path when evaluating synthetic data so it stays out of the operational traffic window. The Kind fixture port-forwards directly to the candidate engine and uses the shims separately for ordinary traffic.

Publish the following gauges together in a single scrape with identical label sets. The evaluator and its metrics source are trusted to score the specified candidate against the pinned dataset. Expose one sealed result at a time and expire completed runs after their freshness window.

| Gauge | Value |
|---|---|
| `llmcp_evaluation_samples` | Number of scored examples |
| `llmcp_evaluation_score` | Fraction meeting the scoring criteria, from 0 to 1 |
| `llmcp_evaluation_completed_timestamp_seconds` | Unix timestamp of completion in seconds |

Each gauge uses `namespace`, `model_deployment`, `candidate_revision`, `evaluation_run`, `dataset_version`, and `evaluator_version`. Keep prompts, responses, and individual examples out of metric labels and rollout reports. A new candidate revision or Deployment generation needs its own result. [Prometheus metric and label conventions](https://prometheus.io/docs/practices/naming/)

## Read the decision

The controller checks the required quality gate when operational policy would allow promotion or ask for approval. If manual approval is enabled, it checks the result again when the approval arrives. A measured score below the threshold rejects the revision. An evaluation must complete after the rollout begins and within `maxAge`. Missing, stale, duplicate, or insufficient evidence holds the candidate, including when the operational policy is `onInconclusive: Promote`.

```bash
kubectl -n "$namespace" get modeldeployment "$model_deployment" -o json |
  jq --arg revision "$candidate_revision" '.status.rolloutReports[] | select(.candidateRevision == $revision)'
```

The report includes the stable and candidate revisions, operational evidence window and check results, the external evaluation identities and score, the decision, and the observed serving outcome. The controller records the gate's decision before applying a promotion or rollback. Status keeps the latest report for each of the ten most recently evaluated revisions.

Custom PromQL checks can also select a candidate result with `{{.CandidateRevision}}` and `{{.EvaluationRun}}`. For example, this query reads the score for a versioned dataset and filters out old or undersized runs. The typed gate above adds its own consistency checks and required promotion policy. [PromQL instant vectors and matching](https://prometheus.io/docs/prometheus/latest/querying/operators/#logical-set-binary-operators)

```yaml
- name: evaluator-score
  query: |
    llmcp_evaluation_score{namespace="{{.Namespace}}",model_deployment="{{.ModelDeployment}}",
      candidate_revision="{{.CandidateRevision}}",evaluation_run="{{.EvaluationRun}}",
      dataset_version="classification-v1",evaluator_version="exact-match-v1"}
    and (llmcp_evaluation_samples{dataset_version="classification-v1",evaluator_version="exact-match-v1"} >= 4)
    and (llmcp_evaluation_completed_timestamp_seconds{dataset_version="classification-v1",
      evaluator_version="exact-match-v1"} >= time() - 300)
  thresholdRange:
    min: "1"
```

## Reproduce the Kind test

Use a disposable Kind cluster with Docker, Prometheus, `jq`, and Python 3. Reserve port 5001 for the dedicated test registry.

```bash
quality_workspace=$(mktemp -d)
export KUBECONFIG="$quality_workspace/kubeconfig"
quality_cluster=llmcp-quality-check

REGISTRY_NAME="$quality_cluster-registry" make e2e-up CLUSTER_NAME="$quality_cluster"
make monitoring-install
docker build -t llmcp-quality-fixture:verify test/quality
docker tag localhost:5001/llmcp-model:dev llmcp-quality-model:verify
kind load docker-image --name "$quality_cluster" llmcp-quality-fixture:verify llmcp-quality-model:verify
QUALITY_TEST_CONTEXT="kind-$quality_cluster" QUALITY_TEST_EVIDENCE="$quality_workspace/evidence" \
  bash hack/verify/quality-gate.sh
```

The evaluator scores four synthetic support tickets. The test checks that the rollout holds while evidence is missing and stays held after Prometheus scrapes a passing score for a different run. The candidate returns HTTP 200 for all four cases with incorrect categories. The failed score triggers rollback, and the original primary returns the expected categories. The test saves the HTTP results, per-revision report, and Kubernetes Events, then removes the fixture namespace. [Dataset](../test/quality/classification-v1.json) · [Fixture manifest](../test/quality/model.yaml) · [Live Kind evidence](quality-gate-evidence.json)

After collecting the evidence, remove the dedicated cluster and registry.

```bash
kind delete cluster --name "$quality_cluster" --kubeconfig "$KUBECONFIG"
docker rm -f "$quality_cluster-registry"
```
