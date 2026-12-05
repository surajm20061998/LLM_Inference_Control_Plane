package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/analysis"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/canary"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/observability"
)

const (
	shadowComponent      = "shadow-evaluator"
	shadowRunLabel       = "llmcp.io/shadow-run"
	shadowMirrorFeature  = "HTTPRouteRequestPercentageMirror"
	shadowMethodFeature  = "HTTPRouteMethodMatching"
	shadowMirrorOverride = "llmcp.io/percentage-mirror-supported"
	shadowHTTPPort       = 8080
	shadowMetricsPort    = 9090
	shadowReasonRejected = "GatewayMirrorRejected"
	shadowReasonComplete = "ShadowComplete"
)

type shadowMirror struct {
	name    string
	percent int32
}

func validateShadow(spec *inferencev1alpha1.ShadowEvaluationSpec, provider inferencev1alpha1.AnalysisProviderSpec) error {
	if spec == nil {
		return nil
	}
	if strings.TrimSpace(spec.Image) == "" || spec.SamplePercent < 1 || spec.SamplePercent > 100 {
		return fmt.Errorf("shadowEvaluation requires an image and samplePercent between 1 and 100")
	}
	if _, err := regexp.Compile(spec.ContentPattern); err != nil || len(spec.ContentPattern) == 0 || len(spec.ContentPattern) > 256 {
		return fmt.Errorf("shadowEvaluation contentPattern must be a valid RE2 expression of 1 to 256 bytes")
	}
	if spec.ResolvedTimeout() < time.Second || spec.ResolvedTimeout() > 30*time.Second {
		return fmt.Errorf("shadowEvaluation timeout must be between 1s and 30s")
	}
	retention := spec.ResolvedRetention()
	if retention < time.Second || retention > 10*time.Minute || retention%time.Second != 0 ||
		retention > spec.QualityGate.ResolvedMaxAge() {
		return fmt.Errorf("shadowEvaluation retention must be between 1s and 10m, in whole seconds, within qualityGate.maxAge")
	}
	if _, err := analysis.ParsePrometheusAddress(provider.Address); err != nil {
		return fmt.Errorf("shadowEvaluation requires a valid canary analysis provider address")
	}
	return analysis.ValidateQualityGate(&spec.QualityGate)
}

func shadowConfig(md *inferencev1alpha1.ModelDeployment) *inferencev1alpha1.ShadowEvaluationSpec {
	if gateway := requestedGateway(md); gateway != nil {
		return gateway.ShadowEvaluation
	}
	return nil
}

func shadowIdentity(md *inferencev1alpha1.ModelDeployment, candidate *appsv1.Deployment,
	spec *inferencev1alpha1.ShadowEvaluationSpec,
) (string, error) {
	payload, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	identity := fmt.Sprintf("%s\x00%s\x00%d\x00%s\x00%s", md.UID, candidate.UID, candidate.Generation,
		candidate.Spec.Template.Labels[naming.LabelRevision], payload)
	sum := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("%x", sum[:20]), nil
}

func shadowChildName(run string) string { return "llmcp-shadow-" + run }

