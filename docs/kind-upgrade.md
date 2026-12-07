# Rehearse an installed controller upgrade on Kind

This check installs the controller from `69c8e35`, which writes unversioned `ControllerRevision` payloads and predates namespace-scoped shim telemetry. It then installs the controller from the current checkout. The fixture uses the deterministic CPU engine with two stable replicas and a separate four-replica workload with a running canary. [Revision wire format](adr/0008-versioned-workload-revisions.md)

## Build and run

Use a disposable single-node Kind cluster. The script applies both versions of the CRD and controller installer to that cluster. It requires Docker, Kind, `kubectl`, `jq`, `curl`, and the repository's pinned Kustomize executable. Run from the repository root.

```bash
upgrade_work=$(mktemp -d)
export KUBECONFIG="$upgrade_work/kubeconfig"
export UPGRADE_TEST_LEGACY_SOURCE="$upgrade_work/legacy"
export UPGRADE_TEST_EVIDENCE="$upgrade_work/evidence"
export UPGRADE_TEST_CONTEXT=kind-llmcp-upgrade-verify
mkdir -p "$UPGRADE_TEST_LEGACY_SOURCE" "$upgrade_work/model"
git archive 69c8e35835ea5e00fdeccfbffef832362529c5ea | tar -x -C "$UPGRADE_TEST_LEGACY_SOURCE"
printf 'upgrade fixture model\n' > "$upgrade_work/model/model.gguf"

make kustomize
docker build -t llmcp-upgrade-manager:69c8e35 "$UPGRADE_TEST_LEGACY_SOURCE"
docker build -f "$UPGRADE_TEST_LEGACY_SOURCE/Dockerfile.shim" --build-arg VERSION=69c8e35 \
  -t llmcp-upgrade-shim:69c8e35 "$UPGRADE_TEST_LEGACY_SOURCE"
docker build -t llmcp-upgrade-manager:current .
docker build -f Dockerfile.shim --build-arg "VERSION=$(git rev-parse --short HEAD)" \
  -t llmcp-upgrade-shim:current .
docker build -f Dockerfile.fakeengine -t llmcp-upgrade-engine:fixture .
docker build -f Dockerfile.model -t llmcp-upgrade-model:fixture "$upgrade_work/model"

kind create cluster --name llmcp-upgrade-verify --image kindest/node:v1.35.8
bash hack/verify/kind-upgrade.sh
```

The script side-loads the old and new shim images under the same fixture tag. The legacy Pods keep their running image. Replacement Pods use the new shim. This isolates the telemetry-format migration from changes to the model manifest or shim image reference. For an actual deployment, plan the controller and shim upgrade together and use versioned or digest-pinned images.

## Read the results

The evidence directory contains both installed manager Pod records, serving responses, revision history, and snapshots from before the upgrade, during the hold, and after recovery. Check that the steady workload retains its last good revision, the active canary's Pod templates and observation window are preserved during the hold, and the explicit abort removes the candidate and restores the prior serving revision. Both Services should return `demo-model` afterward.

On December 6, 2026, Kind v1.35.8 upgraded from `69c8e35` to the controller built from `f02de01`. All three unversioned revision payloads and their object UIDs were preserved. The active canary held at 25% with both Pod templates and its warm-up timestamp intact. The explicit abort rejected `6d79886647`, removed the candidate, and restored `7477cdd674`. The steady and recovered Services both listed `demo-model` and streamed through `[DONE]` after the upgrade. [Captured results](kind-acceptance-evidence.json)

The test leaves the cluster available for inspection. Remove it when finished.

```bash
kind delete cluster --name llmcp-upgrade-verify --kubeconfig "$KUBECONFIG"
```
