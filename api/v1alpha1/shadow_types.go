package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ShadowEvaluationSpec configures the bounded shadow evaluator.
type ShadowEvaluationSpec struct {
	// Image supplies the LLMCP shadow evaluator. Pin a digest for deployment.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Image string `json:"image"`

	// SamplePercent is the percentage of matching requests the Gateway copies.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	SamplePercent int32 `json:"samplePercent"`

	// ContentPattern is an RE2 expression evaluated on the first assistant response.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	ContentPattern string `json:"contentPattern"`

	// QualityGate specifies the sample and score thresholds for advancing to live traffic.
	QualityGate QualityGateSpec `json:"qualityGate"`

	// MaxConcurrency limits simultaneous evaluations. New copies are dropped when full.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16
	MaxConcurrency *int32 `json:"maxConcurrency,omitempty"`

	// MaxRequestBytes bounds a copied request body.
	// +optional
	// +kubebuilder:default=16384
	// +kubebuilder:validation:Minimum=256
	// +kubebuilder:validation:Maximum=262144
	MaxRequestBytes *int32 `json:"maxRequestBytes,omitempty"`

	// MaxOutputTokens caps generated tokens per shadow inference.
	// +optional
	// +kubebuilder:default=128
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=512
	MaxOutputTokens *int32 `json:"maxOutputTokens,omitempty"`

	// Timeout bounds reading, replaying and scoring one request, from 1s to 30s.
	// +optional
	// +kubebuilder:default="5s"
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// Retention keeps only aggregate score buckets in memory, from 1s to 10m.
	// Prometheus applies its own retention policy to scraped aggregates.
	// +optional
	// +kubebuilder:default="2m"
	Retention *metav1.Duration `json:"retention,omitempty"`
}

// ResolvedTimeout returns the total budget for one mirrored request.
func (s *ShadowEvaluationSpec) ResolvedTimeout() time.Duration {
	return durationOr(s.Timeout, 5*time.Second).Duration
}

// ResolvedRetention returns the lifetime of an aggregate bucket.
func (s *ShadowEvaluationSpec) ResolvedRetention() time.Duration {
	return durationOr(s.Retention, 2*time.Minute).Duration
}

// ShadowEvaluationStatus describes a candidate's shadow-only stage.
type ShadowEvaluationStatus struct {
	// Run identifies one candidate Deployment generation and evaluator policy.
	// +optional
	Run string `json:"run,omitempty"`
	// Ready indicates an acknowledged mirror to the ready evaluator.
	Ready bool `json:"ready"`
	// Reason summarizes readiness or the transition to live traffic.
	Reason string `json:"reason"`
	// Message describes the current observation.
	Message string `json:"message"`
	// Result records the most recent attributable quality evidence.
	// +optional
	Result *QualityGateResult `json:"result,omitempty"`
	// DrainUntil is the deadline for a prior copy to finish after route withdrawal.
	// +optional
	DrainUntil *metav1.Time `json:"drainUntil,omitempty"`
}