// observeShadow prepares a single evaluator for the current ready candidate.
// The HTTPRoute only references its Service after the evaluator is available.
func (r *ModelDeploymentReconciler) observeShadow(ctx context.Context, md *inferencev1alpha1.ModelDeployment,
	target string, candidate *appsv1.Deployment, replicas int32,
) (*inferencev1alpha1.ShadowEvaluationStatus, *shadowMirror) {
	spec := shadowConfig(md)
	if spec == nil {
		return nil, nil
	}
	if !deploymentReadyAt(candidate, target, replicas) || replicas == 0 {
		return shadowStatus("", "CandidateNotReady", "Waiting for the zero-weight candidate"), nil
	}
	run, err := shadowIdentity(md, candidate, spec)
	if err != nil {
		return shadowStatus("", "ShadowIdentityError", "Could not identify the shadow evaluation run"), nil
	}
	if prior := savedGateway(md); prior != nil && prior.Shadow != nil && prior.Shadow.Run == run &&
		prior.Shadow.Reason == shadowReasonRejected {
		return prior.Shadow.DeepCopy(), nil
	}
	supported, err := r.shadowCapability(ctx, md)
	if err != nil {
		return shadowStatus(run, "GatewayMirrorUnavailable", "Could not discover Gateway mirror capability"), nil
	}
	if !supported {
		return shadowStatus(run, "GatewayMirrorUnsupported", "GatewayClass must advertise percentage mirroring or declare support on the class"), nil
	}
	ready, err := r.reconcileShadowChildren(ctx, md, candidate, spec, target, run)
	if err != nil {
		return shadowStatus(run, "ShadowEvaluatorUnavailable", "Could not reconcile the shadow evaluator: "+err.Error()), nil
	}
	if !ready {
		return shadowStatus(run, "ShadowEvaluatorPending", "Waiting for the shadow evaluator to become ready"), nil
	}
	return shadowStatus(run, "ShadowRoutePending", "Waiting for the Gateway to acknowledge mirroring"),
		&shadowMirror{name: shadowChildName(run), percent: spec.SamplePercent}
}

func shadowStatus(run, reason, message string) *inferencev1alpha1.ShadowEvaluationStatus {
	return &inferencev1alpha1.ShadowEvaluationStatus{Run: run, Reason: reason, Message: message}
}

func acknowledgeShadow(status *inferencev1alpha1.ShadowEvaluationStatus, mirror *shadowMirror,
	route gatewayRouteObservation,
) (*inferencev1alpha1.ShadowEvaluationStatus, *shadowMirror) {
	if status == nil {
		return nil, nil
	}
	if route.MirrorRejected {
		return shadowStatus(status.Run, shadowReasonRejected, route.Message), nil
	}
	if route.Acknowledged && route.Mirror {
		status.Ready = true
		status.Reason = "ShadowActive"
		status.Message = "Gateway acknowledged the zero-weight mirror"
	}
	return status, mirror
}

func (r *ModelDeploymentReconciler) shadowCapability(ctx context.Context, md *inferencev1alpha1.ModelDeployment) (bool, error) {
	present, err := r.hasGatewayAPI(ctx)
	if err != nil || !present {
		return false, err
	}
	parent := gatewayParentRef(md)
	gateway, err := r.getRoutingObject(ctx, gatewayGVK, parent["namespace"].(string), parent["name"].(string))
	if err != nil || gateway == nil {
		return false, err
	}
	className, _, _ := unstructured.NestedString(gateway.Object, gatewayFieldSpec, "gatewayClassName")
	if className == "" {
		return false, nil
	}
	class, err := r.getRoutingObject(ctx, gatewayClassGVK, "", className)
	if err != nil || class == nil {
		return false, err
	}
	features := routingObjects(class.Object, "status", "supportedFeatures")
	if len(features) == 0 {
		return class.GetAnnotations()[shadowMirrorOverride] == annotationEnabled, nil
	}
	var sampling, method bool
	for _, feature := range features {
		sampling = sampling || feature[gatewayFieldName] == shadowMirrorFeature
		method = method || feature[gatewayFieldName] == shadowMethodFeature
	}
	return sampling && method, nil
}

