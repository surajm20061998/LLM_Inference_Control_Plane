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

// Command gpu-runtime renders the candidate GPU engine conformance pod.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/controller"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/engine"
)

const testModelAlias = "llmcp-gpu-smoke"

type options struct {
	engine, namespace, claim, modelPath, modelRevision, runtimeClass string
}

func main() {
	var opts options
	flag.StringVar(&opts.engine, "engine", "", "vllm or sglang")
	flag.StringVar(&opts.namespace, "namespace", "", "namespace containing the prepared claim")
	flag.StringVar(&opts.claim, "claim", "", "existing filesystem PVC")
	flag.StringVar(&opts.modelPath, "model-path", "", "absolute model directory on the claim")
	flag.StringVar(&opts.modelRevision, "model-revision", "", "artifact revision, recorded as a pod annotation")
	flag.StringVar(&opts.runtimeClass, "runtime-class", "", "optional existing Kubernetes RuntimeClass")
	flag.Parse()

	pod, err := runtimePod(opts)
	if err == nil {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(pod)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runtimePod(opts options) (*corev1.Pod, error) {
	if len(validation.IsDNS1123Label(opts.namespace)) != 0 {
		return nil, fmt.Errorf("a valid test namespace is required")
	}
	if !regexp.MustCompile(`^(?:[0-9a-f]{40}|sha256:[0-9a-f]{64})$`).MatchString(opts.modelRevision) {
		return nil, fmt.Errorf("model revision must be a 40-character commit SHA or a sha256 digest")
	}
	profile, err := engine.GPUCandidate(opts.engine)
	if err != nil {
		return nil, err
	}
	md := &v1alpha1.ModelDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: testModelAlias, Namespace: opts.namespace},
		Spec: v1alpha1.ModelDeploymentSpec{
			Model: v1alpha1.ModelSpec{Name: testModelAlias, Source: v1alpha1.ModelSourceSpec{
				PersistentVolumeClaim: &v1alpha1.PVCModelSource{ClaimName: opts.claim, Path: opts.modelPath},
			}},
			Engine: v1alpha1.EngineSpec{
				Type: profile.Type(), ContextSize: ptr.To(int32(2048)), MaxConcurrency: ptr.To(int32(4)),
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
					Limits: corev1.ResourceList{
						"nvidia.com/gpu": resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("16Gi"),
					},
				},
			},
			Placement: &v1alpha1.PlacementSpec{
				NodeSelector:     map[string]string{"kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64"},
				RuntimeClassName: opts.runtimeClass,
			},
			Serving: v1alpha1.ServingSpec{
				Shim:           v1alpha1.ShimSpec{Enabled: ptr.To(false)},
				StartupTimeout: &metav1.Duration{Duration: 10 * time.Minute},
				Runtime: &v1alpha1.ServingRuntimeSpec{
					TmpSizeLimit:          ptr.To(resource.MustParse("2Gi")),
					CacheSizeLimit:        ptr.To(resource.MustParse("4Gi")),
					SharedMemorySizeLimit: ptr.To(resource.MustParse("1Gi")),
				},
			},
		},
	}
	podSpec, err := controller.BuildEngineRuntimeProbe(md, profile)
	if err != nil {
		return nil, err
	}
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: opts.namespace, GenerateName: testModelAlias + "-" + opts.engine + "-",
			Labels:      map[string]string{"llmcp.io/gpu-runtime-probe": opts.engine},
			Annotations: map[string]string{"llmcp.io/smoke-model-revision": opts.modelRevision},
		},
		Spec: *podSpec,
	}, nil
}
