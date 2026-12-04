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
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inferencev1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/canary"
)

// rolloutReportLimit matches the status schema's maxItems.
const rolloutReportLimit = 10

func qualityRolloutReport(
	out canary.Output, round *canary.Round, previous inferencev1alpha1.ModelDeploymentStatus,
	quality *inferencev1alpha1.QualityGateResult, window time.Duration,
) *inferencev1alpha1.RolloutReport {
	if quality == nil || out.State.Revision == "" {
		return nil
	}
	decision := inferencev1alpha1.RolloutReportHeld
	switch out.Action {
	case canary.ActionPause:
		decision = inferencev1alpha1.RolloutReportAwaitingApproval
	case canary.ActionPromote:
		decision = inferencev1alpha1.RolloutReportPromotionAllowed
	case canary.ActionRollback:
		decision = inferencev1alpha1.RolloutReportRejected
	}
	return &inferencev1alpha1.RolloutReport{
		CandidateRevision: out.State.Revision,
		StableRevision:    out.State.StableRevision,
		Decision:          decision,
		Reason:            out.Reason,
		Quality:           *quality,
		Operational:       operationalRolloutEvidence(out.State, round, previous, window),
	}
}

func operationalRolloutEvidence(
	state canary.State, round *canary.Round, previous inferencev1alpha1.ModelDeploymentStatus, window time.Duration,
) *inferencev1alpha1.RolloutOperationalEvidence {
	if state.LastAnalysis.IsZero() {
		return nil
	}
	if round != nil && len(round.Checks) > 0 && window > 0 {
		result := &inferencev1alpha1.RolloutOperationalEvidence{
			WindowStart: metav1.NewTime(state.LastAnalysis.Add(-window)),
			WindowEnd:   metav1.NewTime(state.LastAnalysis),
			Verdict:     round.Verdict,
			Checks:      make([]inferencev1alpha1.RolloutMetricSummary, 0, len(round.Checks)),
		}
		for _, check := range round.Checks {
			result.Checks = append(result.Checks, inferencev1alpha1.RolloutMetricSummary{
				Name: check.Name, Verdict: check.Verdict, Value: check.Value,
			})
		}
		return result
	}

	// An approval or a retry may run without a new operational sample. Keep
	// the original evidence window, even if the spec's lookback has changed.
	priorCanary := previous.Canary
	if priorCanary == nil || priorCanary.Revision != state.Revision || priorCanary.ReadinessTarget != state.ReadinessTarget {
		return nil
	}
	for _, report := range previous.RolloutReports {
		if report.CandidateRevision == state.Revision && report.Operational != nil &&
			report.Operational.WindowEnd.Time.Equal(state.LastAnalysis) {
			return report.Operational
		}
	}
	return nil
}

// upsertRolloutReport preserves reports across reconciles without a new
// decision, replaces the report for a reevaluated revision, and bounds history
// by keeping the most recent reported revisions first.
func upsertRolloutReport(
	previous []inferencev1alpha1.RolloutReport, report *inferencev1alpha1.RolloutReport,
) []inferencev1alpha1.RolloutReport {
	if report == nil || report.CandidateRevision == "" {
		return previous
	}
	reports := make([]inferencev1alpha1.RolloutReport, 1, min(rolloutReportLimit, len(previous)+1))
	reports[0] = *report
	for _, item := range previous {
		if item.CandidateRevision == report.CandidateRevision {
			continue
		}
		reports = append(reports, item)
		if len(reports) == rolloutReportLimit {
			break
		}
	}
	return reports
}

// settleRolloutReports records completed handoffs from serving status. The
// decision and evidence stay intact even when a later rollback follows an
// allowed promotion.
func settleRolloutReports(status *inferencev1alpha1.ModelDeploymentStatus) {
	if status.Phase != inferencev1alpha1.PhaseAvailable || status.LastGoodRevision == "" ||
		status.StableRevision != status.LastGoodRevision {
		return
	}
	failed := ""
	if status.Canary != nil {
		failed = status.Canary.FailedRevision
	}
	copied := false
	for i, report := range status.RolloutReports {
		if report.Outcome != "" {
			continue
		}
		outcome := reportOutcome(report, status.LastGoodRevision, failed)
		if outcome == "" {
			continue
		}
		if !copied {
			status.RolloutReports = slices.Clone(status.RolloutReports)
			copied = true
		}
		status.RolloutReports[i].Outcome = outcome
	}
}

func reportOutcome(
	report inferencev1alpha1.RolloutReport, serving, failed string,
) inferencev1alpha1.RolloutReportOutcome {
	switch {
	case report.CandidateRevision == serving && report.Decision == inferencev1alpha1.RolloutReportPromotionAllowed:
		return inferencev1alpha1.RolloutReportPromoted
	case report.CandidateRevision == failed && report.StableRevision == serving:
		return inferencev1alpha1.RolloutReportRolledBack
	default:
		return ""
	}
}
