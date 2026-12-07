# Persistent Hugging Face model staging

Use a filesystem PVC to reuse a pinned model after a pod restart or rollback. At startup, a non-root init container takes a lock for the repository, commit and file. It downloads into a staging directory and publishes the completed artifact with an atomic rename. Later pods reuse that published path directly. The engine mounts only its published artifact read-only.

## Configure a deployment

Build the stager and publish it to a registry reachable by the model pods, or load it into your dedicated Kind cluster. Replace `llmcp` with the name of your test cluster if it differs.

```bash
docker build -f Dockerfile.hub-stager -t llmcp-hub-stager:demo .
kind load docker-image llmcp-hub-stager:demo --name llmcp
```

Create a writable PVC named `hub-cache` in the ModelDeployment namespace. Set the following model source on a llama.cpp deployment. The example pins the Qwen3 GGUF used in the sample demos. For a release, reference the stager by its registry digest.

```yaml
model:
  name: qwen3
  source:
    huggingFace:
      repo: unsloth/Qwen3-0.6B-GGUF
      file: Qwen3-0.6B-Q4_K_M.gguf
      revision: 50968a4468ef4233ed78cd7c3de230dd1d61a56b
      cache:
        persistentVolumeClaim: hub-cache
        downloaderImage: llmcp-hub-stager:demo
```

Set `huggingFace.tokenSecretRef` for gated models. The kubelet injects the key into the init container. Keep that Secret and key present for replacement pods when the reference is required. Existing deployments can keep per-pod downloads by omitting both `revision` and `cache`.

## Verify reuse and retention

Check the init container log and wait for the deployment to serve. The first downloader logs `Published pinned Hub artifact`. A later pod using the same claim, repository, commit and file logs `Reused pinned Hub artifact from PVC`. Restart a pod with Hub egress blocked and call the normal serving endpoint to verify offline recovery. Preserve the PVC and ensure the engine, shim and stager images are locally available for that test.

Changing the Hub commit creates a new workload revision and a separate cached artifact. Rollback uses the previous commit and stager settings from revision history. Keep artifacts referenced by serving pods and retained revisions. The operator leaves the PVC and its contents in place after a deployment is deleted. Use a capacity limit on the claim and remove unused artifacts during maintenance. Keep lock files in place while any pods can stage against the claim.

Use one trust domain per cache claim. A single-node filesystem claim can serve pods placed on that node. For pods on multiple nodes, verify the storage supports their access mode, POSIX advisory locks, and atomic rename. The stager needs write access as UID/GID 65532. The kubelet must also be able to traverse the claim and resolve the engine's artifact subpath. For the Kind NFS fixture with root squashing, a cache root owned by `65532:65532` with mode `0755` allowed traversal and kept writes limited to the stager UID. Diagnose a missing claim or mount failure through Pod events, and download, access, or capacity errors through the `model-init` log. [Shared storage acceptance](shared-storage.md)

The stager can publish a full repository directory. The public llama.cpp profile serves a single GGUF file. Directory-based serving is covered by the separate GPU engine acceptance plan.
