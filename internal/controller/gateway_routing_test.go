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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inferencev1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/discovery"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

const (
	testGatewayNamespace  = "platform"
	testGatewaySection    = "https"
	testGatewayController = "example.com/gateway-controller"
	testGatewayHostname   = "models.example.com"
	testFieldConditions   = "conditions"
	testFieldName         = "name"
	testFieldNamespace    = "namespace"
)

func testGatewayModelDeployment() *inferencev1alpha1.ModelDeployment {
	return &inferencev1alpha1.ModelDeployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "models", Name: "model", UID: "model-uid"},
		Spec: inferencev1alpha1.ModelDeploymentSpec{
			Rollout: inferencev1alpha1.RolloutSpec{
				Type: inferencev1alpha1.RolloutCanary,
				Canary: &inferencev1alpha1.CanarySpec{TrafficRouting: inferencev1alpha1.TrafficRoutingSpec{
					Mode: inferencev1alpha1.TrafficRoutingGatewayAPI,
					GatewayAPI: &inferencev1alpha1.GatewayAPIRoutingSpec{
						GatewayRef:  inferencev1alpha1.GatewayReference{Namespace: testGatewayNamespace, Name: "eg"},
						SectionName: testGatewaySection,
						Hostnames:   []string{testGatewayHostname},
					},
				}},
			},
		},
	}
}

func gatewayTestConditions(generation int64, types ...string) []any {
	conditions := make([]any, 0, len(types))
	for _, conditionType := range types {
		conditions = append(conditions, map[string]any{
			gatewayFieldType: conditionType, "status": "True", "observedGeneration": generation,
		})
	}
	return conditions
}

func gatewayTestObjects(md *inferencev1alpha1.ModelDeployment, weight int32) (
	route, gateway, class *unstructured.Unstructured, parent, listenerStatus map[string]any,
) {
	route = gatewayRoute(md, weight, nil)
	route.SetGeneration(7)
	route.SetUID("route-uid")
	parent = map[string]any{
		"controllerName":    testGatewayController,
		"parentRef":         gatewayParentRef(md),
		testFieldConditions: gatewayTestConditions(7, "Accepted", "ResolvedRefs"),
	}
	route.Object["status"] = map[string]any{"parents": []any{parent}}
	listenerStatus = map[string]any{
		testFieldName: testGatewaySection, testFieldConditions: gatewayTestConditions(3, "Accepted", "ResolvedRefs", "Programmed"),
	}
	gateway = &unstructured.Unstructured{Object: map[string]any{
		gatewayFieldSpec: map[string]any{
			"gatewayClassName": "eg",
			"listeners": []any{map[string]any{
				testFieldName: testGatewaySection, "protocol": "HTTPS", "hostname": "*.example.com",
			}},
		},
		"status": map[string]any{
			testFieldConditions: gatewayTestConditions(3, "Accepted", "Programmed"),
			"listeners":         []any{listenerStatus},
		},
	}}
	gateway.SetGroupVersionKind(gatewayGVK)
	gateway.SetNamespace(testGatewayNamespace)
	gateway.SetName("eg")
	gateway.SetGeneration(3)
	class = &unstructured.Unstructured{Object: map[string]any{
		gatewayFieldSpec: map[string]any{"controllerName": testGatewayController},
	}}
	class.SetGroupVersionKind(gatewayClassGVK)
	class.SetName("eg")
	return route, gateway, class, parent, listenerStatus
}

