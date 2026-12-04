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
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
)

func evaluationSpecForTest() *v1alpha1.PrePromotionEvaluationSpec {
	return &v1alpha1.PrePromotionEvaluationSpec{
		Image: "registry.example/evaluator@sha256:" + strings.Repeat("a", 64),
		Dataset: v1alpha1.EvaluationDatasetRef{
			Version:   "tickets-v1",
			ConfigMap: &corev1.LocalObjectReference{Name: "ticket-dataset"},
		},
		MinSamples: 4,
		Scores: []v1alpha1.EvaluationScoreThreshold{
			{Name: "accuracy", Min: resource.MustParse("1")},
			{Name: "schema", Min: resource.MustParse("950m")},
		},
	}
}

func TestValidatePrePromotionEvaluation(t *testing.T) {
	t.Parallel()

	if err := ValidatePrePromotionEvaluation(evaluationSpecForTest()); err != nil {
		t.Fatalf("valid evaluation: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*v1alpha1.PrePromotionEvaluationSpec)
	}{
		{"mutable image", func(s *v1alpha1.PrePromotionEvaluationSpec) { s.Image = "registry.example/evaluator:latest" }},
		{"missing dataset", func(s *v1alpha1.PrePromotionEvaluationSpec) { s.Dataset.ConfigMap = nil }},
		{"unversioned dataset", func(s *v1alpha1.PrePromotionEvaluationSpec) { s.Dataset.Version = "" }},
		{"both datasets", func(s *v1alpha1.PrePromotionEvaluationSpec) {
			s.Dataset.PersistentVolumeClaim = &corev1.LocalObjectReference{Name: "ticket-dataset"}
		}},
		{"invalid object", func(s *v1alpha1.PrePromotionEvaluationSpec) { s.Dataset.ConfigMap.Name = "other/namespace" }},
		{"zero minimum samples", func(s *v1alpha1.PrePromotionEvaluationSpec) { s.MinSamples = 0 }},
		{"zero score", func(s *v1alpha1.PrePromotionEvaluationSpec) { s.Scores[0].Min = resource.MustParse("0") }},
		{"score over one", func(s *v1alpha1.PrePromotionEvaluationSpec) { s.Scores[0].Min = resource.MustParse("1001m") }},
		{"duplicate scores", func(s *v1alpha1.PrePromotionEvaluationSpec) {
			s.Scores = append(s.Scores, s.Scores[0])
		}},
		{"no scores", func(s *v1alpha1.PrePromotionEvaluationSpec) { s.Scores = nil }},
		{"fractional deadline", func(s *v1alpha1.PrePromotionEvaluationSpec) {
			s.Timeout = ptr.To(metav1.Duration{Duration: 1500 * time.Millisecond})
		}},
		{"oversized deadline", func(s *v1alpha1.PrePromotionEvaluationSpec) {
			s.Timeout = ptr.To(metav1.Duration{Duration: time.Hour})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := evaluationSpecForTest()
			tc.mutate(spec)
			if err := ValidatePrePromotionEvaluation(spec); err == nil {
				t.Fatal("accepted invalid evaluation config")
			}
		})
	}
}

const passingJobResult = `{"version":1,"runID":"current-run","sampleCount":4,"scores":{"accuracy":1,"schema":0.95}}`

func TestEvaluateJobResultRejectsAmbiguousOrMalformedEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		message string
	}{
		{"no message", ""},
		{"truncated JSON", passingJobResult[:len(passingJobResult)-1]},
		{"oversized message", passingJobResult + strings.Repeat(" ", evaluationResultLimit-len(passingJobResult))},
		{"trailing object", passingJobResult + "{}"},
		{"unknown field", strings.Replace(passingJobResult, "sampleCount", "other", 1)},
		{"duplicate field", strings.Replace(passingJobResult, `"version":1`, `"version":1,"version":1`, 1)},
		{"wrong schema version", strings.Replace(passingJobResult, `"version":1`, `"version":2`, 1)},
		{"null sample count", strings.Replace(passingJobResult, `"sampleCount":4`, `"sampleCount":null`, 1)},
		{"fractional sample count", strings.Replace(passingJobResult, `"sampleCount":4`, `"sampleCount":0.5`, 1)},
		{"negative sample count", strings.Replace(passingJobResult, `"sampleCount":4`, `"sampleCount":-1`, 1)},
		{"duplicate score", strings.Replace(passingJobResult, `"accuracy":1`, `"accuracy":1,"accuracy":1`, 1)},
		{"missing and unexpected score", strings.Replace(passingJobResult, `"accuracy"`, `"other"`, 1)},
		{"null score", strings.Replace(passingJobResult, `"accuracy":1`, `"accuracy":null`, 1)},
		{"string score", strings.Replace(passingJobResult, `"accuracy":1`, `"accuracy":"1"`, 1)},
		{"over one", strings.Replace(passingJobResult, `"accuracy":1`, `"accuracy":1.000000000000001`, 1)},
		{"negative", strings.Replace(passingJobResult, `"accuracy":1`, `"accuracy":-0.0001`, 1)},
		{"huge exponent", strings.Replace(passingJobResult, `"accuracy":1`, `"accuracy":1e-1000000`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			identity := v1alpha1.QualityGateResult{EvaluationRun: "current-run"}
			result := EvaluateJobResult(evaluationSpecForTest(), identity, tc.message)
			if result.Verdict != v1alpha1.VerdictError || result.Reason != invalidJobResult ||
				result.SampleCount != nil || len(result.Scores) != 0 {
				t.Fatalf("accepted ambiguous evidence: %+v", result)
			}
		})
	}
}

