# Shared storage acceptance on Kind

This check uses two Docker-backed Kind workers, real CPU llama.cpp, and three `ReadWriteMany` claims on one NFSv4.1 server. It checks the prepopulated GGUF mount, a pinned Hugging Face download and replacement rollout, and an evaluator Job that reads its dataset from a PVC.

## Prepare the Kind fixture

Use a disposable Docker-backed Kind cluster with at least two workers, the current controller, and the local monitoring stack. The controller must be configured for the local shim and its registry. The Docker host needs NFSv4 server support, and the worker images need `mount.nfs`. The standard [Kind setup](user-manual.md#1-start-the-local-stack) and [monitoring setup](user-manual.md#3-open-grafana-and-prometheus) supply the controller, registry, and Prometheus. Allow room for two model replicas, the initial pinned Hub download, and the local NFS data.

Build the fixture images from the repository root. The offline stager uses the same code with the Hub client offline. The evaluator is pinned by the digest reported by the local registry.

```bash
registry=localhost:5001
docker build -t llmcp-kind-nfs:verify test/shared-storage
make model-download

docker build -f Dockerfile.hub-stager -t "$registry/llmcp-storage-stager:online" .
printf 'FROM %s/llmcp-storage-stager:online\nENV HF_HUB_OFFLINE=1\n' "$registry" |
  docker build -f - -t "$registry/llmcp-storage-stager:offline" .
docker build -t "$registry/llmcp-storage-engine:verify" test/quality
docker build -f test/evaluation/Dockerfile -t "$registry/llmcp-storage-evaluator:verify" test

docker push "$registry/llmcp-storage-stager:online"
docker push "$registry/llmcp-storage-stager:offline"
docker push "$registry/llmcp-storage-engine:verify"
docker push "$registry/llmcp-storage-evaluator:verify"
evaluator=$(docker image inspect "$registry/llmcp-storage-evaluator:verify" \
  --format '{{range .RepoDigests}}{{println .}}{{end}}' |
  awk -v prefix="$registry/llmcp-storage-evaluator@" 'index($0,prefix)==1 {print; exit}')

STORAGE_TEST_CONTEXT=kind-llmcp \
  STORAGE_TEST_EVALUATOR="$evaluator" \
  STORAGE_TEST_EVIDENCE="$PWD/.build/shared-storage" \
  bash hack/verify/shared-storage.sh
```

The harness verifies the Kind provider identity, creates a fresh `llmcp-shared-storage` namespace, then prebinds the three claims. The NFS fixture needs a privileged container to run the Docker kernel's NFS server. It exports only fixture data to the Kind node addresses on the internal Docker network, with root squashing and zero published host ports. Cleanup removes the fixture namespace and PVs before stopping the server, then removes the temporary backing volume. [Fixture source](../test/shared-storage) · [Acceptance script](../hack/verify/shared-storage.sh)

If Docker stops during cleanup, verify that the fixture namespace and its PVs are gone before removing the stopped fixture container and its disposable volume. Both use the name `<cluster>-storage-nfs`.

## Read the results

| Scenario | Required result |
| --- | --- |
| Read-only prepopulated GGUF | Each worker's Pod lists the correct model and streams an answer. A write to `/models` fails with `Read-only file system` in each engine container. |
| Shared Hub cache | One worker publishes the pinned file and the other reuses it. A rollout to the Hub-offline stager replaces both Pods, retains one ready Pod per worker when settled, and produces two cache-reuse logs. Each replacement Pod streams an answer. |
| PVC evaluation | The candidate's evaluator Job mounts `/dataset` read-only, scores four correct HTTP responses, and records a passing report. The candidate becomes the stable revision. |

On December 7, 2026, all three claims bound on Kind. The two workers completed six Qwen3 streams across the read-only, cache-population and cache-reuse phases. There was one Hub publication, both replacement Pods reused the cache with the Hub client offline, and the PVC-backed evaluator scored 4/4 and promoted revision `5bf5f6778d`. [Captured results](kind-acceptance-evidence.json)

This acceptance covers a static NFSv4.1 filesystem on Kind. A cluster using a different storage class needs its own checks for multi-node mounts, POSIX locks, atomic rename, permissions, and failure behavior. [Persistent Hub staging](hub-cache.md) · [Evaluator Jobs](evaluation-jobs.md)
