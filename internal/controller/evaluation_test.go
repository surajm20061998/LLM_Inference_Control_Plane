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
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/canary"
)

const (
	evaluationTestRevision = "quality-revision"
	evaluationTestRun      = "quality-run"
)

func evaluationTestResources(t *testing.T) (*ModelDeploymentReconciler, *v1alpha1.ModelDeployment, *v1alpha1.PrePromotionEvaluationSpec) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	spec := &v1alpha1.PrePromotionEvaluationSpec{
		Dataset: v1alpha1.EvaluationDatasetRef{
			Version:   "dataset-v1",
			ConfigMap: &corev1.LocalObjectReference{Name: "qa-cases"},
		},
		MinSamples: 4,
		Scores:     []v1alpha1.EvaluationScoreThreshold{{Name: "accuracy", Min: resource.MustParse("1")}},
	}
	md := &v1alpha1.ModelDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "eval-demo", Namespace: "eval-tests", UID: "demo-uid"},
		Spec: v1alpha1.ModelDeploymentSpec{
			Rollout: v1alpha1.RolloutSpec{
				Type:   v1alpha1.RolloutCanary,
				Canary: &v1alpha1.CanarySpec{PrePromotionEvaluation: spec},
			},
		},
	}
	return &ModelDeploymentReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}, md, spec
}

func TestEvaluationJobRetryIsIdempotent(t *testing.T) {
	r, md, spec := evaluationTestResources(t)
	desired, svc := renderEvaluationChildren(md, spec, evaluationTestRevision, evaluationTestRun)
	first, err := r.ensureEvaluationJob(t.Context(), md, desired, svc)
	if err != nil {
		t.Fatal(err)
	}
	desired, svc = renderEvaluationChildren(md, spec, evaluationTestRevision, evaluationTestRun)
	second, err := r.ensureEvaluationJob(t.Context(), md, desired, svc)
	if err != nil {
		t.Fatal(err)
	}
	if first.Name != second.Name || first.ResourceVersion != second.ResourceVersion {
		t.Fatalf("retry replaced or updated the Job: first %s, second %s", first.ResourceVersion, second.ResourceVersion)
	}
}

func TestEvaluationRunChangesWithDatasetOrCandidate(t *testing.T) {
	_, _, spec := evaluationTestResources(t)
	spec.Scores = append(spec.Scores, v1alpha1.EvaluationScoreThreshold{Name: "format", Min: resource.MustParse("1")})
	identity := func(dataset types.UID, candidate string) string {
		t.Helper()
		run, err := evaluationIdentity("deployment-uid", dataset, evaluationTestRevision, candidate, spec)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	const dataset = "dataset-uid"
	const generation = "candidate-uid-1"
	first := identity(dataset, generation)
	spec.Scores[0], spec.Scores[1] = spec.Scores[1], spec.Scores[0]
	if identity(dataset, generation) != first {
		t.Fatal("reordering named score checks changed the run identity")
	}
	if identity("new-dataset-uid", generation) == first || identity(dataset, "candidate-uid-2") == first {
		t.Fatal("reused an evaluation after the dataset or candidate changed")
	}
}

func TestEvaluationJobOutcomeAndPodOwnership(t *testing.T) {
	r, md, spec := evaluationTestResources(t)
	job, _ := renderEvaluationChildren(md, spec, evaluationTestRevision, evaluationTestRun)
	job.UID = "successful-attempt"
	job.Status.Succeeded = 1
	finished := metav1.NewTime(time.Unix(100, 0))
	job.Status.Conditions = []batchv1.JobCondition{{
		Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
		Reason: batchv1.JobReasonDeadlineExceeded, LastTransitionTime: finished,
	}}
	input := v1alpha1.QualityGateResult{EvaluationRun: evaluationTestRun}
	got := r.observeEvaluationJob(t.Context(), job, spec, input)
	if got.Verdict != v1alpha1.VerdictError || got.Reason != "EvaluationJobTimedOut" || got.CompletedAt == nil {
		t.Fatalf("deadline must produce a completed error: %+v", got)
	}
	const payload = `{"version":1,"runID":"quality-run","sampleCount":4,"scores":{"accuracy":1}}`
	owner := metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{*owner}},
		Status: corev1.PodStatus{
			Phase: corev1.PodSucceeded,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: evaluationContainerName,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Message: payload,
				}},
			}},
		},
	}
	pod.OwnerReferences[0].UID = "another-attempt"
	if _, ok := evaluationTerminationMessage(job, []corev1.Pod{pod}); ok {
		t.Fatal("accepted a Pod from another Job attempt")
	}
	pod.OwnerReferences[0].UID = job.UID
	if message, ok := evaluationTerminationMessage(job, []corev1.Pod{pod}); !ok || message != payload {
		t.Fatal("did not accept the expected successful evaluator container")
	}
	if _, ok := evaluationTerminationMessage(job, []corev1.Pod{pod, pod}); ok {
		t.Fatal("accepted ambiguous successful Pods")
	}
}

func TestEvaluationRetentionWaitsForReportAndCancelsSupersededJobs(t *testing.T) {
	r, md, spec := evaluationTestResources(t)
	job, svc := renderEvaluationChildren(md, spec, evaluationTestRevision, evaluationTestRun)
	job.UID = types.UID("completed-eval")
	finished := metav1.NewTime(time.Unix(100, 0))
	job.Status.Conditions = []batchv1.JobCondition{{
		Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: finished,
	}}
	obsolete, obsoleteService := renderEvaluationChildren(md, spec, "previous-revision", "previous-run")
	for _, obj := range []client.Object{job, svc, obsolete, obsoleteService} {
		if err := r.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	plan := rollout{CanaryRevision: evaluationTestRevision, Output: canary.Output{EvaluationRun: evaluationTestRun}}
	if err := r.retireEvaluationChildren(t.Context(), md, plan); err != nil {
		t.Fatal(err)
	}
	var actual batchv1.Job
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(obsolete), &actual); !apierrors.IsNotFound(err) {
		t.Fatalf("superseded Job was not cancelled: %v", err)
	}
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(job), &actual); err != nil || actual.Spec.TTLSecondsAfterFinished != nil {
		t.Fatalf("started cleanup before the result was persisted: Job %+v error %v", actual.Spec, err)
	}
	md.Status.RolloutReports = []v1alpha1.RolloutReport{{
		CandidateRevision: evaluationTestRevision,
		Quality: v1alpha1.QualityGateResult{
			EvaluationRun: evaluationTestRun, JobUID: string(job.UID), CompletedAt: &finished,
		},
	}}
	if err := r.retireEvaluationChildren(t.Context(), md, plan); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(job), &actual); err != nil ||
		actual.Spec.TTLSecondsAfterFinished == nil || *actual.Spec.TTLSecondsAfterFinished != evaluationRetentionSeconds {
		t.Fatalf("result persisted without the expected Job TTL: %v", err)
	}
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(svc), &corev1.Service{}); !apierrors.IsNotFound(err) {
		t.Fatalf("completed evaluation endpoint still exists: %v", err)
	}
}
