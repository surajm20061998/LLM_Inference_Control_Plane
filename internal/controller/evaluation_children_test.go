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
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

func TestRenderEvaluationChildren(t *testing.T) {
	const revision, runID = "revision42", "current-evaluation"
	md := &inferencev1alpha1.ModelDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "helpdesk", Namespace: "models", UID: "test-deployment-uid"},
		Spec: inferencev1alpha1.ModelDeploymentSpec{
			Model: inferencev1alpha1.ModelSpec{Name: "ticket-classifier"},
		},
	}
	spec := &inferencev1alpha1.PrePromotionEvaluationSpec{
		Image: "registry.example.test/evaluator@sha256:" + strings.Repeat("a", 64),
		Dataset: inferencev1alpha1.EvaluationDatasetRef{
			Version: "cases-v1", ConfigMap: &corev1.LocalObjectReference{Name: "cases"},
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
		},
		Timeout: ptr.To(metav1.Duration{Duration: 20 * time.Second}),
	}

	job, service := renderEvaluationChildren(md, spec, revision, runID)
	if job.Name != service.Name || job.Name != evaluationChildName(md.Name, runID) ||
		job.Namespace != md.Namespace || service.Namespace != md.Namespace ||
		!metav1.IsControlledBy(job, md) || !metav1.IsControlledBy(service, md) {
		t.Fatalf("evaluation children must share a deterministic name and controller owner: %v / %v", job.Name, service.Name)
	}
	for _, child := range []metav1.Object{job, service} {
		got := child.GetLabels()
		if got[naming.LabelModelDeployment] != md.Name || got[naming.LabelRevision] != revision ||
			got[evaluationRunLabel] != runID {
			t.Fatalf("child labels = %v", got)
		}
	}

	assertEvaluationService(t, md, service, revision)
	assertEvaluationJob(t, md, spec, job, revision, runID)
}

