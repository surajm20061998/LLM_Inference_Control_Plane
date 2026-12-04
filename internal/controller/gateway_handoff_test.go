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

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

const (
	handoffRouteUID     = "handoff-route"
	handoffPrimaryRev   = "handoff-stable"
	handoffCandidateRev = "handoff-candidate"
)

func gatewayHandoffDeployment(revision string, replicas int32) *appsv1.Deployment {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Generation: 1},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(replicas)},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1, Replicas: replicas, UpdatedReplicas: replicas,
			ReadyReplicas: replicas, AvailableReplicas: replicas,
		},
	}
	dep.Spec.Template.Labels = map[string]string{naming.LabelRevision: revision}
	return dep
}

func TestGatewayHandoffShiftsCapacityBeforeTraffic(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		toCandidate               bool
		startPrimary, startCanary int32
		startWeight               int32
		wantWeight                int32
	}{
		{name: "promote to candidate", toCandidate: true, startPrimary: 3, startCanary: 1, startWeight: 75, wantWeight: 100},
		{name: "rebuild primary", startPrimary: 0, startCanary: 4, startWeight: 100, wantWeight: 0},
		{name: "restore stable", startPrimary: 3, startCanary: 1, startWeight: 75, wantWeight: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			gw := &v1alpha1.CanaryGatewayStatus{
				Config: &v1alpha1.GatewayAPIRoutingSpec{}, RouteUID: handoffRouteUID, RouteGeneration: 1,
				Weight: tc.startWeight, TotalReplicas: 4, PrimaryReplicas: tc.startPrimary, CanaryReplicas: tc.startCanary,
			}
			plan := rollout{PrimaryRevision: handoffPrimaryRev, CanaryRevision: handoffCandidateRev}
			for range 50 {
				previous := gw.DeepCopy()
				primary := gatewayHandoffDeployment(plan.PrimaryRevision, gw.PrimaryReplicas)
				candidate := gatewayHandoffDeployment(plan.CanaryRevision, gw.CanaryReplicas)
				route := gatewayRouteObservation{UID: handoffRouteUID, Generation: gw.RouteGeneration, Weight: gw.Weight, Ready: true}
				podCount := gw.PrimaryReplicas + gw.CanaryReplicas
				done, changed := advanceGatewayHandoff(now, gw, tc.toCandidate, primary, candidate, plan, route, podCount)
				if gw.PrimaryReplicas+gw.CanaryReplicas > 5 {
					t.Fatalf("handoff exceeded replica budget: %#v", gw)
				}
				if gw.Weight != previous.Weight {
					if !changed || gw.DrainUntil != nil ||
						gw.PrimaryReplicas != previous.PrimaryReplicas || gw.CanaryReplicas != previous.CanaryReplicas {
						t.Fatalf("route change must be staged separately from resizing: %#v", gw)
					}
					if gw.Weight == 100 && gw.CanaryReplicas != 4 || gw.Weight == 0 && gw.PrimaryReplicas != 4 {
						t.Fatalf("sent full traffic before destination reached capacity: %#v", gw)
					}
					gw.RouteGeneration++
				}
				if gw.PrimaryReplicas < previous.PrimaryReplicas || gw.CanaryReplicas < previous.CanaryReplicas {
					if previous.DrainUntil == nil || now.Before(previous.DrainUntil.Time) {
						t.Fatalf("source scaled down before drain: %#v", gw)
					}
				}
				if done {
					if gw.Weight != tc.wantWeight || gw.PrimaryReplicas+gw.CanaryReplicas != 4 {
						t.Fatalf("unexpected completed handoff: %#v", gw)
					}
					return
				}
				now = now.Add(5 * time.Second)
				// Resume each step from status-shaped data, as a restarted
				// manager would after restoring its API client.
				gw = gw.DeepCopy()
			}
			t.Fatal("handoff did not complete")
		})
	}
}

func TestGatewayHandoffWaitsForReadinessAndNewAcknowledgement(t *testing.T) {
	now := time.Unix(1000, 0)
	gw := &v1alpha1.CanaryGatewayStatus{
		Config: &v1alpha1.GatewayAPIRoutingSpec{}, RouteUID: handoffRouteUID, RouteGeneration: 1,
		Weight: 75, TotalReplicas: 4, PrimaryReplicas: 4, CanaryReplicas: 1,
	}
	plan := rollout{PrimaryRevision: handoffPrimaryRev, CanaryRevision: handoffCandidateRev}
	primary := gatewayHandoffDeployment(plan.PrimaryRevision, 4)
	candidate := gatewayHandoffDeployment(plan.CanaryRevision, 1)
	primary.Status.AvailableReplicas = 3
	current := gatewayRouteObservation{UID: handoffRouteUID, Generation: 1, Weight: 75, Ready: true}

	if _, changed := advanceGatewayHandoff(now, gw, false, primary, candidate, plan, current, 5); changed {
		t.Fatal("shifted traffic before all restored primary replicas were available")
	}
	primary.Status.AvailableReplicas = 4
	if _, changed := advanceGatewayHandoff(now, gw, false, primary, candidate, plan, current, 5); !changed || gw.Weight != 0 {
		t.Fatal("did not stage routing to the ready primary")
	}
	current.Ready = false
	if _, changed := advanceGatewayHandoff(now, gw, false, primary, candidate, plan, current, 5); changed {
		t.Fatal("changed capacity before route acknowledgement")
	}
	current.Weight, current.Ready = 0, true
	if _, changed := advanceGatewayHandoff(now, gw, false, primary, candidate, plan, current, 5); !changed || gw.DrainUntil == nil {
		t.Fatal("did not persist the drain deadline")
	}
	current.UID = "replacement"
	if _, changed := advanceGatewayHandoff(now.Add(gatewayDrain), gw, false, primary, candidate, plan, current, 5); !changed ||
		gw.DrainUntil != nil || gw.CanaryReplicas != 1 {
		t.Fatal("route replacement reused the old drain evidence")
	}
}

func TestGatewayHandoffCountsTerminatingPodsAgainstSurge(t *testing.T) {
	now := time.Unix(1000, 0)
	gw := &v1alpha1.CanaryGatewayStatus{
		Config: &v1alpha1.GatewayAPIRoutingSpec{},
		Weight: 50, TotalReplicas: 4, PrimaryReplicas: 2, CanaryReplicas: 2,
	}
	plan := rollout{PrimaryRevision: handoffPrimaryRev, CanaryRevision: handoffCandidateRev}
	primary := gatewayHandoffDeployment(plan.PrimaryRevision, 2)
	candidate := gatewayHandoffDeployment(plan.CanaryRevision, 2)
	route := gatewayRouteObservation{UID: handoffRouteUID, Generation: 1, Weight: 50, Ready: true}
	// The Deployment status has converged at 2/2 but a fifth Pod still
	// exists. The spare slot becomes usable only once the Pod disappears.
	if _, changed := advanceGatewayHandoff(now, gw, true, primary, candidate, plan, route, 5); changed ||
		gw.CanaryReplicas != 2 {
		t.Fatal("allocated a slot while the outgoing Pod still existed")
	}
	if _, changed := advanceGatewayHandoff(now, gw, true, primary, candidate, plan, route, 4); !changed ||
		gw.CanaryReplicas != 3 {
		t.Fatal("did not reuse the freed slot for the candidate")
	}
}