func shadowDeployment(md *inferencev1alpha1.ModelDeployment, candidate *appsv1.Deployment,
	spec *inferencev1alpha1.ShadowEvaluationSpec, revision, run string,
) *appsv1.Deployment {
	name := shadowChildName(run)
	labels := map[string]string{naming.LabelComponent: shadowComponent, shadowRunLabel: run}
	metadata := shadowMetadata(md, name, run)
	// Use the actual candidate engine's mounted credential, independently of
	// the copied request. Fallback auth headers never enter the evaluator.
	env := []corev1.EnvVar{
		{Name: "LLMCP_SHADOW_TARGET", Value: fmt.Sprintf("http://%s-engine.%s.svc:%d/v1/chat/completions", name, md.Namespace, naming.EnginePort)},
		{Name: "LLMCP_SHADOW_MODEL", Value: md.Spec.Model.Name},
		{Name: "LLMCP_SHADOW_NAMESPACE", Value: md.Namespace},
		{Name: "LLMCP_SHADOW_DEPLOYMENT", Value: md.Name},
		{Name: "LLMCP_SHADOW_REVISION", Value: revision},
		{Name: "LLMCP_SHADOW_RUN", Value: run},
		{Name: "LLMCP_SHADOW_DATASET", Value: spec.QualityGate.DatasetVersion},
		{Name: "LLMCP_SHADOW_EVALUATOR", Value: spec.QualityGate.EvaluatorVersion},
		{Name: "LLMCP_SHADOW_PATTERN", Value: strings.ReplaceAll(spec.ContentPattern, "$", "$$")},
	}
	if ref := md.Spec.Engine.APIKeySecretRef; ref != nil {
		env = append(env, corev1.EnvVar{Name: "LLMCP_SHADOW_ENGINE_KEY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: ref.DeepCopy()}})
	}
	probe := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
		Path: "/readyz", Port: intstr.FromInt32(shadowMetricsPort),
	}}, PeriodSeconds: 2}
	return &appsv1.Deployment{
		ObjectMeta: metadata,
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					ImagePullSecrets:              candidate.Spec.Template.Spec.ImagePullSecrets,
					AutomountServiceAccountToken:  ptr.To(false),
					EnableServiceLinks:            ptr.To(false),
					TerminationGracePeriodSeconds: ptr.To(int64(spec.ResolvedTimeout()/time.Second) + 2),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(nonRootUID), RunAsGroup: ptr.To(nonRootGID),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name: shadowComponent, Image: spec.Image, ImagePullPolicy: corev1.PullIfNotPresent,
						Env: env,
						Args: []string{
							fmt.Sprintf("--max-request-bytes=%d", ptr.Deref(spec.MaxRequestBytes, 16384)),
							fmt.Sprintf("--max-concurrency=%d", ptr.Deref(spec.MaxConcurrency, 1)),
							fmt.Sprintf("--max-output-tokens=%d", ptr.Deref(spec.MaxOutputTokens, 128)),
							"--timeout=" + spec.ResolvedTimeout().String(), "--retention=" + spec.ResolvedRetention().String(),
						},
						Ports:          []corev1.ContainerPort{{Name: "shadow", ContainerPort: shadowHTTPPort}, {Name: naming.PortNameMetrics, ContainerPort: shadowMetricsPort}},
						ReadinessProbe: probe,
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

func shadowMetadata(md *inferencev1alpha1.ModelDeployment, name, run string) metav1.ObjectMeta {
	labels := naming.CommonLabels(md.Name)
	labels[naming.LabelComponent] = shadowComponent
	labels[shadowRunLabel] = run
	return metav1.ObjectMeta{Name: name, Namespace: md.Namespace, Labels: labels,
		OwnerReferences: []metav1.OwnerReference{ownerReferenceFor(md)}}
}

func shadowServices(md *inferencev1alpha1.ModelDeployment, revision, run string) [2]*corev1.Service {
	name := shadowChildName(run)
	selector := naming.VariantServiceSelector(md.Name, inferencev1alpha1.VariantCanary)
	selector[naming.LabelRevision] = revision
	front := &corev1.Service{
		ObjectMeta: shadowMetadata(md, name, run),
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{naming.LabelComponent: shadowComponent, shadowRunLabel: run},
			Ports: []corev1.ServicePort{
				{Name: "shadow", Port: shadowHTTPPort, TargetPort: intstr.FromString("shadow")},
				{Name: naming.PortNameMetrics, Port: shadowMetricsPort, TargetPort: intstr.FromString(naming.PortNameMetrics)},
			},
		},
	}
	back := &corev1.Service{
		ObjectMeta: shadowMetadata(md, name+"-engine", run),
		Spec: corev1.ServiceSpec{
			Selector: selector,
			Ports: []corev1.ServicePort{{Name: naming.PortNameEngine, Port: naming.EnginePort,
				TargetPort: intstr.FromString(naming.PortNameEngine)}},
		},
	}
	back.Labels[naming.LabelComponent] = "shadow-engine"
	return [2]*corev1.Service{front, back}
}

