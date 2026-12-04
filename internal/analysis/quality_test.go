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
	"math"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
)

func TestQualityEvidence(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	start := now.Add(-10 * time.Minute)
	spec := &v1alpha1.QualityGateSpec{
		DatasetVersion: "cases-v1", EvaluatorVersion: "exact-v2", MinSamples: 4, MinScore: resource.MustParse("750m"),
	}
	identity := QueryContext{
		Namespace: "models", ModelDeployment: "classifier", CandidateRevision: "rev-two", EvaluationRun: "test-uid-1",
	}
	for _, tt := range []struct {
		name    string
		change  func(*[4]Sample)
		verdict v1alpha1.Verdict
		reason  string
	}{
		{name: "passing at the threshold", verdict: v1alpha1.VerdictPass, reason: "MinimumScoreMet"},
		{name: "incorrect output", change: func(v *[4]Sample) { v[2].Value = 0 }, verdict: v1alpha1.VerdictFail, reason: "BelowMinimumScore"},
		{
			name: "wrong revision or run has no matching samples", change: func(v *[4]Sample) { v[0].Count = 0 },
			verdict: v1alpha1.VerdictInconclusive, reason: "EvidenceMissing",
		},
		{
			name: "gauges from separate scrapes", change: func(v *[4]Sample) { v[3].Count = 0 },
			verdict: v1alpha1.VerdictInconclusive, reason: "EvidenceMissing",
		},
		{
			name: "zero samples", change: func(v *[4]Sample) { v[1].Value = 0 },
			verdict: v1alpha1.VerdictInconclusive, reason: "InsufficientSamples",
		},
		{
			name: "stale completion despite recent scrape", change: func(v *[4]Sample) { v[0].Value = float64(now.Add(-6 * time.Minute).Unix()) },
			verdict: v1alpha1.VerdictInconclusive, reason: "EvidenceStale",
		},
		{
			name: "duplicate exporters", change: func(v *[4]Sample) { v[2].Count = 2 },
			verdict: v1alpha1.VerdictError, reason: invalidQualityEvidence,
		},
		{
			name: "non-finite score", change: func(v *[4]Sample) { v[2].Value = math.NaN() },
			verdict: v1alpha1.VerdictError, reason: invalidQualityEvidence,
		},
		{
			name: "fractional sample count", change: func(v *[4]Sample) { v[1].Value = 4.5 },
			verdict: v1alpha1.VerdictError, reason: invalidQualityEvidence,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			values := [4]Sample{{Value: float64(now.Unix() - 10), Count: 1}, {Value: 4, Count: 1},
				{Value: 0.75, Count: 1}, {Value: float64(now.Unix() - 5), Count: 1}}
			if tt.change != nil {
				tt.change(&values)
			}
			const selector = `{namespace="models",model_deployment="classifier",candidate_revision="rev-two",` +
				`evaluation_run="test-uid-1",dataset_version="cases-v1",evaluator_version="exact-v2"} @ 1700000000.000`
			index := 0
			provider := ProviderFunc(func(_ context.Context, query string) (Sample, error) {
				if !strings.Contains(query, selector) {
					t.Fatalf("query lost its evaluation identity or instant: %s", query)
				}
				sample := values[index]
				index++
				return sample, nil
			})
			result := EvaluateQuality(t.Context(), provider, spec, identity, now, start)
			if result.Verdict != tt.verdict || result.Reason != tt.reason || result.EvaluationRun != identity.EvaluationRun {
				t.Fatalf("evaluation = %+v, want %s (%s)", result, tt.verdict, tt.reason)
			}
		})
	}
}

func TestQualityGateValidation(t *testing.T) {
	valid := v1alpha1.QualityGateSpec{
		DatasetVersion: "dataset.v1", EvaluatorVersion: "evaluator:v1", MinSamples: 4, MinScore: resource.MustParse("1"),
	}
	if err := ValidateQualityGate(&valid); err != nil {
		t.Fatal(err)
	}
	for _, mutated := range []func(*v1alpha1.QualityGateSpec){
		func(q *v1alpha1.QualityGateSpec) { q.DatasetVersion = "" },
		func(q *v1alpha1.QualityGateSpec) { q.MinSamples = 0 },
		func(q *v1alpha1.QualityGateSpec) { q.MinScore = resource.MustParse("1001m") },
		func(q *v1alpha1.QualityGateSpec) { q.MaxAge = ptr.To(metav1.Duration{}) },
	} {
		spec := valid
		mutated(&spec)
		if err := ValidateQualityGate(&spec); err == nil {
			t.Fatalf("accepted invalid quality gate: %+v", spec)
		}
	}
}

func TestQualityQueryContext(t *testing.T) {
	metric := v1alpha1.AnalysisMetric{Query: `score{candidate_revision="{{.CandidateRevision}}",evaluation_run="{{ .EvaluationRun }}"}`}
	queryContext := QueryContext{CandidateRevision: `one"two`, EvaluationRun: "deploy-1"}
	got, err := Query(metric, queryContext)
	if err != nil || got != `score{candidate_revision="one\"two",evaluation_run="deploy-1"}` {
		t.Fatalf("query = %q, err = %v", got, err)
	}
}
