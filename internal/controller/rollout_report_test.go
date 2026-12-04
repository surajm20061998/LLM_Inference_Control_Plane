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
	"reflect"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/canary"
)

const (
	reportCandidate = "candidate-hash"
	reportStable    = "stable-hash"
)

func TestRolloutReportKeepsQualityAndOperationalEvidenceSeparate(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.December, 4, 12, 0, 0, 0, time.UTC)
	state := canary.State{Revision: reportCandidate, StableRevision: reportStable, LastAnalysis: now}
	round := canary.Aggregate([]inferencev1alpha1.MetricCheck{
		{Name: "http-success", Value: "1", Verdict: inferencev1alpha1.VerdictPass},
	})
	quality := inferencev1alpha1.QualityGateResult{
		EvaluationRun: "run-1", DatasetVersion: "dataset-v1", EvaluatorVersion: "eval-v1",
		Verdict: inferencev1alpha1.VerdictFail, Reason: "ScoreBelowMinimum",
		Score: ptr.To(resource.MustParse("0")), MinimumScore: ptr.To(resource.MustParse("1")),
		SampleCount: ptr.To(int32(5)), MinimumSamples: 5,
		CheckedAt: ptr.To(metav1.NewTime(now)), CompletedAt: ptr.To(metav1.NewTime(now.Add(-5 * time.Second))),
	}
	report := qualityRolloutReport(
		canary.Output{State: state, Action: canary.ActionRollback, Reason: "QualityChecksFailed"}, &round,
		inferencev1alpha1.ModelDeploymentStatus{}, &quality, time.Minute,
	)
	if report.CandidateRevision != reportCandidate || report.StableRevision != reportStable ||
		report.Decision != inferencev1alpha1.RolloutReportRejected || report.Outcome != "" {
		t.Fatalf("unexpected revision decision: %#v", report)
	}
	if report.Quality.Verdict != inferencev1alpha1.VerdictFail || ptr.Deref(report.Quality.SampleCount, 0) != 5 {
		t.Fatalf("wrong quality evidence: %#v", report.Quality)
	}
	op := report.Operational
	if op == nil || op.Verdict != inferencev1alpha1.VerdictPass || len(op.Checks) != 1 ||
		op.Checks[0].Value != "1" || !op.WindowEnd.Time.Equal(now) || !op.WindowStart.Time.Equal(now.Add(-time.Minute)) {
		t.Fatalf("wrong operational evidence: %#v", op)
	}
}

func TestRolloutReportPreservesTheOriginalLookbackThroughApproval(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.December, 4, 12, 0, 0, 0, time.UTC)
	state := canary.State{
		Revision: reportCandidate, StableRevision: reportStable, LastAnalysis: now,
		ReadinessTarget: inferencev1alpha1.CanaryReadinessTarget{DeploymentUID: "original", Generation: 1},
	}
	round := canary.Aggregate([]inferencev1alpha1.MetricCheck{
		{Name: "error-rate", Verdict: inferencev1alpha1.VerdictPass},
	})
	quality := &inferencev1alpha1.QualityGateResult{Verdict: inferencev1alpha1.VerdictPass}
	previous := inferencev1alpha1.ModelDeploymentStatus{
		Canary: &inferencev1alpha1.CanaryStatus{Revision: state.Revision, ReadinessTarget: state.ReadinessTarget},
	}
	out := canary.Output{State: state, Action: canary.ActionPause}
	report := qualityRolloutReport(out, &round, previous, quality, time.Minute)
	if report.Decision != inferencev1alpha1.RolloutReportAwaitingApproval {
		t.Fatalf("unexpected report before approval: %#v", report)
	}
	previous.RolloutReports = upsertRolloutReport(nil, report)
	out.Action = canary.ActionPromote
	after := qualityRolloutReport(out, nil, previous, quality, 2*time.Minute)
	if after.Decision != inferencev1alpha1.RolloutReportPromotionAllowed ||
		!reflect.DeepEqual(after.Operational, report.Operational) {
		t.Fatalf("approval changed the operational evidence window: %#v", after)
	}
	out.State.ReadinessTarget.DeploymentUID = "replacement-candidate-uid"
	unready := qualityRolloutReport(out, nil, previous, quality, time.Minute)
	if unready.Operational != nil {
		t.Fatalf("carried operational evidence into another workload incarnation: %#v", unready.Operational)
	}
}

func TestRolloutReportsBoundAndDeduplicateRevisionHistory(t *testing.T) {
	t.Parallel()
	var reports []inferencev1alpha1.RolloutReport
	for i := range rolloutReportLimit + 1 {
		item := &inferencev1alpha1.RolloutReport{CandidateRevision: fmt.Sprintf("rev-%02d", i)}
		reports = upsertRolloutReport(reports, item)
	}
	if len(reports) != rolloutReportLimit || reports[0].CandidateRevision != "rev-10" ||
		reports[rolloutReportLimit-1].CandidateRevision != "rev-01" {
		t.Fatalf("history retained the wrong revisions: %#v", reports)
	}
	rep := inferencev1alpha1.RolloutReport{CandidateRevision: "rev-01", Decision: inferencev1alpha1.RolloutReportHeld}
	updated := upsertRolloutReport(reports, &rep)
	if len(updated) != len(reports) || updated[0].CandidateRevision != rep.CandidateRevision ||
		updated[0].Decision != rep.Decision || reports[0].CandidateRevision != "rev-10" {
		t.Fatalf("revision upsert mutated or duplicated history: %#v", updated)
	}
	if again := upsertRolloutReport(updated, &rep); !reflect.DeepEqual(updated, again) {
		t.Fatalf("same decision rewrote the report contents: %#v", again)
	}
	if after := upsertRolloutReport(updated, nil); !reflect.DeepEqual(updated, after) {
		t.Fatalf("report cleared after the candidate settled: %#v", after)
	}
}

func TestRolloutReportMarksOnlyCompletedHandoff(t *testing.T) {
	t.Parallel()
	for _, entry := range []struct {
		name    string
		serving string
		failed  string
		want    inferencev1alpha1.RolloutReportOutcome
	}{
		{name: "actual promotion", serving: reportCandidate, want: inferencev1alpha1.RolloutReportPromoted},
		{name: "recovery during allowed promotion", serving: reportStable, failed: reportCandidate,
			want: inferencev1alpha1.RolloutReportRolledBack},
	} {
		t.Run(entry.name, func(t *testing.T) {
			t.Parallel()
			previous := []inferencev1alpha1.RolloutReport{
				{CandidateRevision: reportCandidate, StableRevision: reportStable,
					Decision: inferencev1alpha1.RolloutReportPromotionAllowed},
			}
			status := inferencev1alpha1.ModelDeploymentStatus{
				RolloutReports: previous, LastGoodRevision: entry.serving, StableRevision: entry.serving,
				Canary: &inferencev1alpha1.CanaryStatus{FailedRevision: entry.failed},
				Phase:  inferencev1alpha1.PhasePromoting,
			}
			settleRolloutReports(&status)
			if status.RolloutReports[0].Outcome != "" {
				t.Fatal("reported an incomplete handoff as settled")
			}
			status.Phase = inferencev1alpha1.PhaseAvailable
			settleRolloutReports(&status)
			if status.RolloutReports[0].Outcome != entry.want || previous[0].Outcome != "" ||
				status.RolloutReports[0].Decision != previous[0].Decision {
				t.Fatalf("handoff settlement did not preserve the reported decision: %#v", status.RolloutReports[0])
			}
		})
	}
}
