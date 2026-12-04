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
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/analysis"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps;persistentvolumeclaims,verbs=get

const evaluationRetentionSeconds int32 = 3600

func (r *ModelDeploymentReconciler) evaluateCandidateJob(
	ctx context.Context, md *v1alpha1.ModelDeployment, spec *v1alpha1.PrePromotionEvaluationSpec,
	revision, candidate string,
) v1alpha1.QualityGateResult {
	_, evaluatorVersion, _ := strings.Cut(spec.Image, "@")
	result := v1alpha1.QualityGateResult{
		DatasetVersion: spec.Dataset.Version, EvaluatorVersion: evaluatorVersion, MinimumSamples: spec.MinSamples,
		CheckedAt: ptr.To(metav1.NewTime(r.now())),
	}
	if candidate == "" {
		return evaluationResult(result, v1alpha1.VerdictInconclusive, "CandidateNotReady", "Waiting for the candidate Deployment")
	}
	datasetUID, err := r.evaluationDatasetUID(ctx, md.Namespace, spec.Dataset)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("Could not resolve evaluation dataset", "error", err.Error())
		return evaluationResult(result, v1alpha1.VerdictError, "EvaluationDatasetUnavailable", err.Error())
	}
	result.EvaluationRun, err = evaluationIdentity(md.UID, datasetUID, revision, candidate, spec)
	if err != nil {
		return evaluationResult(result, v1alpha1.VerdictError, "EvaluationIdentityError", "Could not identify the evaluation run")
	}
	if saved := persistedEvaluation(md, revision, result.EvaluationRun); saved != nil {
		copy := *saved
		copy.CheckedAt = result.CheckedAt
		return copy
	}

	desired, service := renderEvaluationChildren(md, spec, revision, result.EvaluationRun)
	result.JobName = desired.Name
	job, err := r.ensureEvaluationJob(ctx, md, desired, service)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("Could not reconcile evaluator Job", "job", desired.Name, "error", err.Error())
		return evaluationResult(result, v1alpha1.VerdictError, "EvaluationJobUnavailable", "Could not reconcile the candidate evaluator Job or Service")
	}
	result.JobUID = string(job.UID)
	return r.observeEvaluationJob(ctx, job, spec, result)
}

func evaluationIdentity(
	modelUID, datasetUID types.UID, revision, candidate string, spec *v1alpha1.PrePromotionEvaluationSpec,
) (string, error) {
	canonical := *spec
	canonical.Scores = slices.Clone(spec.Scores)
	slices.SortFunc(canonical.Scores, func(a, b v1alpha1.EvaluationScoreThreshold) int {
		return strings.Compare(a.Name, b.Name)
	})
	payload, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	identity := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s", modelUID, datasetUID, revision, candidate, payload)
	digest := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("%x", digest[:20]), nil
}

func (r *ModelDeploymentReconciler) evaluationDatasetUID(
	ctx context.Context, namespace string, dataset v1alpha1.EvaluationDatasetRef,
) (types.UID, error) {
	if dataset.ConfigMap != nil {
		key := client.ObjectKey{Namespace: namespace, Name: dataset.ConfigMap.Name}
		var config corev1.ConfigMap
		if err := r.reader().Get(ctx, key, &config); err != nil {
			return "", fmt.Errorf("could not read the evaluation ConfigMap %q", key.Name)
		}
		if !ptr.Deref(config.Immutable, false) || !config.DeletionTimestamp.IsZero() {
			return "", fmt.Errorf("evaluation ConfigMap %q must be immutable and available", key.Name)
		}
		return config.UID, nil
	}

	key := client.ObjectKey{Namespace: namespace, Name: dataset.PersistentVolumeClaim.Name}
	var claim corev1.PersistentVolumeClaim
	if err := r.reader().Get(ctx, key, &claim); err != nil {
		return "", fmt.Errorf("could not read the evaluation PVC %q", key.Name)
	}
	if claim.Status.Phase != corev1.ClaimBound || !claim.DeletionTimestamp.IsZero() ||
		ptr.Deref(claim.Spec.VolumeMode, corev1.PersistentVolumeFilesystem) != corev1.PersistentVolumeFilesystem {
		return "", fmt.Errorf("evaluation PVC %q must be a bound filesystem claim", key.Name)
	}
	return claim.UID, nil
}

