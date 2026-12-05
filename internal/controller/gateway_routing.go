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
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

// The optional APIs are polled to repair drift, including on installations
// where the Gateway CRDs are installed after the controller starts.
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;create;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways;gatewayclasses,verbs=get

const (
	gatewayKindService = "Service"
	gatewayFieldType   = "type"
	gatewayFieldPort   = "port"
	gatewayFieldName   = "name"
	gatewayGroup       = "gateway.networking.k8s.io"
	gatewayFieldGroup  = "group"
	gatewayFieldKind   = "kind"
	gatewayFieldSpec   = "spec"
)

var (
	gatewayVersion  = schema.GroupVersion{Group: gatewayGroup, Version: "v1"}
	httpRouteGVK    = gatewayVersion.WithKind("HTTPRoute")
	gatewayGVK      = gatewayVersion.WithKind("Gateway")
	gatewayClassGVK = gatewayVersion.WithKind("GatewayClass")
	gatewayVariants = []inferencev1alpha1.Variant{inferencev1alpha1.VariantPrimary, inferencev1alpha1.VariantCanary}
)

type gatewayRouteObservation struct {
	Ready          bool
	Acknowledged   bool
	Weight         int32
	Generation     int64
	UID            types.UID
	Reason         string
	Message        string
	Mirror         bool
	MirrorRejected bool
}

func gatewayRoutingEnabled(md *inferencev1alpha1.ModelDeployment) bool {
	return md.Spec.Rollout.Type == inferencev1alpha1.RolloutCanary && md.Spec.Rollout.Canary != nil &&
		md.Spec.Rollout.Canary.TrafficRouting.Mode == inferencev1alpha1.TrafficRoutingGatewayAPI
}

func gatewayParentRef(md *inferencev1alpha1.ModelDeployment) map[string]any {
	config := md.Spec.Rollout.Canary.TrafficRouting.GatewayAPI
	namespace := config.GatewayRef.Namespace
	if namespace == "" {
		namespace = md.Namespace
	}
	ref := map[string]any{
		gatewayFieldGroup: gatewayGroup, gatewayFieldKind: "Gateway", "namespace": namespace, gatewayFieldName: config.GatewayRef.Name,
	}
	if config.SectionName != "" {
		ref["sectionName"] = config.SectionName
	}
	return ref
}

func gatewayRoute(md *inferencev1alpha1.ModelDeployment, weight int32, mirror *shadowMirror) *unstructured.Unstructured {
	port := md.Spec.Serving.Port
	if port == 0 {
		port = naming.ServicePort
	}
	backend := func(name string, backendWeight int32) map[string]any {
		return map[string]any{
			gatewayFieldGroup: "", gatewayFieldKind: gatewayKindService, gatewayFieldName: name, gatewayFieldPort: int64(port), "weight": int64(backendWeight),
		}
	}
	backends := []any{
		backend(naming.PrimaryDeployment(md.Name), 100-weight),
		backend(naming.CanaryDeployment(md.Name), weight),
	}
	rules := []any{map[string]any{
		"matches":     []any{map[string]any{"path": map[string]any{gatewayFieldType: "PathPrefix", "value": "/"}}},
		"backendRefs": backends,
	}}
	if mirror != nil && weight == 0 {
		rules = append(rules, map[string]any{
			"matches": []any{map[string]any{"method": "POST", "path": map[string]any{
				gatewayFieldType: "Exact", "value": "/v1/chat/completions",
			}}},
			"backendRefs": backends,
			"filters": []any{map[string]any{gatewayFieldType: "RequestMirror", "requestMirror": map[string]any{
				"percent": int64(mirror.percent),
				"backendRef": map[string]any{
					gatewayFieldGroup: "", gatewayFieldKind: gatewayKindService, gatewayFieldName: mirror.name, gatewayFieldPort: int64(shadowHTTPPort),
				},
			}}},
		})
	}
	if useActivator(md) {
		// The cold queue owns the wait deadline. A short Gateway request
		// timeout would disconnect queued clients or truncate a live stream.
		for _, rule := range rules {
			rule.(map[string]any)["timeouts"] = map[string]any{"request": "0s"}
		}
	}
	spec := map[string]any{
		"parentRefs": []any{gatewayParentRef(md)},
		"rules":      rules,
	}
	if hosts := md.Spec.Rollout.Canary.TrafficRouting.GatewayAPI.Hostnames; len(hosts) != 0 {
		values := make([]any, len(hosts))
		for i, host := range hosts {
			values[i] = host
		}
		spec["hostnames"] = values
	}
	route := &unstructured.Unstructured{Object: map[string]any{gatewayFieldSpec: spec}}
	route.SetGroupVersionKind(httpRouteGVK)
	route.SetNamespace(md.Namespace)
	route.SetName(naming.Service(md.Name))
	route.SetLabels(naming.CommonLabels(md.Name))
	route.SetOwnerReferences([]metav1.OwnerReference{ownerReferenceFor(md)})
	return route
}