func (r *ModelDeploymentReconciler) reconcileShadowChildren(ctx context.Context, md *inferencev1alpha1.ModelDeployment,
	candidate *appsv1.Deployment, spec *inferencev1alpha1.ShadowEvaluationSpec, revision, run string,
) (bool, error) {
	for _, service := range shadowServices(md, revision, run) {
		service.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: gatewayKindService}
		obj, err := applyConfigFrom[unstructured.Unstructured](service)
		if err != nil {
			return false, err
		}
		if err := r.applyOwnedOptionalChild(ctx, md, obj); err != nil {
			return false, err
		}
	}
	dep := shadowDeployment(md, candidate, spec, revision, run)
	dep.TypeMeta = metav1.TypeMeta{APIVersion: appsv1.SchemeGroupVersion.String(), Kind: kindAppsDeployment}
	obj, err := applyConfigFrom[unstructured.Unstructured](dep)
	if err != nil {
		return false, err
	}
	if err := r.applyOwnedOptionalChild(ctx, md, obj); err != nil {
		return false, err
	}
	if err := r.reconcileShadowMonitor(ctx, md, run); err != nil {
		return false, err
	}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
		return false, err
	}
	return dep.Status.ObservedGeneration == dep.Generation && dep.Status.AvailableReplicas == 1, nil
}

func (r *ModelDeploymentReconciler) reconcileShadowMonitor(ctx context.Context, md *inferencev1alpha1.ModelDeployment, run string) error {
	if r.Discovery == nil {
		return nil
	}
	present, err := r.Discovery.Has(ctx, observability.ServiceMonitorGVK)
	if err != nil || !present {
		return err
	}
	monitor := observability.BuildServiceMonitor(observability.ServiceMonitorInput{
		Name: md.Name, Namespace: md.Namespace, OwnerRef: ownerReferenceFor(md), Spec: &md.Spec.Observability,
	})
	monitor.SetName(shadowChildName(run))
	labels := monitor.GetLabels()
	labels[shadowRunLabel] = run
	monitor.SetLabels(labels)
	monitor.Object[gatewayFieldSpec] = map[string]any{
		"selector": map[string]any{"matchLabels": map[string]any{naming.LabelComponent: shadowComponent, shadowRunLabel: run}},
		"endpoints": []any{map[string]any{
			gatewayFieldPort: naming.PortNameMetrics, "interval": "5s", "scrapeTimeout": "3s", "honorLabels": true,
		}},
	}
	return r.applyOwnedOptionalChild(ctx, md, monitor)
}

func (r *ModelDeploymentReconciler) readShadowEvidence(ctx context.Context, md *inferencev1alpha1.ModelDeployment,
	spec *inferencev1alpha1.ShadowEvaluationSpec, in canary.Input,
) inferencev1alpha1.QualityGateResult {
	checkCtx, cancel := context.WithTimeout(ctx, md.Spec.Rollout.Canary.Analysis.ResolvedTimeout().Duration)
	defer cancel()
	return analysis.EvaluateQuality(checkCtx, r.providerFor(md), &spec.QualityGate, analysis.QueryContext{
		Namespace: md.Namespace, ModelDeployment: md.Name, CandidateRevision: in.State.Revision, EvaluationRun: in.Route.ShadowRun,
	}, in.Now, in.State.AvailableSince)
}

func preserveShadowEvidence(prior *inferencev1alpha1.CanaryGatewayStatus,
	current *inferencev1alpha1.ShadowEvaluationStatus, result *inferencev1alpha1.QualityGateResult,
) *inferencev1alpha1.ShadowEvaluationStatus {
	if prior != nil && prior.Shadow != nil {
		if current == nil {
			current = prior.Shadow.DeepCopy()
		} else if current.Run != "" && current.Run == prior.Shadow.Run {
			current.Result = prior.Shadow.Result.DeepCopy()
		}
	}
	if current != nil && result != nil {
		current.Result = result
	}
	return current
}