func persistedEvaluation(md *v1alpha1.ModelDeployment, revision, run string) *v1alpha1.QualityGateResult {
	for i := range md.Status.RolloutReports {
		report := &md.Status.RolloutReports[i]
		if report.CandidateRevision == revision && report.Quality.EvaluationRun == run &&
			report.Quality.CompletedAt != nil && report.Quality.JobUID != "" {
			return &report.Quality
		}
	}
	return nil
}

func (r *ModelDeploymentReconciler) ensureEvaluationJob(
	ctx context.Context, md *v1alpha1.ModelDeployment, desired *batchv1.Job, service *corev1.Service,
) (*batchv1.Job, error) {
	var live batchv1.Job
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(desired), &live)
	if apierrors.IsNotFound(err) {
		if err := r.ensureEvaluationService(ctx, md, service); err != nil {
			return nil, err
		}
		if err := r.Create(ctx, desired); err != nil {
			return nil, err
		}
		return desired, nil
	}
	if err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(&live, md) || !live.DeletionTimestamp.IsZero() ||
		live.Labels[evaluationRunLabel] != desired.Labels[evaluationRunLabel] ||
		!apiequality.Semantic.DeepDerivative(desired.Spec, live.Spec) {
		return nil, fmt.Errorf("existing Job does not match the expected evaluation attempt")
	}
	if evaluationTerminal(&live) == nil {
		if err := r.ensureEvaluationService(ctx, md, service); err != nil {
			return nil, err
		}
	}
	return &live, nil
}

func (r *ModelDeploymentReconciler) ensureEvaluationService(
	ctx context.Context, md *v1alpha1.ModelDeployment, desired *corev1.Service,
) error {
	var service corev1.Service
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(desired), &service)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(&service, md) || !service.DeletionTimestamp.IsZero() ||
		service.Labels[evaluationRunLabel] != desired.Labels[evaluationRunLabel] {
		return fmt.Errorf("existing Service does not belong to this evaluation run")
	}
	if service.Spec.Type == desired.Spec.Type && maps.Equal(service.Spec.Selector, desired.Spec.Selector) &&
		apiequality.Semantic.DeepEqual(service.Spec.Ports, desired.Spec.Ports) {
		return nil
	}
	patch := client.MergeFromWithOptions(service.DeepCopy(), client.MergeFromWithOptimisticLock{})
	service.Spec.Selector, service.Spec.Ports, service.Spec.Type = desired.Spec.Selector, desired.Spec.Ports, desired.Spec.Type
	return r.Patch(ctx, &service, patch)
}

func evaluationTerminal(job *batchv1.Job) *batchv1.JobCondition {
	for i := range job.Status.Conditions {
		condition := &job.Status.Conditions[i]
		if condition.Status == corev1.ConditionTrue && (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed) {
			return condition
		}
	}
	return nil
}

func (r *ModelDeploymentReconciler) observeEvaluationJob(
	ctx context.Context, job *batchv1.Job, spec *v1alpha1.PrePromotionEvaluationSpec, result v1alpha1.QualityGateResult,
) v1alpha1.QualityGateResult {
	terminal := evaluationTerminal(job)
	if terminal == nil {
		return evaluationResult(result, v1alpha1.VerdictInconclusive, "EvaluationRunning", "Waiting for the candidate evaluator Job")
	}
	result.CompletedAt = terminal.LastTransitionTime.DeepCopy()
	if terminal.Type == batchv1.JobFailed {
		if terminal.Reason == batchv1.JobReasonDeadlineExceeded {
			return evaluationResult(result, v1alpha1.VerdictError, "EvaluationJobTimedOut", "The evaluator Job exceeded its active deadline")
		}
		return evaluationResult(result, v1alpha1.VerdictError, "EvaluationJobFailed", "The evaluator Job failed before reporting a result")
	}

	var pods corev1.PodList
	err := r.reader().List(ctx, &pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{batchv1.ControllerUidLabel: string(job.UID)})
	if err != nil {
		// Do not memoize an API read error as the Job's final result.
		result.CompletedAt = nil
		return evaluationResult(result, v1alpha1.VerdictError, "EvaluationResultUnavailable", "Could not read the evaluator Pod")
	}
	message, ok := evaluationTerminationMessage(job, pods.Items)
	if !ok {
		return evaluationResult(result, v1alpha1.VerdictError, "EvaluationResultInvalid",
			"The completed evaluator Job did not supply one successful result from its evaluator container")
	}
	return analysis.EvaluateJobResult(spec, result, message)
}

