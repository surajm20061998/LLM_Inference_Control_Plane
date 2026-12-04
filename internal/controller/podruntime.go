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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/engine"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

const nvidiaGPU corev1.ResourceName = "nvidia.com/gpu"

// BuildEngineRuntimeProbe renders a standalone conformance-test pod through the
// serving pod builder. The caller supplies the profile without registering it
// in the operator or changing the public engine enum.
func BuildEngineRuntimeProbe(md *inferencev1alpha1.ModelDeployment, profile engine.Profile) (*corev1.PodSpec, error) {
	if err := profile.Validate(&md.Spec); err != nil {
		return nil, err
	}
	if err := validatePodRuntime(&md.Spec); err != nil {
		return nil, err
	}
	if err := validatePlacement(md.Spec.Placement); err != nil {
		return nil, err
	}
	applied, err := buildPodSpec(md, profile, inferencev1alpha1.VariantPrimary, renderOptions{})
	if err != nil {
		return nil, err
	}
	pod, err := applyConfigFrom[corev1.PodSpec](applied)
	if err != nil {
		return nil, err
	}
	pod.AutomountServiceAccountToken = ptr.To(false)
	pod.RestartPolicy = corev1.RestartPolicyNever
	pod.ActiveDeadlineSeconds = ptr.To(int64(1500))
	return pod, nil
}

func validatePodRuntime(spec *inferencev1alpha1.ModelDeploymentSpec) error {
	gpuLimit, hasLimit := spec.Engine.Resources.Limits[nvidiaGPU]
	gpuRequest, hasRequest := spec.Engine.Resources.Requests[nvidiaGPU]
	if hasRequest && (!hasLimit || gpuLimit.Cmp(gpuRequest) != 0) {
		return fmt.Errorf(".spec.engine.resources requests for %s must match its limit", nvidiaGPU)
	}
	if hasLimit && (gpuLimit.Sign() < 0 || !isWholeQuantity(gpuLimit)) {
		return fmt.Errorf(".spec.engine.resources.limits[%s] must be a nonnegative whole number", nvidiaGPU)
	}

	memoryLimit := spec.Engine.Resources.Limits[corev1.ResourceMemory]
	for _, volume := range runtimeVolumes(spec.Serving.Runtime) {
		if volume.size == nil {
			continue
		}
		if volume.size.Sign() <= 0 || !isWholeQuantity(*volume.size) {
			return fmt.Errorf(".spec.serving.runtime.%s must be a positive whole number of bytes", volume.field)
		}
		if volume.medium == corev1.StorageMediumMemory && memoryLimit.Sign() > 0 && volume.size.Cmp(memoryLimit) > 0 {
			return fmt.Errorf(".spec.serving.runtime.%s cannot exceed the engine memory limit", volume.field)
		}
	}
	return nil
}

func isWholeQuantity(quantity resource.Quantity) bool {
	// Quantity.Value rounds fractions up. Compare to the original quantity to
	// accept equivalent integer spellings such as 1000m and reject any fraction.
	return quantity.Cmp(*resource.NewQuantity(quantity.Value(), resource.DecimalSI)) == 0
}

type runtimeVolume struct {
	field     string
	name      string
	mountPath string
	medium    corev1.StorageMedium
	size      *resource.Quantity
}

func runtimeVolumes(runtime *inferencev1alpha1.ServingRuntimeSpec) []runtimeVolume {
	if runtime == nil {
		return nil
	}
	return []runtimeVolume{
		{field: "tmpSizeLimit", name: "engine-tmp", mountPath: "/tmp", size: runtime.TmpSizeLimit},
		{field: "cacheSizeLimit", name: "engine-cache", mountPath: "/cache", size: runtime.CacheSizeLimit},
		{field: "sharedMemorySizeLimit", name: "engine-shm", mountPath: "/dev/shm", medium: corev1.StorageMediumMemory, size: runtime.SharedMemorySizeLimit},
	}
}

// applyRuntimeVolumes gives only the engine these writable paths. The model
// volume, shim and root filesystem keep the permissions set by their builders.
func applyRuntimeVolumes(pod *corev1ac.PodSpecApplyConfiguration, container *corev1.Container, runtime *inferencev1alpha1.ServingRuntimeSpec) {
	for _, volume := range runtimeVolumes(runtime) {
		if volume.size == nil {
			continue
		}
		emptyDir := corev1ac.EmptyDirVolumeSource().WithSizeLimit(volume.size.DeepCopy())
		if volume.medium != "" {
			emptyDir.WithMedium(volume.medium)
		}
		pod.WithVolumes(corev1ac.Volume().WithName(volume.name).WithEmptyDir(emptyDir))
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: volume.name, MountPath: volume.mountPath})
	}
}

func validatePlacement(p *inferencev1alpha1.PlacementSpec) error {
	if p == nil {
		return nil
	}
	for key, value := range p.NodeSelector {
		if len(validation.IsQualifiedName(key)) != 0 || len(validation.IsValidLabelValue(value)) != 0 {
			return fmt.Errorf(".spec.placement.nodeSelector must contain valid Kubernetes labels")
		}
	}
	seen := make(map[[2]string]struct{}, len(p.TopologySpreadConstraints))
	for _, rule := range p.TopologySpreadConstraints {
		if len(validation.IsQualifiedName(rule.TopologyKey)) != 0 {
			return fmt.Errorf(".spec.placement.topologySpreadConstraints has an invalid topologyKey")
		}
		key := [2]string{rule.TopologyKey, string(rule.WhenUnsatisfiable)}
		if _, exists := seen[key]; exists {
			return fmt.Errorf(".spec.placement.topologySpreadConstraints repeats topologyKey %q with policy %q", rule.TopologyKey, rule.WhenUnsatisfiable)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func applyPlacement(pod *corev1ac.PodSpecApplyConfiguration, md *inferencev1alpha1.ModelDeployment) error {
	p := md.Spec.Placement
	if p == nil {
		return nil
	}
	pod.WithNodeSelector(p.NodeSelector)
	if p.RuntimeClassName != "" {
		pod.WithRuntimeClassName(p.RuntimeClassName)
	}
	if p.PriorityClassName != "" {
		pod.WithPriorityClassName(p.PriorityClassName)
	}
	if p.Affinity != nil {
		affinity, err := applyConfigFrom[corev1ac.AffinityApplyConfiguration](*p.Affinity)
		if err != nil {
			return fmt.Errorf("converting pod affinity: %w", err)
		}
		pod.WithAffinity(affinity)
	}
	for _, toleration := range p.Tolerations {
		config, err := applyConfigFrom[corev1ac.TolerationApplyConfiguration](toleration)
		if err != nil {
			return fmt.Errorf("converting pod toleration: %w", err)
		}
		pod.WithTolerations(config)
	}
	for _, rule := range p.TopologySpreadConstraints {
		pod.WithTopologySpreadConstraints(corev1ac.TopologySpreadConstraint().
			WithMaxSkew(rule.MaxSkew).
			WithTopologyKey(rule.TopologyKey).
			WithWhenUnsatisfiable(rule.WhenUnsatisfiable).
			WithLabelSelector(metav1ac.LabelSelector().WithMatchLabels(naming.ServiceSelector(md.Name))))
	}
	return nil
}
