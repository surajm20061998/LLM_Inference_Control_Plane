# Controller-owned candidate evaluations

Use `spec.rollout.canary.prePromotionEvaluation` to make an evaluator Job a required part of promotion. The controller starts the Job when a ready candidate reaches the promotion or approval gate. Operational analysis must still permit the rollout to reach that gate. Choose either the Job or the [external Prometheus evaluation](quality-gates.md) for a given canary.

```yaml
prePromotionEvaluation:
  image: registry.example.com/quality/classifier-evaluator@sha256:<digest>
  dataset:
    version: classification-v1
    configMap:
      name: classification-v1
  timeout: 5m
  minSamples: 4
  scores:
    - name: accuracy
      min: "1"
  resources:
    requests:
      cpu: 50m
      memory: 64Mi
    limits:
      cpu: 200m
      memory: 128Mi
```

Use an immutable ConfigMap or a bound filesystem PVC in the deployment namespace. Use a distinct version for each set of dataset contents. For a PVC, keep the selected dataset immutable for that version. The Job mounts it read-only at `/dataset`. A new dataset identity, Job definition, or candidate Deployment generation gets a new evaluation run.

## Evaluator contract

The digest-pinned image runs its default entrypoint as an unprivileged user with a read-only root filesystem. Service-account token automount is disabled. The runtime sets:

| Environment variable | Value |
|---|---|
| `LLMCP_EVALUATION_ENDPOINT` | HTTP URL for the candidate evaluation Service. Append the request path, such as `/v1/chat/completions`. |
| `LLMCP_EVALUATION_MODEL` | Model name to send in the inference request |
| `LLMCP_EVALUATION_RUN_ID` | Current run identity to return in the result |
| `LLMCP_EVALUATION_CANDIDATE_REVISION` | Immutable candidate revision |
| `LLMCP_EVALUATION_DATASET_VERSION` | Configured dataset version |
| `LLMCP_EVALUATION_DATASET_DIR` | Read-only dataset directory, `/dataset` |
| `LLMCP_EVALUATION_RESULT_PATH` | Writable termination-message file, `/dev/termination-log` |

The Service selects the candidate revision and targets the engine port. That keeps synthetic evaluation requests out of shim request rates and measured traffic exposure. The evaluator should complete successfully after scoring the dataset, including when it measures a low score. Write one JSON object to the result file before exiting:

```json
{"version":1,"runID":"<LLMCP_EVALUATION_RUN_ID>","sampleCount":4,"scores":{"accuracy":0.75}}
```

Use a message smaller than 2 KiB and include exactly the configured score names. Scores are JSON numbers from 0 to 1. The controller reads the message from the successful evaluator container of the matching owned Job. A score below a configured minimum rejects the candidate and restores the stable revision. A timeout, malformed result, insufficient samples, or unfinished Job holds promotion. [Kubernetes termination messages](https://kubernetes.io/docs/tasks/debug/debug-application/determine-reason-pod-failure/)

`status.rolloutReports` records the Job name and UID, scored sample count, measured scores, gate decision, and observed outcome. The controller records the result before removing the evaluation Service and giving the finished Job a one-hour TTL. It reuses a persisted result for the same run, including after a controller restart or while waiting for manual approval. Each Job has one completion and a zero retry budget. The controller cancels superseded runs whose evidence can no longer authorize promotion. [Kubernetes Job TTL](https://kubernetes.io/docs/concepts/workloads/controllers/ttlafterfinished/)

The evaluator can start while Kubernetes is still programming the new Service's endpoints. Allow a bounded readiness wait within the Job deadline before sending scored requests. The Kind evaluator retries its `/health` probe during that wait and sends each scored case once.

## Run the Kind fixture

Use the [external evaluation runbook](quality-gates.md#reproduce-the-kind-test) to prepare a disposable Kind cluster with the current manager, Prometheus, CPU ticket classifier, and placeholder model. Set `quality_cluster=llmcp-evaluation-check` before creating the cluster and stop before running `quality-gate.sh`. Then build and load the evaluator.

```bash
evaluator_tag=docker.io/library/llmcp-evaluator:verify
docker build -f test/evaluation/Dockerfile -t "$evaluator_tag" test
kind load docker-image --name "$quality_cluster" "$evaluator_tag"

# Import the digest reference into each node so containerd can use the
# pinned image with IfNotPresent.
for node in $(kind get nodes --name "$quality_cluster"); do
  evaluator_digest=$(docker exec "$node" ctr --namespace k8s.io images list |
    awk -v tag="$evaluator_tag" '$1 == tag { print $3 }')
  test -n "$evaluator_digest"
  evaluator_image="${evaluator_tag%:*}@$evaluator_digest"
  docker exec "$node" ctr --namespace k8s.io images tag "$evaluator_tag" "$evaluator_image"
done

EVALUATION_TEST_CONTEXT="kind-$quality_cluster" EVALUATION_TEST_IMAGE="$evaluator_image" \
  EVALUATION_TEST_EVIDENCE="$quality_workspace/job-evidence" bash hack/verify/evaluation-jobs.sh
```

The script watches the passing Job through a manager restart, compares the candidate shim's request count with ordinary client calls, approves the passing candidate, and then verifies rollback from a second candidate that returns incorrect classifications with HTTP 200. Use the runbook's cleanup commands after saving the evidence. [Captured Kind reports and Job identities](evaluation-jobs-evidence.json)

Use the multi-node Kind fixture to exercise the alternative dataset source. It mounts a prepopulated NFS-backed claim at `/dataset` and verifies that the passing Job permits promotion. [Shared storage acceptance](shared-storage.md)