func TestEvaluateJobResultUsesExactScoresAndRunIdentity(t *testing.T) {
	t.Parallel()
	spec := evaluationSpecForTest()
	now := metav1.NewTime(time.Unix(1_700_000_000, 0))
	identity := v1alpha1.QualityGateResult{
		EvaluationRun: "current-run", JobName: "evaluator-job", JobUID: "evaluator-uid",
		EvaluatorVersion: "sha256:" + strings.Repeat("a", 64), CompletedAt: &now, CheckedAt: &now,
	}
	for _, tc := range []struct {
		name    string
		message string
		verdict v1alpha1.Verdict
		reason  string
	}{
		{"inclusive bounds", passingJobResult, v1alpha1.VerdictPass, "MinimumScoresMet"},
		{
			"bounded message", passingJobResult + strings.Repeat(" ", evaluationResultLimit-len(passingJobResult)-1),
			v1alpha1.VerdictPass, "MinimumScoresMet",
		},
		{
			"precise failure",
			strings.Replace(passingJobResult, `"accuracy":1`, `"accuracy":0.999999999999999999`, 1),
			v1alpha1.VerdictFail, belowMinimumScore,
		},
		{
			"low samples", strings.Replace(passingJobResult, `"sampleCount":4`, `"sampleCount":0`, 1),
			v1alpha1.VerdictInconclusive, insufficientSamples,
		},
		{
			"wrong run", strings.Replace(passingJobResult, identity.EvaluationRun, "old-run", 1),
			v1alpha1.VerdictError, "EvaluationIdentityMismatch",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := EvaluateJobResult(spec, identity, tc.message)
			if result.Verdict != tc.verdict || result.Reason != tc.reason {
				t.Fatalf("evaluation = %+v, want %s (%s)", result, tc.verdict, tc.reason)
			}
			if result.JobName != identity.JobName || result.JobUID != identity.JobUID ||
				result.CompletedAt != identity.CompletedAt || result.DatasetVersion != spec.Dataset.Version {
				t.Fatalf("evaluation lost its provenance: %+v", result)
			}
			if tc.verdict != v1alpha1.VerdictError && (result.SampleCount == nil || len(result.Scores) != 2) {
				t.Fatalf("evaluation lost its sample count or score evidence: %+v", result)
			}
		})
	}
}
