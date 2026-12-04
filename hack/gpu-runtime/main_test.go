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

package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/engine"
)

func fixtureOptions(name string) options {
	return options{
		engine: name, namespace: "gpu-test", claim: "prepared-weights", modelPath: "/snapshots/model",
		modelRevision: strings.Repeat("0", 40),
	}
}

func TestRuntimePodUsesCandidateEngineAndProductionMounts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, image, contextFlag, concurrencyFlag, readiness, liveness string
		command                                                        []string
	}{
		{
			name: "vllm", image: "docker.io/vllm/vllm-openai:v0.34.0@sha256:",
			contextFlag: "--max-model-len", concurrencyFlag: "--max-num-seqs",
			readiness: "/health", liveness: "/health", command: []string{"vllm", "serve"},
		},
		{
			name: "sglang", image: "docker.io/lmsysorg/sglang:v0.5.23@sha256:",
			contextFlag: "--context-length", concurrencyFlag: "--max-running-requests",
			readiness: "/ready", liveness: "/ping", command: []string{"python3", "-m", "sglang.launch_server"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := fixtureOptions(tc.name)
			pod, err := runtimePod(opts)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engine.Get(v1alpha1.EngineType(tc.name)); err == nil {
				t.Fatal("a GPU candidate is registered in the public controller")
			}
			c := pod.Spec.Containers[0]
			digest, pinned := strings.CutPrefix(c.Image, tc.image)
			if !slices.Equal(c.Command, tc.command) || !pinned || len(digest) != 64 {
				t.Fatalf("unexpected launch command or image: %v %q", c.Command, c.Image)
			}
			for _, arg := range []string{tc.contextFlag, tc.concurrencyFlag, "/models/snapshots/model", testModelAlias} {
				if !slices.Contains(c.Args, arg) {
					t.Errorf("missing arg %q in %v", arg, c.Args)
				}
			}
			if c.StartupProbe.HTTPGet.Path != tc.readiness || c.ReadinessProbe.HTTPGet.Path != tc.readiness ||
				c.LivenessProbe.HTTPGet.Path != tc.liveness {
				t.Fatal("did not render the candidate's probe paths")
			}
			if gpu := c.Resources.Limits["nvidia.com/gpu"]; gpu.Value() != 1 {
				t.Fatal("expected one GPU resource")
			}
			restricted := ptr.Deref(c.SecurityContext.ReadOnlyRootFilesystem, false) &&
				ptr.Deref(pod.Spec.SecurityContext.RunAsNonRoot, false)
			if pod.Spec.RestartPolicy != corev1.RestartPolicyNever ||
				ptr.Deref(pod.Spec.AutomountServiceAccountToken, true) || !restricted {
				t.Fatal("test pod did not preserve the expected security and lifetime settings")
			}
			claim := pod.Spec.Volumes[0].PersistentVolumeClaim
			if len(pod.Spec.Volumes) != 4 || claim == nil || claim.ClaimName != opts.claim || !claim.ReadOnly ||
				!c.VolumeMounts[0].ReadOnly || pod.Spec.Volumes[3].EmptyDir.Medium != corev1.StorageMediumMemory {
				t.Fatal("candidate did not receive the model mount and bounded runtime volumes")
			}
			second, err := runtimePod(opts)
			if err != nil {
				t.Fatal(err)
			}
			firstBytes, err := json.Marshal(pod)
			if err != nil {
				t.Fatal(err)
			}
			secondBytes, err := json.Marshal(second)
			if err != nil || !bytes.Equal(firstBytes, secondBytes) {
				t.Fatalf("candidate render is not deterministic: %v", err)
			}
		})
	}
}

func TestRuntimePodRejectsInvalidInputs(t *testing.T) {
	t.Parallel()
	for _, mutate := range []func(*options){
		func(opts *options) { opts.engine = "llamacpp" },
		func(opts *options) { opts.modelRevision = "main" },
		func(opts *options) { opts.modelPath = "/snapshots/../outside" },
		func(opts *options) { opts.claim = "other-namespace/model" },
	} {
		opts := fixtureOptions("vllm")
		mutate(&opts)
		if _, err := runtimePod(opts); err == nil {
			t.Errorf("accepted invalid options: %#v", opts)
		}
	}
}