func (r *ModelDeploymentReconciler) planShadowRoute(spec *inferencev1alpha1.ShadowEvaluationSpec,
	prior *inferencev1alpha1.CanaryGatewayStatus, status *inferencev1alpha1.ShadowEvaluationStatus,
	mirror *shadowMirror, route gatewayRouteObservation, res *rollout,
) {
	if spec == nil || !res.Active {
		return
	}
	if res.Output.State.Step == 0 {
		if status == nil || res.Output.Action == canary.ActionStart {
			status = shadowStatus("", "CandidateNotReady", "Waiting for the zero-weight candidate")
		}
		res.Gateway.Shadow = status
		res.ShadowMirror = mirror
		if status.Reason != "ShadowActive" {
			res.Output.Message = status.Message
		}
		return
	}

	// Withdraw the mirror at zero weight. Start a bounded drain only after
	// the filterless route is acknowledged. The deadline survives restarts.
	if status == nil {
		return
	}
	res.Gateway.Shadow = status
	if status.Reason == shadowReasonComplete {
		return
	}
	status.Ready = false
	status.Reason = "ShadowDraining"
	status.Message = "Waiting for the mirror to drain before sending live traffic to the candidate"
	res.Gateway.Weight = 0
	res.Output.Message = status.Message
	res.ShadowCleanup = false
	if prior == nil || prior.Weight != 0 || !route.Acknowledged || route.Mirror {
		status.DrainUntil = nil
		return
	}
	if status.DrainUntil == nil {
		status.DrainUntil = ptr.To(metav1.NewTime(r.now().Add(spec.ResolvedTimeout())))
		return
	}
	if !r.now().Before(status.DrainUntil.Time) {
		status.Reason = shadowReasonComplete
		status.Message = "Shadow evaluation passed and the mirror drained"
		status.DrainUntil = nil
		res.ShadowCleanup = true
		// Keep zero through this pass. The next pass can change weight after
		// the evaluator has been retired and this transition is durable.
	}
}

// Retire obsolete run children only after their route has been withdrawn.
func (r *ModelDeploymentReconciler) retireShadowChildren(ctx context.Context, md *inferencev1alpha1.ModelDeployment, keep string) error {
	selector := client.MatchingLabels{naming.LabelModelDeployment: md.Name}
	options := []client.ListOption{client.InNamespace(md.Namespace), selector, client.HasLabels{shadowRunLabel}}
	var deployments appsv1.DeploymentList
	if err := r.reader().List(ctx, &deployments, options...); err != nil {
		return err
	}
	var services corev1.ServiceList
	if err := r.reader().List(ctx, &services, options...); err != nil {
		return err
	}
	runs := make(map[string]bool)
	for i := range deployments.Items {
		if err := r.deleteShadowChild(ctx, md, &deployments.Items[i], keep, runs); err != nil {
			return err
		}
	}
	for i := range services.Items {
		if err := r.deleteShadowChild(ctx, md, &services.Items[i], keep, runs); err != nil {
			return err
		}
	}
	for run := range runs {
		if err := r.deleteObservabilityChild(ctx, md, observability.ServiceMonitorGVK, shadowChildName(run)); err != nil {
			return err
		}
	}
	return nil
}

func (r *ModelDeploymentReconciler) deleteShadowChild(ctx context.Context, md *inferencev1alpha1.ModelDeployment,
	child client.Object, keep string, runs map[string]bool,
) error {
	run := child.GetLabels()[shadowRunLabel]
	if run == "" || run == keep || !metav1.IsControlledBy(child, md) {
		return nil
	}
	runs[run] = true
	uid := child.GetUID()
	return client.IgnoreNotFound(r.Delete(ctx, child, client.Preconditions{UID: &uid}))
}
