package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/analysis"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/canary"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
)

func TestShadowIdentitySeparatesCandidateAndPolicyChanges(t *testing.T) {
	t.Parallel()
	md := testGatewayModelDeployment()
	candidate := gatewayHandoffDeployment(handoffCandidateRev, 1)
	candidate.UID = "candidate-one"
	spec := &v1alpha1.ShadowEvaluationSpec{ContentPattern: "^expected$"}
	run, err := shadowIdentity(md, candidate, spec)
	if err != nil {
		t.Fatal(err)
	}
	backend := shadowServices(md, handoffCandidateRev, run)[1]
	if backend.Spec.Selector[naming.LabelRevision] != handoffCandidateRev ||
		backend.Spec.Selector[naming.LabelVariant] != string(v1alpha1.VariantCanary) ||
		backend.Spec.Ports[0].TargetPort.StrVal != naming.PortNameEngine {
		t.Fatal("shadow target must select only the candidate revision's engine port")
	}
	for _, update := range []func(){
		func() { candidate.UID = "candidate-two" },
		func() { candidate.Generation++ },
		func() { candidate.Spec.Template.Labels[naming.LabelRevision] = "new-revision" },
		func() { spec.ContentPattern = "different-policy" },
	} {
		update()
		next, err := shadowIdentity(md, candidate, spec)
		if err != nil || next == run {
			t.Fatalf("evaluator policy or candidate changed without a new run: %v", err)
		}
		run = next
	}
}

func TestShadowEvidenceSelectsTheAcknowledgedCandidateRevision(t *testing.T) {
	t.Parallel()
	md := testGatewayModelDeployment()
	spec := &v1alpha1.ShadowEvaluationSpec{QualityGate: v1alpha1.QualityGateSpec{
		DatasetVersion: "sample-v1", EvaluatorVersion: "evaluator-v1", MinSamples: 3, MinScore: resource.MustParse("1"),
	}}
	const testRun = "current-shadow-run"
	r := ModelDeploymentReconciler{Provider: analysis.ProviderFunc(func(_ context.Context, query string) (analysis.Sample, error) {
		for _, label := range []string{`candidate_revision="handoff-candidate"`, `evaluation_run="current-shadow-run"`} {
			if !strings.Contains(query, label) {
				t.Errorf("query missed an evaluation identity label: %s", query)
			}
		}
		return analysis.Sample{}, nil
	})}
	now := time.Unix(2000, 0)
	result := r.readShadowEvidence(t.Context(), md, spec, canary.Input{
		Now: now, State: canary.State{Revision: handoffCandidateRev, AvailableSince: now.Add(-time.Second)},
		Route: canary.RouteObservation{ShadowRun: testRun},
	})
	if result.Verdict != v1alpha1.VerdictInconclusive || result.EvaluationRun != testRun {
		t.Fatalf("expected a hold while the current revision has no evidence, got %+v", result)
	}
}

func TestShadowRouteRejectsChangedMirrorAndPreservesBaseWeight(t *testing.T) {
	t.Parallel()
	md := testGatewayModelDeployment()
	mirror := &shadowMirror{name: "candidate-shadow", percent: 25}
	route := gatewayRoute(md, 0, mirror)
	if weight, ok := gatewayRouteWeight(md, route, mirror); !ok || weight != 0 {
		t.Fatal("expected the exact zero-weight mirror to be observable")
	}
	if _, ok := gatewayRouteWeight(md, route, &shadowMirror{name: mirror.name, percent: 100}); ok {
		t.Fatal("unexpected sampling drift was acknowledged")
	}
	if _, ok := gatewayRouteWeight(md, route, nil); ok {
		t.Fatal("a live mirror was acknowledged as a filterless route")
	}
	if rules := routingObjects(gatewayRoute(md, 50, mirror).Object, gatewayFieldSpec, "rules"); len(rules) != 1 {
		t.Fatal("mirror remained configured after moving to live candidate traffic")
	}
}

func TestShadowDrainWaitsForRouteAcknowledgementAndSurvivesRestart(t *testing.T) {
	t.Parallel()
	start := time.Unix(2000, 0)
	clock := clocktesting.NewFakeClock(start)
	reconciler := ModelDeploymentReconciler{Clock: clock}
	spec := &v1alpha1.ShadowEvaluationSpec{Timeout: &metav1.Duration{Duration: 2 * time.Second}}
	prior := &v1alpha1.CanaryGatewayStatus{Weight: 0}
	out := rollout{
		Active: true, Output: canary.Output{State: canary.State{Step: 1}},
		Gateway: &v1alpha1.CanaryGatewayStatus{Weight: 50},
	}
	status := &v1alpha1.ShadowEvaluationStatus{Run: "last-shadow", Ready: true}
	reconciler.planShadowRoute(spec, prior, status, nil, gatewayRouteObservation{Mirror: true, Acknowledged: true}, &out)
	if out.Gateway.Weight != 0 || status.DrainUntil != nil {
		t.Fatal("the candidate received live weight before withdrawing the mirror")
	}
	ack := gatewayRouteObservation{Acknowledged: true}
	reconciler.planShadowRoute(spec, prior, status, nil, ack, &out)
	if status.DrainUntil == nil || !status.DrainUntil.Time.Equal(start.Add(spec.ResolvedTimeout())) || out.ShadowCleanup {
		t.Fatal("expected a bounded drain beginning at route acknowledgement")
	}

	clock.Step(spec.ResolvedTimeout())
	restarted := ModelDeploymentReconciler{Clock: clock}
	status = status.DeepCopy()
	restarted.planShadowRoute(spec, prior, status, nil, ack, &out)
	if status.Reason != shadowReasonComplete || !out.ShadowCleanup || out.Gateway.Weight != 0 {
		t.Fatal("expected retirement before the next reconcile enables live traffic")
	}
}
