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
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/engine"
)

const (
	modelMountPath = "/models"
	// Stage at a separate path so the empty volume cannot shadow the image's weights.
	modelStagingPath       = "/mnt/model"
	modelInitContainerName = "model-init"
)

type modelDelivery struct {
	// A local file or directory is read-only. A cache directory is writable
	// so a profile that downloads its own weights can populate it at startup.
	modelPath      string
	cacheDir       string
	volume         *corev1ac.VolumeApplyConfiguration
	initContainers []*corev1ac.ContainerApplyConfiguration
}

// buildModelDelivery plans storage without querying the cluster. In
// particular a WaitForFirstConsumer claim must be referenced by a pod before
// it can bind. The kubelet reports mount failures and the engine loads the file.
func buildModelDelivery(src inferencev1alpha1.ModelSourceSpec) (modelDelivery, error) {
	volume := corev1ac.Volume().WithName(engine.ModelVolumeName)
	switch {
	case src.Image != nil:
		init, err := applyConfigFrom[corev1ac.ContainerApplyConfiguration](buildModelInitContainer(src.Image))
		if err != nil {
			return modelDelivery{}, fmt.Errorf("converting model init container: %w", err)
		}
		return modelDelivery{
			modelPath:      runtimeModelPath(src.Image),
			volume:         volume.WithEmptyDir(corev1ac.EmptyDirVolumeSource()),
			initContainers: []*corev1ac.ContainerApplyConfiguration{init},
		}, nil
	case src.HuggingFace != nil:
		// Preserve the native llama.cpp download and per-pod emptyDir cache.
		return modelDelivery{
			cacheDir: modelMountPath,
			volume:   volume.WithEmptyDir(corev1ac.EmptyDirVolumeSource()),
		}, nil
	case src.PersistentVolumeClaim != nil:
		pvc := src.PersistentVolumeClaim
		if len(validation.IsDNS1123Subdomain(pvc.ClaimName)) != 0 {
			return modelDelivery{}, fmt.Errorf(".spec.model.source.persistentVolumeClaim.claimName must be a valid PVC name")
		}
		if !path.IsAbs(pvc.Path) || path.Clean(pvc.Path) != pvc.Path || strings.ContainsAny(pvc.Path, "\\\x00") {
			return modelDelivery{}, fmt.Errorf(".spec.model.source.persistentVolumeClaim.path must be an absolute, clean path inside the volume")
		}
		if pvc.ReadOnly != nil && !*pvc.ReadOnly {
			return modelDelivery{}, fmt.Errorf(".spec.model.source.persistentVolumeClaim.readOnly must be true")
		}
		return modelDelivery{
			modelPath: path.Join(modelMountPath, pvc.Path),
			volume: volume.WithPersistentVolumeClaim(corev1ac.PersistentVolumeClaimVolumeSource().
				WithClaimName(pvc.ClaimName).WithReadOnly(true)),
		}, nil
	default:
		return modelDelivery{}, fmt.Errorf("no model source in .spec.model.source: set image, huggingFace or persistentVolumeClaim")
	}
}

// Preserve the basename of the OCI artifact, including its file extension.
func runtimeModelPath(src *inferencev1alpha1.ImageModelSource) string {
	return path.Join(modelMountPath, path.Base(src.Path))
}

// The model image must provide cp. It runs as the pod's non-root user and
// writes only into the shared staging volume.
func buildModelInitContainer(src *inferencev1alpha1.ImageModelSource) corev1.Container {
	dest := path.Join(modelStagingPath, path.Base(src.Path))
	return corev1.Container{
		Name:            modelInitContainerName,
		Image:           src.Image,
		ImagePullPolicy: src.PullPolicy,
		Command:         []string{"cp", src.Path, dest},
		VolumeMounts: []corev1.VolumeMount{{
			Name:      engine.ModelVolumeName,
			MountPath: modelStagingPath,
		}},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			ReadOnlyRootFilesystem:   ptr.To(true),
			RunAsNonRoot:             ptr.To(true),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
	}
}
