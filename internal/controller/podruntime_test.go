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

package controller

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/engine"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

func TestPodPlacementAndRuntimeMounts(t *testing.T) {
	t.Parallel()
	md := cuNewMD()
	md.Spec.Placement = &inferencev1alpha1.PlacementSpec{
		NodeSelector:      map[string]string{"accelerator": "nvidia"},
		RuntimeClassName:  "nvidia",
		PriorityClassName: "inference",
		Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{
				Weight: 20, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{
					Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: []string{"gpu"},
				}}},
			}},
		}},
		Tolerations: []corev1.Toleration{{Key: "gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
		TopologySpreadConstraints: []inferencev1alpha1.TopologySpreadSpec{{
			MaxSkew: 1, TopologyKey: "kubernetes.io/hostname", WhenUnsatisfiable: corev1.DoNotSchedule,
		}},
	}
	md.Spec.Serving.Runtime = &inferencev1alpha1.ServingRuntimeSpec{
		TmpSizeLimit:          ptr.To(resource.MustParse("64Mi")),
		CacheSizeLimit:        ptr.To(resource.MustParse("256Mi")),
		SharedMemorySizeLimit: ptr.To(resource.MustParse("128Mi")),
	}
	md.Spec.Engine.Resources.Limits = corev1.ResourceList{nvidiaGPU: resource.MustParse("1")}
	built, err := buildPodSpec(md, cuProfile(t), inferencev1alpha1.VariantCanary, renderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod, err := applyConfigFrom[corev1.PodSpec](built)
	if err != nil {
		t.Fatal(err)
	}
	want := md.Spec.Placement
	if !reflect.DeepEqual(pod.NodeSelector, want.NodeSelector) || !reflect.DeepEqual(pod.Tolerations, want.Tolerations) ||
		!reflect.DeepEqual(pod.Affinity, want.Affinity) || ptr.Deref(pod.RuntimeClassName, "") != want.RuntimeClassName ||
		pod.PriorityClassName != want.PriorityClassName {
		t.Fatalf("rendered scheduling fields differ from placement: %#v", pod)
	}
	if len(pod.TopologySpreadConstraints) != 1 {
		t.Fatalf("expected one topology rule, got %#v", pod.TopologySpreadConstraints)
	}
	spread := pod.TopologySpreadConstraints[0]
	if spread.TopologyKey != want.TopologySpreadConstraints[0].TopologyKey || spread.MaxSkew != 1 ||
		spread.WhenUnsatisfiable != corev1.DoNotSchedule || spread.LabelSelector == nil ||
		!reflect.DeepEqual(spread.LabelSelector.MatchLabels, naming.ServiceSelector(md.Name)) {
		t.Fatalf("topology rule does not select this serving fleet: %#v", spread)
	}
	engineContainer := pod.Containers[0]
	if gpu := engineContainer.Resources.Limits[nvidiaGPU]; gpu.Value() != 1 {
		t.Fatalf("rendered GPU limit = %s, want 1", gpu.String())
	}
	if !ptr.Deref(engineContainer.SecurityContext.ReadOnlyRootFilesystem, false) ||
		!slices.Contains(engineContainer.VolumeMounts, corev1.VolumeMount{Name: engine.ModelVolumeName, MountPath: modelMountPath, ReadOnly: true}) {
		t.Fatal("runtime volumes changed root filesystem or model mount security")
	}
	for _, v := range runtimeVolumes(md.Spec.Serving.Runtime) {
		index := slices.IndexFunc(pod.Volumes, func(volume corev1.Volume) bool { return volume.Name == v.name })
		if index < 0 || pod.Volumes[index].EmptyDir == nil || pod.Volumes[index].EmptyDir.SizeLimit == nil ||
			pod.Volumes[index].EmptyDir.SizeLimit.Cmp(*v.size) != 0 || pod.Volumes[index].EmptyDir.Medium != v.medium {
			t.Errorf("runtime volume %s has an incorrect size or medium", v.name)
		}
		if !slices.Contains(engineContainer.VolumeMounts, corev1.VolumeMount{Name: v.name, MountPath: v.mountPath}) {
			t.Errorf("engine is missing writable mount %s", v.mountPath)
		}
		for _, init := range pod.InitContainers {
			if slices.ContainsFunc(init.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == v.name }) {
				t.Errorf("init container %s unexpectedly mounts engine volume %s", init.Name, v.name)
			}
		}
	}
}

func TestValidatePodRuntime(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, request, limit, shm, memory, wantError string
	}{
		{name: "CPU only"},
		{name: "GPU limit only", limit: "1"},
		{name: "equivalent whole quantities", request: "1", limit: "1000m"},
		{name: "GPU request only", request: "1", wantError: "must match its limit"},
		{name: "unequal GPU quantities", request: "1", limit: "2", wantError: "must match its limit"},
		{name: "fractional GPU", limit: "500m", wantError: "whole number"},
		{name: "negative GPU", limit: "-1", wantError: "nonnegative"},
		{name: "bounded shared memory", shm: "128Mi", memory: "1Gi"},
		{name: "zero shared memory", shm: "0", wantError: "positive whole number"},
		{name: "shared memory above memory limit", shm: "2Gi", memory: "1Gi", wantError: "cannot exceed the engine memory limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var spec inferencev1alpha1.ModelDeploymentSpec
			spec.Engine.Resources.Limits = corev1.ResourceList{}
			if tc.request != "" {
				spec.Engine.Resources.Requests = corev1.ResourceList{nvidiaGPU: resource.MustParse(tc.request)}
			}
			if tc.limit != "" {
				spec.Engine.Resources.Limits[nvidiaGPU] = resource.MustParse(tc.limit)
			}
			if tc.memory != "" {
				spec.Engine.Resources.Limits[corev1.ResourceMemory] = resource.MustParse(tc.memory)
			}
			if tc.shm != "" {
				spec.Serving.Runtime = &inferencev1alpha1.ServingRuntimeSpec{SharedMemorySizeLimit: ptr.To(resource.MustParse(tc.shm))}
			}
			err := validatePodRuntime(&spec)
			if tc.wantError == "" && err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
			if tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("want validation error containing %q, got %v", tc.wantError, err)
			}
		})
	}
}