func TestObserveGatewayRoute(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(*unstructured.Unstructured, map[string]any, map[string]any)
		live      int32
		wantReady bool
		wantAck   bool
		badPort   bool
	}{
		{name: "current generation and selected listener", live: 50, wantReady: true, wantAck: true},
		{name: "previous rung remains acknowledged", live: 25, wantAck: true},
		{name: "stale route status", live: 50, mutate: func(route *unstructured.Unstructured, _, _ map[string]any) {
			route.SetGeneration(8)
		}},
		{name: "route was replaced", live: 50, mutate: func(route *unstructured.Unstructured, _, _ map[string]any) {
			route.SetOwnerReferences(nil)
		}},
		{name: "gateway reference mismatch", live: 50, mutate: func(_ *unstructured.Unstructured, parent, _ map[string]any) {
			parent["parentRef"] = map[string]any{testFieldName: "eg", testFieldNamespace: testGatewayNamespace, "sectionName": "http"}
		}},
		{name: "gateway controller mismatch", live: 50, mutate: func(_ *unstructured.Unstructured, parent, _ map[string]any) {
			parent["controllerName"] = "example.com/other-controller"
		}},
		{name: "unresolved backend", live: 50, mutate: func(_ *unstructured.Unstructured, parent, _ map[string]any) {
			conditions := gatewayTestConditions(7, "Accepted", "ResolvedRefs")
			conditions[1].(map[string]any)["status"] = "False"
			parent[testFieldConditions] = conditions
		}},
		{name: "stale listener status", live: 50, mutate: func(_ *unstructured.Unstructured, _, listener map[string]any) {
			listener[testFieldConditions] = gatewayTestConditions(2, "Accepted", "ResolvedRefs", "Programmed")
		}},
		{name: "route match drift", live: 50, mutate: func(route *unstructured.Unstructured, _, _ map[string]any) {
			route.Object[gatewayFieldSpec].(map[string]any)["hostnames"] = []any{"foreign.example.com"}
		}},
		{name: "backend drift", live: 50, badPort: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			md := testGatewayModelDeployment()
			route, gateway, class, parent, listener := gatewayTestObjects(md, tt.live)
			if tt.mutate != nil {
				tt.mutate(route, parent, listener)
			}
			primary, err := applyConfigFrom[corev1.Service](gatewayBackendService(md, inferencev1alpha1.VariantPrimary))
			if err != nil {
				t.Fatal(err)
			}
			canary, err := applyConfigFrom[corev1.Service](gatewayBackendService(md, inferencev1alpha1.VariantCanary))
			if err != nil {
				t.Fatal(err)
			}
			if tt.badPort {
				canary.Spec.Ports[0].Port++
			}
			r := ModelDeploymentReconciler{
				Client: fake.NewClientBuilder().WithObjects(route, gateway, class, primary, canary).Build(),
			}
			obs, err := r.observeGatewayRoute(t.Context(), md, 50, nil)
			if err != nil || obs.Ready != tt.wantReady || obs.Acknowledged != tt.wantAck {
				t.Fatalf("unexpected observation %+v, error %v", obs, err)
			}
			if tt.wantAck && (obs.Weight != tt.live || obs.UID != route.GetUID() || obs.Generation != route.GetGeneration()) {
				t.Fatalf("acknowledgement for the wrong route or weight: %+v", obs)
			}
		})
	}
}

func TestOptionalGatewayAPIAndBackends(t *testing.T) {
	ctx := t.Context()
	md := testGatewayModelDeployment()
	r := ModelDeploymentReconciler{
		Client:    fake.NewClientBuilder().Build(),
		Discovery: &discovery.Static{},
	}
	if err := r.reconcileGatewayRoute(ctx, md, 50, nil); err != nil {
		t.Fatal(err)
	}
	obs, err := r.observeGatewayRoute(ctx, md, 50, nil)
	if err != nil || obs.Ready || obs.Reason != "GatewayAPIMissing" {
		t.Fatalf("missing Gateway APIs should produce a pending observation: %+v, %v", obs, err)
	}

	r.Discovery = nil
	if err := r.reconcileGatewayRoute(ctx, md, 50, nil); err != nil {
		t.Fatal(err)
	}
	for _, variant := range []inferencev1alpha1.Variant{inferencev1alpha1.VariantPrimary, inferencev1alpha1.VariantCanary} {
		service := &corev1.Service{}
		key := client.ObjectKey{Namespace: md.Namespace, Name: naming.DeploymentFor(md.Name, variant)}
		if err := r.Get(ctx, key, service); err != nil {
			t.Fatal(err)
		}
		if !metav1.IsControlledBy(service, md) || service.Spec.Selector[naming.LabelVariant] != string(variant) ||
			service.Spec.Type != corev1.ServiceTypeClusterIP || len(service.Spec.Ports) != 1 {
			t.Fatalf("unexpected variant Service: %+v", service)
		}
	}
	route, err := r.getRoutingObject(ctx, httpRouteGVK, md.Namespace, naming.Service(md.Name))
	if err != nil || route == nil {
		t.Fatalf("could not read the applied HTTPRoute: %v", err)
	}
	if weight, matches := gatewayRouteWeight(md, route, nil); !matches || weight != 50 || !metav1.IsControlledBy(route, md) {
		t.Fatalf("unexpected managed route: %v", route)
	}
}

func TestGatewayRoutingPreservesUnownedRoute(t *testing.T) {
	md := testGatewayModelDeployment()
	foreign := gatewayRoute(md, 25, nil)
	foreign.SetOwnerReferences(nil)
	r := ModelDeploymentReconciler{Client: fake.NewClientBuilder().WithObjects(foreign).Build()}
	if err := r.reconcileGatewayRoute(t.Context(), md, 50, nil); err == nil || !strings.Contains(err.Error(), "not owned") {
		t.Fatalf("applying a route over a foreign object returned %v", err)
	}
	// First removal requests deletion of the owned Services. A subsequent pass
	// confirms deletion while leaving the unowned HTTPRoute intact.
	ctx := context.Background()
	if _, err := r.removeGatewayRouting(ctx, md); err != nil {
		t.Fatal(err)
	}
	if done, err := r.removeGatewayRouting(ctx, md); !done || err != nil {
		t.Fatalf("routing removal done = %v, error %v", done, err)
	}
	route, err := r.getRoutingObject(ctx, httpRouteGVK, md.Namespace, foreign.GetName())
	if err != nil || route == nil {
		t.Fatalf("foreign route should remain intact: route = %v, error = %v", route, err)
	}
}
