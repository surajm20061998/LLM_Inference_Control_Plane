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
	"crypto/sha256"
	"fmt"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

const (
	evaluationRunLabel      = naming.Domain + "/evaluation-run"
	evaluationContainerName = "evaluator"
	evaluationDatasetVolume = "dataset"
	evaluationDatasetDir    = "/dataset"
	evaluationResultPath    = "/dev/termination-log"
	allCapabilities         = corev1.Capability("ALL")
)

// evaluationChildName is the shared name of a run's Job and Service. A fixed
// prefix and a short digest make it safe for both resource kinds even when the
// ModelDeployment's name is at the limit.
func evaluationChildName(mdName, runID string) string {
	sum := sha256.Sum256([]byte(mdName + "\x00" + runID))
	return fmt.Sprintf("%s-eval-%x", naming.AppName, sum[:12])
}

// renderEvaluationChildren requires a validated evaluator spec. The evaluator
// uses the candidate engine port directly, leaving the serving shim's request
// observations to ordinary inference traffic.
func renderEvaluationChildren(
	md *inferencev1alpha1.ModelDeployment, spec *inferencev1alpha1.PrePromotionEvaluationSpec,
	revision, runID string,
) (*batchv1.Job, *corev1.Service) {
	name := evaluationChildName(md.Name, runID)
	meta := metav1.ObjectMeta{
		Name:      name,
		Namespace: md.Namespace,
		Labels:    naming.CommonLabels(md.Name),
		OwnerReferences: []metav1.OwnerReference{
			ownerReferenceFor(md),
		},
	}
	meta.Labels[naming.LabelComponent] = evaluationContainerName
	meta.Labels[naming.LabelRevision] = revision
	meta.Labels[evaluationRunLabel] = runID

	selector := naming.VariantServiceSelector(md.Name, inferencev1alpha1.VariantCanary)
	selector[naming.LabelRevision] = revision
	service := &corev1.Service{
		ObjectMeta: *meta.DeepCopy(),
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: selector,
			Ports: []corev1.ServicePort{{
				Name:       naming.PortNameEngine,
				Port:       naming.EnginePort,
				Protocol:   corev1.ProtocolTCP,
				TargetPort: intstr.FromString(naming.PortNameEngine),
			}},
		},
	}

	deadlineSeconds := int64(spec.ResolvedTimeout() / time.Second)
	endpoint := fmt.Sprintf("http://%s.%s.svc:%d", service.Name, service.Namespace, naming.EnginePort)
	job := &batchv1.Job{
		ObjectMeta: meta,
		Spec: batchv1.JobSpec{
			Completions:           ptr.To(int32(1)),
			Parallelism:           ptr.To(int32(1)),
			BackoffLimit:          ptr.To(int32(0)),
			ActiveDeadlineSeconds: &deadlineSeconds,
			PodReplacementPolicy:  ptr.To(batchv1.Failed),
			Template: corev1.PodTemplateSpec{
				// Leave out the ModelDeployment serving label. The direct
				// serving and metrics Services and the HPA select that label.
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
					naming.LabelComponent: evaluationContainerName,
					evaluationRunLabel:    runID,
				}},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: ptr.To(false),
					EnableServiceLinks:           ptr.To(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptr.To(true),
						RunAsUser:    ptr.To(nonRootUID),
						RunAsGroup:   ptr.To(nonRootGID),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
					Volumes: []corev1.Volume{evaluationDatasetVolumeFor(spec)},
					Containers: []corev1.Container{{
						Name:                     evaluationContainerName,
						Image:                    spec.Image,
						ImagePullPolicy:          corev1.PullIfNotPresent,
						Resources:                *spec.Resources.DeepCopy(),
						TerminationMessagePath:   evaluationResultPath,
						TerminationMessagePolicy: corev1.TerminationMessageReadFile,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							ReadOnlyRootFilesystem:   ptr.To(true),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCapabilities}},
						},
						Env: []corev1.EnvVar{
							{Name: "LLMCP_EVALUATION_ENDPOINT", Value: endpoint},
							{Name: "LLMCP_EVALUATION_MODEL", Value: md.Spec.Model.Name},
							{Name: "LLMCP_EVALUATION_RUN_ID", Value: runID},
							{Name: "LLMCP_EVALUATION_CANDIDATE_REVISION", Value: revision},
							{Name: "LLMCP_EVALUATION_DATASET_VERSION", Value: spec.Dataset.Version},
							{Name: "LLMCP_EVALUATION_DATASET_DIR", Value: evaluationDatasetDir},
							{Name: "LLMCP_EVALUATION_RESULT_PATH", Value: evaluationResultPath},
						},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      evaluationDatasetVolume,
							MountPath: evaluationDatasetDir,
							ReadOnly:  true,
						}},
					}},
				},
			},
		},
	}
	return job, service
}

func evaluationDatasetVolumeFor(spec *inferencev1alpha1.PrePromotionEvaluationSpec) corev1.Volume {
	volume := corev1.Volume{Name: evaluationDatasetVolume}
	if configMap := spec.Dataset.ConfigMap; configMap != nil {
		volume.ConfigMap = &corev1.ConfigMapVolumeSource{LocalObjectReference: *configMap}
	}
	if claim := spec.Dataset.PersistentVolumeClaim; claim != nil {
		volume.PersistentVolumeClaim = &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name, ReadOnly: true}
	}
	return volume
}
