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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// PlacementSpec configures how Kubernetes schedules a serving pod. An omitted
// field leaves the corresponding scheduling decision to Kubernetes.
type PlacementSpec struct {
	// NodeSelector requires the given node labels.
	// +optional
	// +kubebuilder:validation:MaxProperties=32
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Affinity contains native Kubernetes node and pod scheduling rules.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// Tolerations allow serving pods to schedule onto matching tainted nodes.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// TopologySpreadConstraints distribute serving pods across topology domains.
	// The operator limits each selector to this ModelDeployment in its namespace.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=8
	TopologySpreadConstraints []TopologySpreadSpec `json:"topologySpreadConstraints,omitempty"`

	// PriorityClassName refers to an existing Kubernetes PriorityClass.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	PriorityClassName string `json:"priorityClassName,omitempty"`

	// RuntimeClassName refers to an existing Kubernetes RuntimeClass.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	RuntimeClassName string `json:"runtimeClassName,omitempty"`
}

// TopologySpreadSpec describes a topology spread rule for the serving fleet.
type TopologySpreadSpec struct {
	// MaxSkew bounds the difference in the number of matching pods across domains.
	// +required
	// +kubebuilder:validation:Minimum=1
	MaxSkew int32 `json:"maxSkew"`

	// TopologyKey is the node label used to identify a topology domain.
	// +required
	// +kubebuilder:validation:MinLength=1
	TopologyKey string `json:"topologyKey"`

	// WhenUnsatisfiable controls whether a domain imbalance blocks scheduling.
	// +required
	// +kubebuilder:validation:Enum=DoNotSchedule;ScheduleAnyway
	WhenUnsatisfiable corev1.UnsatisfiableConstraintAction `json:"whenUnsatisfiable"`
}

// ServingRuntimeSpec provides size-limited emptyDir mounts on fixed engine paths.
// The volumes start empty on every pod replacement. The engine root filesystem
// and model artifact mounts keep their existing permissions.
type ServingRuntimeSpec struct {
	// TmpSizeLimit adds a disk-backed writable mount at /tmp when specified.
	// +optional
	TmpSizeLimit *resource.Quantity `json:"tmpSizeLimit,omitempty"`

	// CacheSizeLimit adds a disk-backed writable mount at /cache when specified.
	// Point the engine's framework cache at this path if it needs one.
	// +optional
	CacheSizeLimit *resource.Quantity `json:"cacheSizeLimit,omitempty"`

	// SharedMemorySizeLimit adds a memory-backed mount at /dev/shm. Data
	// written here counts against container memory. Set an appropriate memory limit.
	// +optional
	SharedMemorySizeLimit *resource.Quantity `json:"sharedMemorySizeLimit,omitempty"`
}
