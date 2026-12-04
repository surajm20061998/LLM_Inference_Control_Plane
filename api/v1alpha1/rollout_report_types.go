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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RolloutReportDecision describes what the required quality gate allowed.
// +kubebuilder:validation:Enum=Held;AwaitingApproval;PromotionAllowed;Rejected
type RolloutReportDecision string

const (
	// RolloutReportHeld indicates that usable evaluation evidence is pending.
	RolloutReportHeld RolloutReportDecision = "Held"
	// RolloutReportAwaitingApproval indicates that the gate passed and the
	// controller awaits operator approval.
	RolloutReportAwaitingApproval RolloutReportDecision = "AwaitingApproval"
	// RolloutReportPromotionAllowed indicates that the promotion may proceed.
	// The ModelDeployment phase reports progress of the actual handoff.
	RolloutReportPromotionAllowed RolloutReportDecision = "PromotionAllowed"
	// RolloutReportRejected indicates that the controller rejected the revision.
	RolloutReportRejected RolloutReportDecision = "Rejected"
)

// RolloutReportOutcome describes the completed serving transition.
// +kubebuilder:validation:Enum=Promoted;RolledBack
type RolloutReportOutcome string

const (
	// RolloutReportPromoted indicates that the candidate is serving as primary.
	RolloutReportPromoted RolloutReportOutcome = "Promoted"
	// RolloutReportRolledBack indicates that the recorded stable revision has
	// been restored and the candidate is gone.
	RolloutReportRolledBack RolloutReportOutcome = "RolledBack"
)

// RolloutReport summarizes the latest quality decision for a candidate revision.
type RolloutReport struct {
	// CandidateRevision identifies the immutable workload under evaluation.
	// +kubebuilder:validation:MaxLength=128
	CandidateRevision string `json:"candidateRevision"`

	// StableRevision identifies the serving revision at the start of the canary.
	// +kubebuilder:validation:MaxLength=128
	StableRevision string `json:"stableRevision"`

	// Decision records the controller's action at the promotion gate.
	Decision RolloutReportDecision `json:"decision"`

	// Outcome records the completed serving transition, when observed.
	// +optional
	Outcome RolloutReportOutcome `json:"outcome,omitempty"`

	// Reason identifies why the controller took its decision.
	// +kubebuilder:validation:MaxLength=128
	Reason string `json:"reason"`

	// Quality records the aggregate evaluation evidence and policy.
	Quality QualityGateResult `json:"quality"`

	// Operational records the most recent operational evidence that informed
	// the decision. It is omitted when there has been no analysis round.
	// +optional
	Operational *RolloutOperationalEvidence `json:"operational,omitempty"`
}

// QualityGateResult records the aggregate result of the required evaluation.
type QualityGateResult struct {
	// EvaluationRun identifies the specific candidate evaluation.
	// +kubebuilder:validation:MaxLength=128
	EvaluationRun string `json:"evaluationRun"`

	// DatasetVersion identifies the immutable evaluation dataset.
	// +kubebuilder:validation:MaxLength=128
	DatasetVersion string `json:"datasetVersion"`

	// EvaluatorVersion identifies the immutable evaluator.
	// +kubebuilder:validation:MaxLength=128
	EvaluatorVersion string `json:"evaluatorVersion"`

	// JobName identifies the controller-owned evaluator Job, when used.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	JobName string `json:"jobName,omitempty"`

	// JobUID identifies the exact evaluator Job from which evidence was read.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	JobUID string `json:"jobUID,omitempty"`

	// Verdict classifies the available evidence.
	Verdict Verdict `json:"verdict"`

	// Reason explains the verdict in a machine-readable form.
	// +kubebuilder:validation:MaxLength=128
	Reason string `json:"reason"`

	// Message summarizes the evaluation for an operator.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`

	// SampleCount is the reported number of evaluated examples. When the source
	// supplies no usable sample count, this field is omitted.
	// +optional
	// +kubebuilder:validation:Minimum=0
	SampleCount *int32 `json:"sampleCount,omitempty"`

	// Score is the reported fraction of examples that met the quality criteria.
	// +optional
	Score *resource.Quantity `json:"score,omitempty"`

	// MinimumSamples is the sample floor required by the gate.
	// +kubebuilder:validation:Minimum=1
	MinimumSamples int32 `json:"minimumSamples"`

	// MinimumScore is the configured lower bound for a passing evaluation.
	// +optional
	MinimumScore *resource.Quantity `json:"minimumScore,omitempty"`

	// Scores records the named aggregate results returned by an evaluator Job.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=8
	Scores []EvaluationScoreResult `json:"scores,omitempty"`

	// CompletedAt is when the evaluator completed the run, when known.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// CheckedAt is when the controller evaluated the result.
	CheckedAt *metav1.Time `json:"checkedAt"`
}

// RolloutOperationalEvidence summarizes operational checks at a decision.
type RolloutOperationalEvidence struct {
	// WindowStart is the start of the lookback evaluated by the checks.
	WindowStart metav1.Time `json:"windowStart"`

	// WindowEnd is the evaluation time for the operational round.
	WindowEnd metav1.Time `json:"windowEnd"`

	// Verdict is the combined result of the operational checks.
	Verdict Verdict `json:"verdict"`

	// Checks records the bounded status summary of each operational metric.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=10
	Checks []RolloutMetricSummary `json:"checks"`
}

// RolloutMetricSummary describes an individual operational check.
type RolloutMetricSummary struct {
	// Name identifies the configured metric.
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// Verdict records the outcome of the check.
	Verdict Verdict `json:"verdict"`

	// Value is the measured result, when available.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Value string `json:"value,omitempty"`
}