func gatewayBackendService(md *inferencev1alpha1.ModelDeployment, variant inferencev1alpha1.Variant) *corev1ac.ServiceApplyConfiguration {
	service := buildDirectService(md).WithName(naming.DeploymentFor(md.Name, variant))
	if useActivator(md) {
		return activationPublicService(md, service, variant)
	}
	service.Spec.Selector = naming.VariantServiceSelector(md.Name, variant)
	return service
}

func (r *ModelDeploymentReconciler) reconcileGatewayRoute(
	ctx context.Context, md *inferencev1alpha1.ModelDeployment, weight int32, mirror *shadowMirror,
) error {
	present, err := r.hasGatewayAPI(ctx)
	if err != nil || !present {
		return err
	}
	if err := r.reconcileGatewayBackendServices(ctx, md); err != nil {
		return err
	}
	route := gatewayRoute(md, weight, mirror)
	if mirror != nil && weight == 0 {
		return r.applyMirrorRoute(ctx, md, route)
	}
	if err := r.applyOwnedOptionalChild(ctx, md, route); err != nil {
		return fmt.Errorf("applying HTTPRoute %s: %w", route.GetName(), err)
	}
	return nil
}

func (r *ModelDeploymentReconciler) reconcileGatewayBackendServices(ctx context.Context, md *inferencev1alpha1.ModelDeployment) error {
	for _, variant := range gatewayVariants {
		desired, renderErr := applyConfigFrom[unstructured.Unstructured](gatewayBackendService(md, variant))
		if renderErr != nil {
			return renderErr
		}
		if applyErr := r.applyOwnedOptionalChild(ctx, md, desired); applyErr != nil {
			return fmt.Errorf("applying Gateway backend Service %s: %w", desired.GetName(), applyErr)
		}
	}
	return nil
}

// Use strict field validation so an older CRD cannot silently prune percent and
// turn a sample into a mirror of every request.
func (r *ModelDeploymentReconciler) applyMirrorRoute(ctx context.Context, md *inferencev1alpha1.ModelDeployment,
	route *unstructured.Unstructured,
) error {
	live, err := r.getRoutingObject(ctx, httpRouteGVK, route.GetNamespace(), route.GetName())
	if err != nil {
		return err
	}
	if live == nil || !metav1.IsControlledBy(live, md) {
		return fmt.Errorf("the base HTTPRoute must exist and belong to the ModelDeployment before mirroring")
	}
	route.SetResourceVersion(live.GetResourceVersion())
	body, err := json.Marshal(route)
	if err != nil {
		return err
	}
	return r.Patch(ctx, live, client.RawPatch(types.ApplyPatchType, body),
		client.FieldOwner(naming.FieldManager), client.ForceOwnership, client.FieldValidation(metav1.FieldValidationStrict))
}

func (r *ModelDeploymentReconciler) hasGatewayAPI(ctx context.Context) (bool, error) {
	if r.Discovery == nil {
		return true, nil
	}
	for _, kind := range []schema.GroupVersionKind{httpRouteGVK, gatewayGVK, gatewayClassGVK} {
		present, err := r.Discovery.Has(ctx, kind)
		if err != nil {
			return false, fmt.Errorf("discovering optional %s API: %w", kind.Kind, err)
		}
		if !present {
			return false, nil
		}
	}
	return true, nil
}

