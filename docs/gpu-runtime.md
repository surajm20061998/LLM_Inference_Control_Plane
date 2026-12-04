# GPU engine runtime conformance

The vLLM and SGLang candidate profiles can be rendered and exercised in an isolated Kubernetes namespace. The probe uses the same pod builder as the controller, including its non-root user, read-only root filesystem, PVC mount, scratch volumes and probes. The test Pod serves directly on port 8000. ModelDeployment registration, shim telemetry, canary promotion and rollback are separate release checks.

| Candidate | Image pinned by the renderer | Probe paths |
|---|---|---|
| vLLM | `vllm/vllm-openai:v0.34.0` | `/health` for startup, readiness and liveness. [Versioned CLI](https://docs.vllm.ai/en/v0.34.0/cli/serve/) |
| SGLang | `lmsysorg/sglang:v0.5.23` | `/ready` for startup and readiness, `/ping` for liveness. [Versioned HTTP server](https://github.com/sgl-project/sglang/blob/v0.5.23/python/sglang/srt/entrypoints/http_server.py) |

Both use a published `linux/amd64` image manifest digest and request one NVIDIA GPU. Run the probes sequentially so they can share the same GPU and model PVC. Use a trusted GPU cluster with an NVIDIA device plugin, a compatible host driver, and a dedicated test namespace. The vLLM release image uses CUDA 13.0, and the pinned SGLang Dockerfile specifies CUDA 13.0.3. NVIDIA lists the 580 driver family as the minimum for CUDA 13.x minor-version compatibility. Choose a driver that natively supports both builds for the first run. [vLLM release](https://github.com/vllm-project/vllm/releases/tag/v0.34.0) · [SGLang Dockerfile](https://github.com/sgl-project/sglang/blob/v0.5.23/docker/Dockerfile) · [NVIDIA driver compatibility](https://docs.nvidia.com/deploy/cuda-compatibility/latest/minor-version-compatibility.html)

## Choose a GPU environment

Use an existing isolated GPU cluster if one is available. Otherwise, a temporary Ubuntu 24.04 x86-64 VM with one NVIDIA L4, 32 GiB of system RAM, and 100 GiB of disk is a starting point for this fixture. For example, AWS `g6.2xlarge` has one 24 GB L4, and the Deep Learning Base AMI dated 2026-09-15 documents driver 595.91.07 and the NVIDIA Container Toolkit. Run K3s on the VM and run the smoke commands over SSH or a private session. Review GPU quota, regional availability, and compute and disk charges before provisioning. [EC2 G6 specifications](https://aws.amazon.com/ec2/instance-types/g6/) · [AWS GPU AMI](https://docs.aws.amazon.com/dlami/latest/devguide/aws-deep-learning-ami-gpubasesinglecuda-ul2404-2026-09-16.html) · [K3s quickstart](https://docs.k3s.io/quick-start)

The repository is under a personal GitHub account. GitHub-hosted GPU larger runners require an organization on Team or Enterprise Cloud. For repeatable CI after the first run, use manual dispatch from a trusted ref on an ephemeral self-hosted runner with access to an isolated GPU cluster. Keep the GPU runner out of workflows triggered by pull requests. [Larger runner eligibility](https://docs.github.com/en/actions/concepts/runners/larger-runners) · [Self-hosted runner security](https://docs.github.com/en/actions/reference/security/secure-use#hardening-for-self-hosted-runners)

### Configure the device plugin on a dedicated K3s VM

Install K3s after the NVIDIA driver and container toolkit are installed. Run the commands on the dedicated VM in Bash with Helm, the Go version from `go.mod`, curl, jq, Git, and the Hugging Face CLI available. With K3s's NVIDIA runtime detected and the default runtime left as `runc`, both the device plugin and the probe need the `nvidia` RuntimeClass. An existing GPU cluster can skip this installation and use its own context, namespace, and RuntimeClass setup. [K3s NVIDIA runtime](https://docs.k3s.io/advanced#alternative-container-runtime-support) · [NVIDIA Helm chart values](https://github.com/NVIDIA/k8s-device-plugin/blob/v0.20.2/deployments/helm/nvidia-device-plugin/values.yaml)

```bash
set -euo pipefail
gpu_kubeconfig=$(mktemp)
sudo cat /etc/rancher/k3s/k3s.yaml >"$gpu_kubeconfig"
export KUBECONFIG="$gpu_kubeconfig"
export GPU_SMOKE_CONTEXT='default'
export GPU_SMOKE_RUNTIME_CLASS='nvidia'

nvidia-smi
kubectl --context "$GPU_SMOKE_CONTEXT" get runtimeclass "$GPU_SMOKE_RUNTIME_CLASS"
kubectl --context "$GPU_SMOKE_CONTEXT" label nodes --all nvidia.com/gpu.present=true
helm repo add nvdp https://nvidia.github.io/k8s-device-plugin
helm repo update nvdp
helm upgrade --install nvdp nvdp/nvidia-device-plugin \
  --kube-context "$GPU_SMOKE_CONTEXT" --namespace nvidia-device-plugin \
  --create-namespace --version 0.20.2 \
  --set runtimeClassName="$GPU_SMOKE_RUNTIME_CLASS" --wait --timeout 5m
kubectl --context "$GPU_SMOKE_CONTEXT" get nodes -o json |
  jq -e '.items[] | select(.status.allocatable["nvidia.com/gpu"] == "1") | .metadata.name'
```

### Prepare the pinned fixture

Mount the same immutable Qwen2.5-0.5B-Instruct snapshot for both engines. The operator's serving user (UID/GID 65532) must be able to traverse the directory and read its files. On a single-node VM, run the following on the GPU VM to publish a local PV and bind it to the probe claim. On a managed cluster, seed an existing filesystem PVC through your storage provider and use the same claim and path in the smoke commands. [Pinned model revision](https://huggingface.co/Qwen/Qwen2.5-0.5B-Instruct/tree/7ae557604adf67be50417f59c2c2f167def9a775) · [Weights checksum](https://huggingface.co/Qwen/Qwen2.5-0.5B-Instruct/blob/7ae557604adf67be50417f59c2c2f167def9a775/model.safetensors) · [Kubernetes local volumes](https://kubernetes.io/docs/concepts/storage/volumes/#local)

```bash
set -euo pipefail
export GPU_SMOKE_NAMESPACE='engine-smoke'
export GPU_SMOKE_CLAIM='prepared-models'
export GPU_SMOKE_MODEL_REVISION='7ae557604adf67be50417f59c2c2f167def9a775'
export GPU_SMOKE_MODEL_PATH="/snapshots/$GPU_SMOKE_MODEL_REVISION"

model_root=/var/lib/llmcp-gpu-smoke
snapshot_dir="$model_root$GPU_SMOKE_MODEL_PATH"
sudo install -d -m 0755 "$model_root" "$model_root/snapshots"
sudo install -d -m 0755 -o "$(id -u)" -g "$(id -g)" "$snapshot_dir"
hf download Qwen/Qwen2.5-0.5B-Instruct \
  config.json generation_config.json merges.txt model.safetensors \
  tokenizer.json tokenizer_config.json vocab.json LICENSE \
  --revision "$GPU_SMOKE_MODEL_REVISION" --local-dir "$snapshot_dir"
printf '%s  %s\n' \
  fdf756fa7fcbe7404d5c60e26bff1a0c8b8aa1f72ced49e7dd0210fe288fb7fe \
  "$snapshot_dir/model.safetensors" | sha256sum --check
jq -e '.chat_template | length > 0' "$snapshot_dir/tokenizer_config.json" >/dev/null
chmod a+r "$snapshot_dir"/*

kube=(kubectl --context "$GPU_SMOKE_CONTEXT")
gpu_host=$("${kube[@]}" get nodes -o json | jq -er '
  [.items[] | select(.status.allocatable["nvidia.com/gpu"] == "1")]
  | select(length == 1) | .[0].metadata.labels["kubernetes.io/hostname"]')
"${kube[@]}" create namespace "$GPU_SMOKE_NAMESPACE"
"${kube[@]}" label namespace "$GPU_SMOKE_NAMESPACE" llmcp.io/gpu-smoke=true
"${kube[@]}" apply -f - <<EOF
apiVersion: v1
kind: PersistentVolume
metadata:
  name: llmcp-gpu-smoke-models
spec:
  capacity:
    storage: 2Gi
  volumeMode: Filesystem
  accessModes: [ReadWriteOnce]
  storageClassName: ""
  persistentVolumeReclaimPolicy: Retain
  claimRef:
    namespace: "$GPU_SMOKE_NAMESPACE"
    name: "$GPU_SMOKE_CLAIM"
  local:
    path: "$model_root"
  nodeAffinity:
    required:
      nodeSelectorTerms:
        - matchExpressions:
            - key: kubernetes.io/hostname
              operator: In
              values: ["$gpu_host"]
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: "$GPU_SMOKE_CLAIM"
  namespace: "$GPU_SMOKE_NAMESPACE"
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: ""
  volumeName: llmcp-gpu-smoke-models
  resources:
    requests:
      storage: 2Gi
EOF
"${kube[@]}" -n "$GPU_SMOKE_NAMESPACE" wait "pvc/$GPU_SMOKE_CLAIM" \
  --for=jsonpath='{.status.phase}'=Bound --timeout=2m
```

## Run both probes and capture the evidence

From the repository root, set the following to match the prepared environment.

```bash
set -euo pipefail
gpu_evidence=$(mktemp -d)
printf 'Evidence directory %s\n' "$gpu_evidence"
git rev-parse HEAD >"$gpu_evidence/git-commit.txt"
kubectl --context "$GPU_SMOKE_CONTEXT" version -o json >"$gpu_evidence/kubernetes.json"
nvidia-smi --query-gpu=name,driver_version,memory.total --format=csv \
  >"$gpu_evidence/gpu.csv" # On the GPU VM. For a managed cluster, collect from the serving node.

gpu_smoke_status=0
for gpu_engine in vllm sglang; do
  GPU_SMOKE_ENGINE="$gpu_engine" bash hack/verify/gpu-runtime.sh --render \
    >"$gpu_evidence/$gpu_engine-pod.json"
  GPU_SMOKE_ENGINE="$gpu_engine" bash hack/verify/gpu-runtime.sh \
    2>&1 | tee "$gpu_evidence/$gpu_engine.log" || gpu_smoke_status=1
done
test "$gpu_smoke_status" -eq 0
```

`--render` prints the Pod manifest using Go and requires no cluster access. Run mode also needs `kubectl`, `jq`, and `curl`. It checks the namespace label, PVC and GPU availability, creates one Pod, and opens a local port-forward. It checks model listing, chat, SSE termination with usage requested, and native Prometheus metrics. The result includes the node, observed image ID, and operator-supplied model revision. The script removes its Pod at exit and leaves the claim intact.

Keep the evidence directory for each run. If a probe fails, use the Pod events to distinguish scheduling or image-pull failures from engine startup, then use the container logs to diagnose the failed check. On a disposable VM, export the evidence before terminating the instance and removing its dedicated disks. Keep the kubeconfig on the VM.

## Release gates

| Gate | Required evidence |
|---|---|
| Runtime conformance | Both logs show `PASS` for the exact rendered images and fixture. Capture hardware, driver, Kubernetes version, commit, and observed image IDs. One GPU is sufficient for this gate. |
| Operator integration | On an isolated cluster running a candidate controller build, verify both engines through the normal `ModelDeployment` Service and shim, including streaming and cancellation, namespace-scoped decision metrics, and restart from the same PVC. |
| Progressive delivery | With enough GPUs for concurrent GPU revisions and any defined promotion surge, promote a healthy candidate and induce a candidate-only regression. Verify rollback preserves the stable engine, image, and model revision and keeps the same client endpoint. |

The public compatibility matrix should cover only the hardware, images, and artifact sources exercised by the release tests. The public controller currently accepts `llamacpp`.