func assertEvaluationService(
	t *testing.T, md *inferencev1alpha1.ModelDeployment, service *corev1.Service, revision string,
) {
	t.Helper()
	if service.Spec.Type != corev1.ServiceTypeClusterIP || service.Spec.PublishNotReadyAddresses ||
		len(service.Spec.Ports) != 1 ||
		service.Spec.Ports[0].TargetPort != intstr.FromString(naming.PortNameEngine) {
		t.Fatalf("evaluation Service does not isolate ready engine endpoints: %+v", service.Spec)
	}
	selector := labels.SelectorFromSet(service.Spec.Selector)
	for _, tc := range []struct {
		name     string
		deploy   string
		variant  inferencev1alpha1.Variant
		revision string
		want     bool
	}{
		{name: "candidate at evaluated revision", deploy: md.Name, variant: inferencev1alpha1.VariantCanary, revision: revision, want: true},
		{name: "primary at evaluated revision", deploy: md.Name, variant: inferencev1alpha1.VariantPrimary, revision: revision},
		{name: "different candidate revision", deploy: md.Name, variant: inferencev1alpha1.VariantCanary, revision: "superseded"},
		{name: "other ModelDeployment", deploy: "other", variant: inferencev1alpha1.VariantCanary, revision: revision},
	} {
		if got := selector.Matches(labels.Set(naming.PodLabels(tc.deploy, tc.variant, tc.revision))); got != tc.want {
			t.Errorf("Service selector matched %s = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func assertEvaluationJob(
	t *testing.T, md *inferencev1alpha1.ModelDeployment, spec *inferencev1alpha1.PrePromotionEvaluationSpec,
	job *batchv1.Job, revision, runID string,
) {
	t.Helper()
	if ptr.Deref(job.Spec.Completions, 0) != 1 || ptr.Deref(job.Spec.Parallelism, 0) != 1 ||
		ptr.Deref(job.Spec.BackoffLimit, -1) != 0 ||
		ptr.Deref(job.Spec.ActiveDeadlineSeconds, 0) != 20 ||
		ptr.Deref(job.Spec.PodReplacementPolicy, batchv1.TerminatingOrFailed) != batchv1.Failed ||
		job.Spec.TTLSecondsAfterFinished != nil {
		t.Fatalf("Job must run one bounded attempt and keep its result for the controller: %+v", job.Spec)
	}
	pod := job.Spec.Template.Spec
	if ptr.Deref(pod.AutomountServiceAccountToken, true) ||
		pod.RestartPolicy != corev1.RestartPolicyNever ||
		!ptr.Deref(pod.SecurityContext.RunAsNonRoot, false) ||
		ptr.Deref(pod.SecurityContext.RunAsUser, 0) != nonRootUID ||
		pod.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("unexpected evaluator Pod identity or restart settings: %+v", pod)
	}
	if labels.SelectorFromSet(naming.ServiceSelector(md.Name)).Matches(labels.Set(job.Spec.Template.Labels)) {
		t.Fatal("evaluator Pods must stay out of the serving, scrape, and HPA selectors")
	}

	// The kubelet allows at most 4096 bytes per container and distributes
	// 12KiB across the Pod. One evaluator and no init containers keep the
	// allowed 2KiB result within both limits.
	containers := len(pod.Containers) + len(pod.InitContainers)
	if len(pod.Containers) != 1 || len(pod.InitContainers) != 0 || min(4096, (12<<10)/containers) < 2<<10 {
		t.Fatalf("termination result unexpectedly shared with %d containers", containers)
	}
	assertEvaluationContainer(t, md, spec, job, revision, runID)
}

func assertEvaluationContainer(
	t *testing.T, md *inferencev1alpha1.ModelDeployment, spec *inferencev1alpha1.PrePromotionEvaluationSpec,
	job *batchv1.Job, revision, runID string,
) {
	t.Helper()
	pod := job.Spec.Template.Spec
	evaluator := pod.Containers[0]
	if evaluator.Name != evaluationContainerName || evaluator.Image != spec.Image ||
		len(evaluator.Command) != 0 || len(evaluator.Args) != 0 ||
		evaluator.TerminationMessagePath != evaluationResultPath ||
		evaluator.TerminationMessagePolicy != corev1.TerminationMessageReadFile {
		t.Fatalf("unexpected evaluator image or result channel: %+v", evaluator)
	}
	context := evaluator.SecurityContext
	if ptr.Deref(context.AllowPrivilegeEscalation, true) || !ptr.Deref(context.ReadOnlyRootFilesystem, false) ||
		len(context.Capabilities.Drop) != 1 || context.Capabilities.Drop[0] != allCapabilities {
		t.Fatalf("unexpected evaluator container security context: %+v", context)
	}
	wantEnv := map[string]string{
		"LLMCP_EVALUATION_ENDPOINT":           fmt.Sprintf("http://%s.%s.svc:%d", job.Name, md.Namespace, naming.EnginePort),
		"LLMCP_EVALUATION_MODEL":              md.Spec.Model.Name,
		"LLMCP_EVALUATION_RUN_ID":             runID,
		"LLMCP_EVALUATION_CANDIDATE_REVISION": revision,
		"LLMCP_EVALUATION_DATASET_VERSION":    spec.Dataset.Version,
		"LLMCP_EVALUATION_DATASET_DIR":        evaluationDatasetDir,
		"LLMCP_EVALUATION_RESULT_PATH":        evaluationResultPath,
	}
	if len(evaluator.Env) != len(wantEnv) {
		t.Fatalf("evaluator env = %v, want %v", evaluator.Env, wantEnv)
	}
	for _, env := range evaluator.Env {
		if wantEnv[env.Name] != env.Value {
			t.Errorf("env %s = %q, want %q", env.Name, env.Value, wantEnv[env.Name])
		}
	}
	if len(pod.Volumes) != 1 || pod.Volumes[0].ConfigMap.Name != spec.Dataset.ConfigMap.Name ||
		len(evaluator.VolumeMounts) != 1 || !evaluator.VolumeMounts[0].ReadOnly ||
		evaluator.VolumeMounts[0].MountPath != evaluationDatasetDir {
		t.Fatalf("unexpected dataset mount in Pod: %+v", pod.Volumes)
	}
	evaluator.Resources.Requests[corev1.ResourceCPU] = resource.MustParse("250m")
	if !spec.Resources.Requests.Cpu().Equal(resource.MustParse("100m")) {
		t.Fatal("rendered evaluator resources share a mutable map with the ModelDeployment spec")
	}
}

func TestRenderEvaluationPVC(t *testing.T) {
	spec := &inferencev1alpha1.PrePromotionEvaluationSpec{
		Dataset: inferencev1alpha1.EvaluationDatasetRef{
			Version: "cases-v2", PersistentVolumeClaim: &corev1.LocalObjectReference{Name: "cases-pvc"},
		},
	}
	job, _ := renderEvaluationChildren(&inferencev1alpha1.ModelDeployment{}, spec, "rev", "run")
	pod := job.Spec.Template.Spec
	if ptr.Deref(job.Spec.ActiveDeadlineSeconds, 0) != 300 ||
		pod.Volumes[0].PersistentVolumeClaim.ClaimName != spec.Dataset.PersistentVolumeClaim.Name ||
		!pod.Volumes[0].PersistentVolumeClaim.ReadOnly ||
		!pod.Containers[0].VolumeMounts[0].ReadOnly {
		t.Fatalf("default deadline or PVC mount is incorrect: %+v", job.Spec)
	}
}

func TestEvaluationChildName(t *testing.T) {
	longName := strings.Repeat("x", 63)
	current := evaluationChildName(longName, "current")
	if issues := validation.IsDNS1035Label(current); len(issues) != 0 {
		t.Fatalf("invalid Job and Service name %q: %v", current, issues)
	}
	if current != evaluationChildName(longName, "current") ||
		current == evaluationChildName(longName, "replacement") ||
		current == evaluationChildName("different", "current") {
		t.Fatal("evaluation child names must identify the ModelDeployment and run")
	}
}