// observeGatewayRoute reports a weight only after checking the live spec and
// current-generation conditions. An accepted old weight is useful status,
// while the desired weight needs its own acknowledgement to gate any analysis.
func (r *ModelDeploymentReconciler) observeGatewayRoute(
	ctx context.Context, md *inferencev1alpha1.ModelDeployment, weight int32, mirror *shadowMirror,
) (obs gatewayRouteObservation, err error) {
	obs.Reason = "GatewayRoutePending"
	obs.Message = "Waiting for the HTTPRoute"
	present, err := r.hasGatewayAPI(ctx)
	if err != nil {
		return obs, err
	}
	if !present {
		obs.Reason = "GatewayAPIMissing"
		obs.Message = "The cluster does not serve Gateway API v1 HTTPRoute, Gateway and GatewayClass"
		return obs, nil
	}
	route, err := r.getRoutingObject(ctx, httpRouteGVK, md.Namespace, naming.Service(md.Name))
	if err != nil || route == nil {
		return obs, err
	}
	if !metav1.IsControlledBy(route, md) {
		obs.Reason = "GatewayRouteOwnershipConflict"
		obs.Message = "The HTTPRoute name is in use by an object this ModelDeployment does not own"
		return obs, nil
	}
	obs.Generation, obs.UID = route.GetGeneration(), route.GetUID()
	if !route.GetDeletionTimestamp().IsZero() {
		obs.Message = "Waiting for the terminating HTTPRoute to be replaced"
		return obs, nil
	}
	liveWeight, matches := gatewayRouteWeight(md, route, nil)
	if !matches && mirror != nil {
		liveWeight, matches = gatewayRouteWeight(md, route, mirror)
		obs.Mirror = matches
	}
	if !matches {
		obs.Message = "Waiting for the configured HTTPRoute spec"
		return obs, nil
	}
	for _, variant := range gatewayVariants {
		ready, err := r.gatewayBackendReady(ctx, md, variant)
		if err != nil || !ready {
			obs.Message = "Waiting for the configured Gateway backend Service for " + string(variant)
			return obs, err
		}
	}

	parent := gatewayParentRef(md)
	gateway, err := r.getRoutingObject(ctx, gatewayGVK, parent["namespace"].(string), parent[gatewayFieldName].(string))
	if err != nil {
		return obs, err
	}
	if gateway == nil || !gateway.GetDeletionTimestamp().IsZero() {
		obs.Message = "Waiting for the referenced Gateway"
		return obs, nil
	}
	className, _, _ := unstructured.NestedString(gateway.Object, gatewayFieldSpec, "gatewayClassName")
	class, err := r.getRoutingObject(ctx, gatewayClassGVK, "", className)
	if err != nil {
		return obs, err
	}
	if class == nil || !class.GetDeletionTimestamp().IsZero() {
		obs.Message = "Waiting for the referenced GatewayClass"
		return obs, nil
	}
	controller, _, _ := unstructured.NestedString(class.Object, gatewayFieldSpec, "controllerName")
	if message := routeParentAcknowledged(route, parent, controller); message != "" {
		obs.Message = message
		obs.MirrorRejected = obs.Mirror && routeParentRejected(route, parent, controller)
		return obs, nil
	}
	config := md.Spec.Rollout.Canary.TrafficRouting.GatewayAPI
	if message := gatewayProgrammed(gateway, config.SectionName, config.Hostnames); message != "" {
		obs.Message = message
		return obs, nil
	}

	obs.Acknowledged, obs.Weight = true, liveWeight
	obs.Ready = liveWeight == weight
	if obs.Ready {
		obs.Reason = "GatewayRouteAcknowledged"
		obs.Message = "The Gateway acknowledged the current HTTPRoute generation"
	} else {
		obs.Message = "The Gateway acknowledged the previous weight"
	}
	return obs, nil
}

