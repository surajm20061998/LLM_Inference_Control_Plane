package controller

import (
	"context"
	"crypto/sha256"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;create;patch;delete

const (
	activationPort          = 8080
	activationCandidatePort = 8081
	activationControlPort   = 9090
	activationTokenVolume   = "activation-token"
	activationTokenDir      = "/var/run/llmcp-activation"
	activationControl       = "control"
	kindAppsDeployment      = "Deployment"
)

func activationName(md *v1alpha1.ModelDeployment) string {
	hash := sha256.Sum256([]byte(md.Namespace + "/" + md.Name + "/" + string(md.UID)))
	return fmt.Sprintf("llmcp-activation-%x", hash[:10])
}

func activationSelector(md *v1alpha1.ModelDeployment) map[string]string {
	return map[string]string{"llmcp.io/activation": activationName(md)}
}

func useActivator(md *v1alpha1.ModelDeployment) bool {
	return md.Spec.Serving.Activation != nil && md.Status.Activation != nil && md.Status.Activation.RoutingReady
}

func activationTargetPort(variant v1alpha1.Variant) string {
	if variant == v1alpha1.VariantCanary {
		return "candidate"
	}
	return naming.PortNameHTTP
}

func activationServiceURL(md *v1alpha1.ModelDeployment, suffix string, port int32) string {
	return fmt.Sprintf("http://%s%s.%s.svc:%d", activationName(md), suffix, md.Namespace, port)
}

func activationPublicService(md *v1alpha1.ModelDeployment, service *corev1ac.ServiceApplyConfiguration,
	variant v1alpha1.Variant,
) *corev1ac.ServiceApplyConfiguration {
	service.Spec.Selector = activationSelector(md)
	service.Spec.Ports[0].TargetPort = ptr.To(intstr.FromString(activationTargetPort(variant)))
	return service
}

func activationMetadata(md *v1alpha1.ModelDeployment, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: md.Namespace,
		OwnerReferences: []metav1.OwnerReference{ownerReferenceFor(md)}}
}

func activationDeployment(md *v1alpha1.ModelDeployment, port int32) *appsv1.Deployment {
	spec := md.Spec.Serving.Activation
	labels := activationSelector(md)
	healthPath := "/health"
	if md.Spec.Serving.ShimEnabled() {
		healthPath = naming.ShimHealthPath
	}
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: appsv1.SchemeGroupVersion.String(), Kind: kindAppsDeployment},
		ObjectMeta: activationMetadata(md, activationName(md)),
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: labels},
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: ptr.To(false), EnableServiceLinks: ptr.To(false),
					TerminationGracePeriodSeconds: ptr.To(int64(25)),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(nonRootUID), RunAsGroup: ptr.To(nonRootGID),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Volumes: []corev1.Volume{{Name: activationTokenVolume, VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName: spec.TokenSecretRef.Name,
							Items:      []corev1.KeyToPath{{Key: spec.TokenSecretRef.Key, Path: "token"}},
						},
					}}},
					Containers: []corev1.Container{{
						Name: "activator", Image: spec.Image, ImagePullPolicy: corev1.PullIfNotPresent,
						Args: []string{
							"--namespace=" + md.Namespace, "--name=" + md.Name, "--uid=" + string(md.UID),
							"--backend=" + activationServiceURL(md, "-backend", port),
							"--candidate=" + activationServiceURL(md, "-candidate", port),
							"--health-path=" + healthPath,
							"--wait-timeout=" + spec.ResolvedWaitTimeout().String(),
							fmt.Sprintf("--max-pending=%d", ptr.Deref(spec.MaxPending, 32)),
							fmt.Sprintf("--max-request-bytes=%d", ptr.Deref(spec.MaxRequestBytes, 262144)),
							fmt.Sprintf("--max-buffered-bytes=%d", ptr.Deref(spec.MaxBufferedBytes, 4194304)),
						},
						Ports: []corev1.ContainerPort{
							{Name: naming.PortNameHTTP, ContainerPort: activationPort},
							{Name: activationTargetPort(v1alpha1.VariantCanary), ContainerPort: activationCandidatePort},
							{Name: activationControl, ContainerPort: activationControlPort},
						},
						VolumeMounts: []corev1.VolumeMount{{Name: activationTokenVolume, MountPath: activationTokenDir, ReadOnly: true}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
							Path: "/readyz", Port: intstr.FromInt32(activationControlPort),
						}}, PeriodSeconds: 2},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
						},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{allCapabilities}},
						},
					}},
				},
			},
		},
	}
}

func activationNetworkPolicy(md *v1alpha1.ModelDeployment, managerNamespace string) *networkingv1.NetworkPolicy {
	tcp := corev1.ProtocolTCP
	port := func(n int32) networkingv1.NetworkPolicyPort {
		return networkingv1.NetworkPolicyPort{Protocol: &tcp, Port: ptr.To(intstr.FromInt32(n))}
	}
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: activationMetadata(md, activationName(md)),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: activationSelector(md)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{Ports: []networkingv1.NetworkPolicyPort{port(activationPort), port(activationCandidatePort)}},
				{Ports: []networkingv1.NetworkPolicyPort{port(activationControlPort)}, From: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": managerNamespace}},
					PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"control-plane": "controller-manager"}},
				}}},
			},
		},
	}
}

func (r *ModelDeploymentReconciler) ensureActivationChildren(ctx context.Context, md *v1alpha1.ModelDeployment) error {
	name := activationName(md)
	backend := buildDirectService(md).WithName(name + "-backend")
	if prior := savedGateway(md); prior != nil && prior.Config != nil && md.Status.Canary.Revision != "" {
		// The old weighted route can still be live during a configuration
		// handoff. Keep its primary listener scoped to the primary revision.
		backend.Spec.Selector = naming.VariantServiceSelector(md.Name, v1alpha1.VariantPrimary)
	}
	candidate := buildDirectService(md).WithName(name + "-candidate")
	candidate.Spec.Selector = naming.VariantServiceSelector(md.Name, v1alpha1.VariantCanary)
	control := corev1ac.Service(name, md.Namespace).WithOwnerReferences(ownerReference(md)).
		WithSpec(corev1ac.ServiceSpec().WithSelector(activationSelector(md)).
			WithPorts(corev1ac.ServicePort().WithName(activationControl).WithPort(activationControlPort)))
	objects := []any{activationNetworkPolicy(md, firstNonEmpty(r.ManagerNamespace, "llmcp-system")),
		backend, candidate, control, activationDeployment(md, *backend.Spec.Ports[0].Port)}
	for _, item := range objects {
		obj, err := applyConfigFrom[unstructured.Unstructured](item)
		if err != nil {
			return err
		}
		if err := r.applyOwnedOptionalChild(ctx, md, obj); err != nil {
			return err
		}
	}
	return nil
}

func (r *ModelDeploymentReconciler) retireActivationChildren(ctx context.Context, md *v1alpha1.ModelDeployment) error {
	name := activationName(md)
	children := []client.Object{&appsv1.Deployment{}, &networkingv1.NetworkPolicy{},
		&corev1.Service{}, &corev1.Service{}, &corev1.Service{}}
	for i, child := range children {
		suffix := []string{"", "", "", "-backend", "-candidate"}[i]
		err := r.reader().Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: name + suffix}, child)
		if err != nil {
			if client.IgnoreNotFound(err) != nil {
				return err
			}
			continue
		}
		if metav1.IsControlledBy(child, md) {
			uid := child.GetUID()
			if err := client.IgnoreNotFound(r.Delete(ctx, child, client.Preconditions{UID: &uid})); err != nil {
				return err
			}
		}
	}
	return nil
}
