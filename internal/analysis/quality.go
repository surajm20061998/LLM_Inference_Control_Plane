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

package analysis

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
)

const (
	evaluationSamples      = "llmcp_evaluation_samples"
	evaluationScore        = "llmcp_evaluation_score"
	evaluationCompleted    = "llmcp_evaluation_completed_timestamp_seconds"
	invalidQualityEvidence = "InvalidEvidence"
)

var evaluationVersion = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

// ValidateQualityGate also checks quantities and durations that are strings in
// the CRD, before any rollout resources can be changed.
func ValidateQualityGate(spec *v1alpha1.QualityGateSpec) error {
	switch {
	case spec == nil:
		return nil
	case !evaluationVersion.MatchString(spec.DatasetVersion) || !evaluationVersion.MatchString(spec.EvaluatorVersion):
		return fmt.Errorf("qualityGate requires valid datasetVersion and evaluatorVersion identifiers")
	case spec.MinSamples < 1 || spec.MinSamples > 100000:
		return fmt.Errorf("qualityGate minSamples must be between 1 and 100000")
	case spec.MinScore.Sign() <= 0 || spec.MinScore.CmpInt64(1) > 0:
		return fmt.Errorf("qualityGate minScore must be greater than zero and at most one")
	case spec.ResolvedMaxAge() < time.Second || spec.ResolvedMaxAge() > time.Hour:
		return fmt.Errorf("qualityGate maxAge must be between 1s and 1h")
	default:
		return nil
	}
}

// EvaluateQuality reads one attributable result from a completed evaluation.
// All queries refer to the same evaluation instant, and the final query
// requires the three gauges to have the same scrape timestamp and labels.
func EvaluateQuality(
	ctx context.Context, provider Provider, spec *v1alpha1.QualityGateSpec,
	identity QueryContext, now, startedAt time.Time,
) v1alpha1.QualityGateResult {
	result := v1alpha1.QualityGateResult{
		EvaluationRun: identity.EvaluationRun, DatasetVersion: spec.DatasetVersion, EvaluatorVersion: spec.EvaluatorVersion,
		MinimumSamples: spec.MinSamples, MinimumScore: ptr.To(spec.MinScore.DeepCopy()), CheckedAt: ptr.To(metav1.NewTime(now)),
	}
	switch {
	case provider == nil:
		return qualityVerdict(result, v1alpha1.VerdictError, "ProviderUnavailable", "Configure a Prometheus provider for quality evaluation")
	case identity.Namespace == "" || identity.ModelDeployment == "" || identity.CandidateRevision == "" ||
		identity.EvaluationRun == "" || startedAt.IsZero():
		return qualityVerdict(result, v1alpha1.VerdictInconclusive, "CandidateNotReady", "Waiting for a ready candidate evaluation run")
	}

	instant := float64(now.UnixMilli()) / 1000
	at := strconv.FormatFloat(instant, 'f', 3, 64)
	selector := fmt.Sprintf(
		`{namespace=%q,model_deployment=%q,candidate_revision=%q,evaluation_run=%q,dataset_version=%q,evaluator_version=%q} @ %s`,
		identity.Namespace, identity.ModelDeployment, identity.CandidateRevision, identity.EvaluationRun,
		spec.DatasetVersion, spec.EvaluatorVersion, at,
	)
	completed := evaluationCompleted + selector
	samples := evaluationSamples + selector
	score := evaluationScore + selector
	sameScrape := fmt.Sprintf("(timestamp(%s) == timestamp(%s)) and (timestamp(%s) == timestamp(%s))",
		score, completed, score, samples)

	queries := [4]string{completed, samples, score, sameScrape}
	var values [4]float64
	for i, query := range queries {
		obs, err := provider.Query(ctx, query)
		switch {
		case err != nil:
			return qualityVerdict(result, v1alpha1.VerdictError, "ProviderError", "Could not query external quality evidence")
		case obs.Count == 0:
			return qualityVerdict(result, v1alpha1.VerdictInconclusive, "EvidenceMissing",
				"Waiting for one complete evaluation for the current candidate, dataset and evaluator")
		case obs.Count != 1 || math.IsNaN(obs.Value) || math.IsInf(obs.Value, 0):
			return qualityVerdict(result, v1alpha1.VerdictError, invalidQualityEvidence,
				"Each quality gauge must return exactly one finite sample")
		}
		values[i] = obs.Value
	}
	return judgeQuality(spec, result, values, now, startedAt)
}

func judgeQuality(
	spec *v1alpha1.QualityGateSpec, result v1alpha1.QualityGateResult,
	values [4]float64, now, startedAt time.Time,
) v1alpha1.QualityGateResult {
	completed, samples, score, scraped := values[0], values[1], values[2], values[3]
	if completed <= 0 || scraped < completed || scraped > float64(now.UnixMilli())/1000 ||
		samples < 0 || samples > math.MaxInt32 || math.Trunc(samples) != samples || score < 0 || score > 1 {
		return qualityVerdict(result, v1alpha1.VerdictError, invalidQualityEvidence,
			"Quality evidence has an invalid timestamp, sample count or score")
	}
	result.CompletedAt = ptr.To(metav1.NewTime(time.UnixMilli(int64(completed * 1000))))
	result.SampleCount = ptr.To(int32(samples))
	quantity, err := resource.ParseQuantity(strconv.FormatFloat(score, 'g', -1, 64))
	if err != nil {
		return qualityVerdict(result, v1alpha1.VerdictError, invalidQualityEvidence, "Quality score cannot be represented")
	}
	result.Score = &quantity
	if completed < float64(startedAt.Unix()) || completed < float64(now.Add(-spec.ResolvedMaxAge()).UnixMilli())/1000 {
		return qualityVerdict(result, v1alpha1.VerdictInconclusive, "EvidenceStale",
			"Evaluation completion is outside the candidate's accepted freshness window")
	}
	if *result.SampleCount < spec.MinSamples {
		return qualityVerdict(result, v1alpha1.VerdictInconclusive, "InsufficientSamples",
			fmt.Sprintf("Quality evaluation scored %d examples, fewer than the required %d", *result.SampleCount, spec.MinSamples))
	}
	if score < spec.MinScore.AsApproximateFloat64() {
		return qualityVerdict(result, v1alpha1.VerdictFail, "BelowMinimumScore",
			fmt.Sprintf("Quality score %g is below %s with %d scored examples", score, spec.MinScore.String(), *result.SampleCount))
	}
	return qualityVerdict(result, v1alpha1.VerdictPass, "MinimumScoreMet", "The candidate met the required quality score")
}

func qualityVerdict(
	result v1alpha1.QualityGateResult, verdict v1alpha1.Verdict, reason, message string,
) v1alpha1.QualityGateResult {
	result.Verdict, result.Reason, result.Message = verdict, reason, message
	return result
}