// Check for backend selector or port drift before trusting active routing.
// Resolving a Service reference alone does not verify which Pods it selects.
func (r *ModelDeploymentReconciler) gatewayBackendReady(
	ctx context.Context, md *inferencev1alpha1.ModelDeployment, variant inferencev1alpha1.Variant,
) (bool, error) {
	desired := gatewayBackendService(md, variant).Spec
	service := &corev1.Service{}
	name := naming.DeploymentFor(md.Name, variant)
	err := r.reader().Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: name}, service)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading Gateway backend Service %s: %w", name, err)
	}
	if !metav1.IsControlledBy(service, md) || !service.DeletionTimestamp.IsZero() ||
		service.Spec.Type != corev1.ServiceTypeClusterIP || service.Spec.ClusterIP == corev1.ClusterIPNone ||
		!maps.Equal(service.Spec.Selector, desired.Selector) || len(service.Spec.Ports) != 1 {
		return false, nil
	}
	port, want := service.Spec.Ports[0], desired.Ports[0]
	return port.Port == *want.Port && port.TargetPort == *want.TargetPort && port.Protocol == *want.Protocol &&
		port.Name == *want.Name && port.AppProtocol == nil, nil
}

func (r *ModelDeploymentReconciler) getRoutingObject(
	ctx context.Context, gvk schema.GroupVersionKind, namespace, name string,
) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	err := r.reader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, obj)
	if meta.IsNoMatchError(err) {
		r.invalidateMissingOptionalKind(gvk, err)
		return nil, nil
	}
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s %s/%s: %w", gvk.Kind, namespace, name, err)
	}
	return obj, nil
}

func gatewayRouteWeight(md *inferencev1alpha1.ModelDeployment, route *unstructured.Unstructured, mirror *shadowMirror) (int32, bool) {
	rules := routingObjects(route.Object, gatewayFieldSpec, "rules")
	if len(rules) == 0 {
		return 0, false
	}
	backends := routingObjects(rules[0], "backendRefs")
	if len(backends) != 2 {
		return 0, false
	}
	weight, _, _ := unstructured.NestedInt64(backends[1], "weight")
	if weight < 0 || weight > 100 {
		return 0, false
	}
	// Match the entire managed spec, including backends and matches, before
	// trusting an acknowledgement for a route modified by another actor.
	return int32(weight), reflect.DeepEqual(route.Object[gatewayFieldSpec], gatewayRoute(md, int32(weight), mirror).Object[gatewayFieldSpec])
}

func routeParentRejected(route *unstructured.Unstructured, parent map[string]any, controller string) bool {
	for _, status := range routingObjects(route.Object, "status", "parents") {
		ref, _, _ := unstructured.NestedMap(status, "parentRef")
		if controller == "" || status["controllerName"] != controller || !routingParentMatches(ref, parent, route.GetNamespace()) {
			continue
		}
		for _, condition := range routingObjects(status, "conditions") {
			generation, _, _ := unstructured.NestedInt64(condition, "observedGeneration")
			if generation == route.GetGeneration() && condition["status"] == "False" &&
				(condition[gatewayFieldType] == "Accepted" || condition[gatewayFieldType] == "ResolvedRefs") {
				return true
			}
		}
	}
	return false
}

func routeParentAcknowledged(route *unstructured.Unstructured, parent map[string]any, controller string) string {
	for _, status := range routingObjects(route.Object, "status", "parents") {
		if controller == "" || status["controllerName"] != controller {
			continue
		}
		ref, _, _ := unstructured.NestedMap(status, "parentRef")
		if !routingParentMatches(ref, parent, route.GetNamespace()) {
			continue
		}
		return routingConditionsReady(status, route.GetGeneration(), "HTTPRoute parent", "Accepted", "ResolvedRefs")
	}
	return "Waiting for HTTPRoute status from the referenced Gateway controller and listener"
}

func routingParentMatches(ref, want map[string]any, defaultNamespace string) bool {
	if ref == nil || ref[gatewayFieldPort] != nil {
		return false
	}
	// Controllers can omit defaulted ParentReference members in status.
	for key, value := range map[string]string{gatewayFieldGroup: gatewayGroup, gatewayFieldKind: "Gateway", "namespace": defaultNamespace} {
		if ref[key] == nil {
			ref[key] = value
		}
	}
	return reflect.DeepEqual(ref, want)
}

