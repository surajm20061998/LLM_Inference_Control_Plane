/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package engine

import (
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

type gpuCandidate struct {
	typ   v1alpha1.EngineType
	image string
}

const (
	vllmCandidate   v1alpha1.EngineType = "vllm"
	sglangCandidate v1alpha1.EngineType = "sglang"
)

// GPUCandidate returns an unregistered profile for runtime conformance tests.
// The two linux/amd64 image manifests are pinned independently of their tags.
func GPUCandidate(name string) (Profile, error) {
	switch typ := v1alpha1.EngineType(name); typ {
	case vllmCandidate:
		return gpuCandidate{typ: typ, image: "docker.io/vllm/vllm-openai:v0.34.0@sha256:cf5b2fdd087eb4f6d261736967cc5cde974bd22ff4df50365f8fa419b6b4c484"}, nil
	case sglangCandidate:
		return gpuCandidate{typ: typ, image: "docker.io/lmsysorg/sglang:v0.5.23@sha256:f7876bef696ccf9cf75a2bf7ccb82970f5fac577f082fb8ca95c9a59d2160eb5"}, nil
	default:
		return nil, fmt.Errorf("engine candidate %q must be vllm or sglang", name)
	}
}

func (p gpuCandidate) Type() v1alpha1.EngineType { return p.typ }
func (p gpuCandidate) DefaultImage() string      { return p.image }

func (p gpuCandidate) Validate(spec *v1alpha1.ModelDeploymentSpec) error {
	if spec == nil || spec.Model.Source.PersistentVolumeClaim == nil || spec.Model.Source.Image != nil || spec.Model.Source.HuggingFace != nil {
		return fmt.Errorf("%s runtime test requires a prepopulated model directory on a PVC", p.typ)
	}
	engine := spec.Engine
	if engine.Type != p.typ {
		return fmt.Errorf("%s runtime test received mismatched engine type %q", p.typ, engine.Type)
	}
	if engine.Image != "" && engine.Image != p.image {
		return fmt.Errorf("%s runtime test requires its pinned candidate image", p.typ)
	}
	if engine.Threads != nil || len(engine.ExtraArgs) != 0 || len(engine.Env) != 0 || engine.APIKeySecretRef != nil {
		return fmt.Errorf("%s runtime test requires the standard arguments and environment", p.typ)
	}
	limit := engine.Resources.Limits["nvidia.com/gpu"]
	if limit.Cmp(resource.MustParse("1")) != 0 {
		return fmt.Errorf("%s runtime test requires a limit of one nvidia.com/gpu", p.typ)
	}
	return nil
}

func (p gpuCandidate) Build(bc BuildContext) (BuildResult, error) {
	if bc.MD == nil || bc.ModelPath == "" || bc.CacheDir != "" {
		return BuildResult{}, fmt.Errorf("%s runtime test requires a resolved local model path", p.typ)
	}
	spec := &bc.MD.Spec
	if err := p.Validate(spec); err != nil {
		return BuildResult{}, err
	}
	port := bc.Port
	if port == 0 {
		port = naming.EnginePort
	}
	args := []string{"--host", "0.0.0.0", "--port", strconv.Itoa(int(port)), "--served-model-name", spec.Model.Name}
	contextSize := strconv.Itoa(int(int32OrDefault(spec.Engine.ContextSize, defaultContextSize)))
	concurrency := strconv.Itoa(int(int32OrDefault(spec.Engine.MaxConcurrency, defaultMaxConcurrency)))
	container := corev1.Container{
		Name: ContainerName, Image: p.image, ImagePullPolicy: corev1.PullIfNotPresent,
		Resources: *spec.Engine.Resources.DeepCopy(), SecurityContext: hardenedSecurityContext(),
		Ports: []corev1.ContainerPort{{Name: naming.PortNameEngine, ContainerPort: port, Protocol: corev1.ProtocolTCP}},
		Env: []corev1.EnvVar{
			{Name: "HOME", Value: "/cache"}, {Name: "XDG_CACHE_HOME", Value: "/cache"},
			{Name: "HF_HOME", Value: "/cache/huggingface"}, {Name: "TMPDIR", Value: "/tmp"},
			{Name: "HF_HUB_OFFLINE", Value: "1"}, {Name: "TRANSFORMERS_OFFLINE", Value: "1"},
		},
	}
	if p.typ == sglangCandidate {
		container.Command = []string{"python3", "-m", "sglang.launch_server"}
		container.Args = append(args, "--model-path", bc.ModelPath, "--context-length", contextSize,
			"--max-running-requests", concurrency, "--enable-metrics")
		container.Env = append(container.Env, corev1.EnvVar{Name: "SGLANG_CACHE_DIR", Value: "/cache/sglang"})
		return BuildResult{Container: container, HealthPath: "/ready", LivenessPath: "/ping"}, nil
	}
	container.Command = []string{"vllm", "serve"}
	container.Args = append([]string{bc.ModelPath}, args...)
	container.Args = append(container.Args, "--max-model-len", contextSize, "--max-num-seqs", concurrency)
	container.Env = append(container.Env, corev1.EnvVar{Name: "VLLM_NO_USAGE_STATS", Value: "1"})
	return BuildResult{Container: container, HealthPath: "/health"}, nil
}