func evaluationTerminationMessage(job *batchv1.Job, pods []corev1.Pod) (string, bool) {
	if job.UID == "" || job.Status.Succeeded != 1 {
		return "", false
	}
	var successful *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		if !metav1.IsControlledBy(pod, job) || pod.Status.Phase != corev1.PodSucceeded {
			continue
		}
		if successful != nil {
			return "", false
		}
		successful = pod
	}
	if successful == nil {
		return "", false
	}
	for _, status := range successful.Status.ContainerStatuses {
		if status.Name == evaluationContainerName && status.State.Terminated != nil && status.State.Terminated.ExitCode == 0 {
			return status.State.Terminated.Message, true
		}
	}
	return "", false
}

func evaluationResult(
	result v1alpha1.QualityGateResult, verdict v1alpha1.Verdict, reason, message string,
) v1alpha1.QualityGateResult {
	result.Verdict, result.Reason, result.Message = verdict, reason, message
	return result
}

// retireEvaluationChildren only removes a completed run's endpoint and starts
// its Job TTL after the result is present in durable status. Superseded
// (unreported) runs may be discarded because they cannot authorize promotion.
func (r *ModelDeploymentReconciler) retireEvaluationChildren(
	ctx context.Context, md *v1alpha1.ModelDeployment, plan rollout,
) error {
	var jobs batchv1.JobList
	labels := client.MatchingLabels{naming.LabelModelDeployment: md.Name, naming.LabelComponent: evaluationContainerName}
	if err := r.List(ctx, &jobs, client.InNamespace(md.Namespace), labels); err != nil {
		return err
	}
	keepServices := make(map[string]bool, len(jobs.Items))
	for i := range jobs.Items {
		job := &jobs.Items[i]
		run := job.Labels[evaluationRunLabel]
		if run == "" || !metav1.IsControlledBy(job, md) || !job.DeletionTimestamp.IsZero() {
			continue
		}
		revision := job.Labels[naming.LabelRevision]
		if saved := persistedEvaluation(md, revision, run); saved != nil && saved.JobUID == string(job.UID) {
			if err := r.expireEvaluationJob(ctx, job); err != nil {
				return err
			}
			continue
		}
		if keepsEvaluationRun(md, plan, revision, run) {
			keepServices[job.Name] = true
		} else if err := client.IgnoreNotFound(r.Delete(ctx, job, client.Preconditions{UID: &job.UID})); err != nil {
			return err
		}
	}

	var services corev1.ServiceList
	if err := r.List(ctx, &services, client.InNamespace(md.Namespace), labels); err != nil {
		return err
	}
	for i := range services.Items {
		service := &services.Items[i]
		run := service.Labels[evaluationRunLabel]
		// The Job may not be in the cache yet if this pass created it.
		justCreated := plan.Output.EvaluationRun == run && plan.Report != nil && plan.Report.Quality.CompletedAt == nil
		if run != "" && !keepServices[service.Name] && !justCreated && metav1.IsControlledBy(service, md) {
			if err := client.IgnoreNotFound(r.Delete(ctx, service, client.Preconditions{UID: &service.UID})); err != nil {
				return err
			}
		}
	}
	return nil
}

func keepsEvaluationRun(md *v1alpha1.ModelDeployment, plan rollout, revision, run string) bool {
	return md.Spec.Rollout.IsCanary() && md.Spec.Rollout.Canary.PrePromotionEvaluation != nil &&
		plan.CanaryRevision == revision && (plan.Output.EvaluationRun == "" || plan.Output.EvaluationRun == run)
}

func (r *ModelDeploymentReconciler) expireEvaluationJob(ctx context.Context, job *batchv1.Job) error {
	if job.Spec.TTLSecondsAfterFinished != nil || evaluationTerminal(job) == nil {
		return nil
	}
	patch := client.MergeFromWithOptions(job.DeepCopy(), client.MergeFromWithOptimisticLock{})
	job = job.DeepCopy()
	job.Spec.TTLSecondsAfterFinished = ptr.To(evaluationRetentionSeconds)
	return client.IgnoreNotFound(r.Patch(ctx, job, patch))
}