func gatewayProgrammed(gateway *unstructured.Unstructured, section string, hosts []string) string {
	if message := routingConditionsReady(gateway.Object["status"], gateway.GetGeneration(), "Gateway", "Accepted", "Programmed"); message != "" {
		return message
	}

	listenerStatuses := make(map[string]map[string]any)
	for _, status := range routingObjects(gateway.Object, "status", "listeners") {
		name, _, _ := unstructured.NestedString(status, gatewayFieldName)
		listenerStatuses[name] = status
	}
	matching := false
	for _, listener := range routingObjects(gateway.Object, gatewayFieldSpec, "listeners") {
		name, _, _ := unstructured.NestedString(listener, gatewayFieldName)
		if (section != "" && section != name) || !listenerCanServeHTTP(listener, hosts) {
			continue
		}
		matching = true
		if message := routingConditionsReady(listenerStatuses[name], gateway.GetGeneration(), "Gateway listener "+name,
			"Accepted", "ResolvedRefs", "Programmed"); message != "" {
			return message
		}
	}
	if !matching {
		return "Waiting for a matching HTTP or HTTPS Gateway listener"
	}
	return ""
}

func listenerCanServeHTTP(listener map[string]any, hosts []string) bool {
	protocol, _, _ := unstructured.NestedString(listener, "protocol")
	if protocol != "HTTP" && protocol != "HTTPS" {
		return false
	}
	hostname, _, _ := unstructured.NestedString(listener, "hostname")
	if hostname == "" || len(hosts) == 0 {
		return true
	}
	for _, host := range hosts {
		if hostname == host ||
			(strings.HasPrefix(hostname, "*.") && strings.HasSuffix(host, hostname[1:])) ||
			(strings.HasPrefix(host, "*.") && strings.HasSuffix(hostname, host[1:])) {
			return true
		}
	}
	return false
}

func routingConditionsReady(status any, generation int64, object string, required ...string) string {
	statusMap, _ := status.(map[string]any)
	conditions := routingObjects(statusMap, "conditions")
	for _, conditionType := range required {
		ready := false
		for _, condition := range conditions {
			actualGeneration, _, _ := unstructured.NestedInt64(condition, "observedGeneration")
			if condition[gatewayFieldType] != conditionType || actualGeneration != generation || generation <= 0 {
				continue
			}
			ready = condition["status"] == "True"
			if !ready {
				return fmt.Sprintf("%s %s is %s (%s)", object, conditionType, condition["status"], condition["reason"])
			}
			break
		}
		if !ready {
			return "Waiting for current " + object + " " + conditionType + " status"
		}
	}
	return ""
}

func routingObjects(obj map[string]any, fields ...string) []map[string]any {
	list, _, _ := unstructured.NestedSlice(obj, fields...)
	result := make([]map[string]any, 0, len(list))
	for _, entry := range list {
		if item, ok := entry.(map[string]any); ok {
			result = append(result, item)
		}
	}
	return result
}

// removeGatewayRouting is called only for a resource transitioning out of
// Gateway mode. Wait for the route to disappear before removing its backends.
func (r *ModelDeploymentReconciler) removeGatewayRouting(
	ctx context.Context, md *inferencev1alpha1.ModelDeployment,
) (bool, error) {
	gone, err := r.deleteGatewayChild(ctx, md, httpRouteGVK, naming.Service(md.Name))
	if err != nil || !gone {
		return false, err
	}
	serviceGVK := corev1.SchemeGroupVersion.WithKind(gatewayKindService)
	primaryGone, err := r.deleteGatewayChild(ctx, md, serviceGVK, naming.PrimaryDeployment(md.Name))
	if err != nil {
		return false, err
	}
	canaryGone, err := r.deleteGatewayChild(ctx, md, serviceGVK, naming.CanaryDeployment(md.Name))
	return primaryGone && canaryGone, err
}

func (r *ModelDeploymentReconciler) deleteGatewayChild(ctx context.Context, md *inferencev1alpha1.ModelDeployment,
	gvk schema.GroupVersionKind, name string,
) (bool, error) {
	obj, err := r.getRoutingObject(ctx, gvk, md.Namespace, name)
	if err != nil {
		return false, err
	}
	if obj == nil || !metav1.IsControlledBy(obj, md) {
		return true, nil
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return false, nil
	}
	uid, version := obj.GetUID(), obj.GetResourceVersion()
	err = r.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &version})
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return true, nil
	}
	return false, err
}
