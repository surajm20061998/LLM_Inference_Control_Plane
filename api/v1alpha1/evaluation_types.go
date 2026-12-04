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
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PrePromotionEvaluationSpec defines the required evaluator Job and the
// quality policy its result must meet.
type PrePromotionEvaluationSpec struct {
	// Image is the evaluator image pinned to a SHA-256 digest.
	// +required
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[a-f0-9]{64}$`
	Image string `json:"image"`

	// Dataset is mounted read-only at /dataset in the evaluator.
	// +required
	Dataset EvaluationDatasetRef `json:"dataset"`

	// Resources configures the evaluator's requests and limits.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Timeout bounds the evaluator Job with an active deadline. Valid values
	// are whole seconds between 1 second and 30 minutes, inclusive.
	// +optional
	// +kubebuilder:default="5m"
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// MinSamples is the minimum number of scored examples the Job must report.
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100000
	MinSamples int32 `json:"minSamples"`

	// Scores lists the named aggregate scores required for promotion. The
	// result must supply each listed score exactly once.
	// +required
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Scores []EvaluationScoreThreshold `json:"scores"`
}

// ResolvedTimeout returns the active deadline for an evaluator Job.
func (e *PrePromotionEvaluationSpec) ResolvedTimeout() time.Duration {
	if e.Timeout == nil {
		return 5 * time.Minute
	}
	return e.Timeout.Duration
}

// EvaluationDatasetRef identifies one version of a same-namespace dataset.
// +kubebuilder:validation:XValidation:rule="has(self.configMap) != has(self.persistentVolumeClaim)",message="set exactly one of configMap and persistentVolumeClaim"
type EvaluationDatasetRef struct {
	// Version identifies the exact dataset contents.
	// +required
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9._:-]*$`
	Version string `json:"version"`

	// ConfigMap references an immutable ConfigMap.
	// +optional
	ConfigMap *corev1.LocalObjectReference `json:"configMap,omitempty"`

	// PersistentVolumeClaim references a prepared filesystem dataset. The
	// owner must keep its contents immutable for the specified version.
	// +optional
	PersistentVolumeClaim *corev1.LocalObjectReference `json:"persistentVolumeClaim,omitempty"`
}

// EvaluationScoreThreshold defines an inclusive minimum for a named score.
type EvaluationScoreThreshold struct {
	// Name is the result field's score name.
	// +required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9._:-]*$`
	Name string `json:"name"`

	// Min is a fraction greater than zero and at most one.
	// +required
	Min resource.Quantity `json:"min"`
}

// EvaluationScoreResult records a measured score and its required minimum.
type EvaluationScoreResult struct {
	// Name identifies the configured score.
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// Score preserves the measured decimal without rounding across a threshold.
	// +kubebuilder:validation:MaxLength=64
	Score string `json:"score"`

	// MinimumScore is the inclusive lower bound used to judge this score.
	MinimumScore resource.Quantity `json:"minimumScore"`
}
