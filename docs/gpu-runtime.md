# GPU engine runtime conformance

The vLLM and SGLang candidate profiles can be rendered and exercised in an isolated Kubernetes namespace. The probe uses the same pod builder as the controller, including its non-root user, read-only root filesystem, PVC mount, scratch volumes and probes. The test Pod serves directly on port 8000. ModelDeployment registration, shim telemetry, canary promotion and rollback are separate release checks.

| Candidate | Image pinned by the renderer | Probe paths |
|---|---|---|
| vLLM | `vllm/vllm-openai:v0.34.0` | `/health` for startup, readiness and liveness. [Versioned CLI](https://docs.vllm.ai/en/v0.34.0/cli/serve/) |
| SGLang | `lmsysorg/sglang:v0.5.23` | `/ready` for startup and readiness, `/ping` for liveness. [Versioned HTTP server](https://github.com/sgl-project/sglang/blob/v0.5.23/python/sglang/srt/entrypoints/http_server.py) |

Both use a published `linux/amd64` image manifest digest and request one NVIDIA GPU. Use a trusted GPU cluster with an NVIDIA device plugin, a driver compatible with the pinned images, and a namespace labeled `llmcp.io/gpu-smoke=true`. The operator's standard serving user (UID/GID 65532) must be able to read the model directory. Prepare a bound filesystem PVC containing the model config, tokenizer, chat template and safetensors weights from a pinned model snapshot. A small instruct model such as Qwen2.5-0.5B-Instruct is a reasonable first fixture. [Kubernetes GPU scheduling](https://kubernetes.io/docs/tasks/manage-gpus/scheduling-gpus/) · [Model card](https://huggingface.co/Qwen/Qwen2.5-0.5B-Instruct)

From the repository root, set the following to match the prepared environment.

```bash
export GPU_SMOKE_CONTEXT='isolated-gpu-context'
export GPU_SMOKE_NAMESPACE='engine-smoke'
export GPU_SMOKE_CLAIM='prepared-models'
export GPU_SMOKE_MODEL_PATH='/snapshots/qwen2.5-0.5b-instruct'
export GPU_SMOKE_MODEL_REVISION='REPLACE_WITH_THE_ACTUAL_40_HEX_COMMIT'
# Optional if the cluster requires a particular existing RuntimeClass.
# export GPU_SMOKE_RUNTIME_CLASS='nvidia'

GPU_SMOKE_ENGINE=vllm bash hack/verify/gpu-runtime.sh --render
GPU_SMOKE_ENGINE=vllm bash hack/verify/gpu-runtime.sh
GPU_SMOKE_ENGINE=sglang bash hack/verify/gpu-runtime.sh
```

`--render` prints the Pod manifest using Go and requires no cluster access. Run mode also needs `kubectl`, `jq`, and `curl`. It checks the namespace label, PVC and GPU availability, creates one Pod, and opens a local port-forward. It checks model listing, chat, SSE termination with usage requested, and native Prometheus metrics. The result includes the node, observed image ID, and operator-supplied model revision. The script removes its Pod at exit and leaves the claim intact.

For release evidence, attach the smoke output for each profile with its GPU model, driver, Kubernetes version and model snapshot. The public controller continues to accept `llamacpp` while both candidates await real accelerator results.
