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
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/canary"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

const (
	gatewayPoll = 2 * time.Second
	// After the Gateway acknowledges new weights, allow existing requests a
	// bounded interval to finish before scaling down the sending backend.
	gatewayDrain = 15 * time.Second

	promoteToCandidate  = "PromoteToCandidate"
	promoteToPrimary    = "PromoteToPrimary"
	rollbackToCandidate = "RollbackToCandidate"
	restorePrimary      = "RestorePrimary"
)

func savedGateway(md *v1alpha1.ModelDeployment) *v1alpha1.CanaryGatewayStatus {
	if md.Status.Canary == nil {
		return nil
	}
	return md.Status.Canary.Gateway
}

func requestedGateway(md *v1alpha1.ModelDeployment) *v1alpha1.GatewayAPIRoutingSpec {
	if !gatewayRoutingEnabled(md) {
		return nil
	}
	return md.Spec.Rollout.Canary.TrafficRouting.GatewayAPI
}

func gatewayOwner(md *v1alpha1.ModelDeployment, config *v1alpha1.GatewayAPIRoutingSpec) *v1alpha1.ModelDeployment {
	if apiequality.Semantic.DeepEqual(config, requestedGateway(md)) {
		return md
	}
	copy := md.DeepCopy()
	copy.Spec.Rollout.Type = v1alpha1.RolloutCanary
	if copy.Spec.Rollout.Canary == nil {
		copy.Spec.Rollout.Canary = &v1alpha1.CanarySpec{}
	}
	copy.Spec.Rollout.Canary.TrafficRouting = v1alpha1.TrafficRoutingSpec{
		Mode: v1alpha1.TrafficRoutingGatewayAPI, GatewayAPI: config,
	}
	return copy
}

type gatewayObservation struct {
	config *v1alpha1.GatewayAPIRoutingSpec
	prior  *v1alpha1.CanaryGatewayStatus
	route  gatewayRouteObservation
	shadow *v1alpha1.ShadowEvaluationStatus
	mirror *shadowMirror
}

func (r *ModelDeploymentReconciler) planServingRollout(
	ctx context.Context,
	md *v1alpha1.ModelDeployment,
	target string,
	primary, candidate *appsv1.Deployment,
) (rollout, error) {
	config := requestedGateway(md)
	prior := savedGateway(md)
	state := canaryStateFrom(md)
	inFlight := prior != nil && state.Revision != "" && prior.Config != nil
	if config == nil && !inFlight {
		return r.planRollout(ctx, md, target, primary, candidate, canary.RouteObservation{}), nil
	}

	desiredWeight := int32(0)
	configChanged := false
	if inFlight {
		configChanged = !apiequality.Semantic.DeepEqual(prior.Config, config)
		config = prior.Config
		desiredWeight = prior.Weight
	}
	routeMD := gatewayOwner(md, config)
	var shadow *v1alpha1.ShadowEvaluationStatus
	var mirror *shadowMirror
	if config.ShadowEvaluation != nil && !configChanged && inFlight && prior.Stage == "" &&
		state.Revision == target && state.Step == 0 && !annotationTrue(md, naming.AnnoAbort) {
		_, count := canary.RungReplicas(canaryPlan(md), replicasFor(md), 0)
		shadow, mirror = r.observeShadow(ctx, md, target, candidate, count)
	}
	route, err := r.observeGatewayRoute(ctx, routeMD, desiredWeight, mirror)
	if err != nil {
		return rollout{}, err
	}
	shadow, mirror = acknowledgeShadow(shadow, mirror, route)

	if inFlight && prior.Stage != "" {
		var pods corev1.PodList
		if err := r.reader().List(ctx, &pods, client.InNamespace(md.Namespace),
			client.MatchingLabels(naming.ServiceSelector(md.Name))); err != nil {
			return rollout{}, err
		}
		podCount := int32(len(pods.Items))
		res := r.planGatewayHandoff(md, target, primary, candidate, route, podCount, configChanged)
		res.ShadowCleanup = route.Acknowledged && prior.Shadow != nil
		res.Gateway.SurgeReplicas = max(0, podCount-res.Gateway.TotalReplicas)
		return res, nil
	}
	if inFlight && (state.Revision != target || configChanged) {
		out := canary.Output{State: state, Action: canary.ActionRollback,
			Reason: v1alpha1.ReasonCanaryAborted, Message: "Restoring stable traffic before applying the new rollout configuration"}
		return startGatewayHandoff(md, primary, candidate, config, route, rollout{Output: out}), nil
	}
	observed := gatewayObservation{config: config, prior: prior, route: route, shadow: shadow, mirror: mirror}
	return r.planGatewayCanary(ctx, md, target, primary, candidate, state, observed, inFlight), nil
}

func (r *ModelDeploymentReconciler) planGatewayCanary(ctx context.Context, md *v1alpha1.ModelDeployment,
	target string, primary, candidate *appsv1.Deployment, state canary.State, obs gatewayObservation, inFlight bool,
) rollout {
	config, prior, route := obs.config, obs.prior, obs.route
	plan := canaryPlan(md)
	weight := canary.RungWeight(plan, state.Step)
	stableCount, _ := canary.RungReplicas(plan, replicasFor(md), weight)
	gate := canary.RouteObservation{
		UID: string(route.UID), Generation: route.Generation,
		Ready: route.Ready && route.Weight == weight && deploymentReadyAt(primary, md.Status.LastGoodRevision, stableCount),
	}
	if config.ShadowEvaluation != nil && state.Step == 0 {
		gate.Ready = gate.Ready && obs.shadow != nil && obs.shadow.Ready
		if gate.Ready {
			gate.ShadowRun = obs.shadow.Run
		}
	}
	res := r.planRollout(ctx, md, target, primary, candidate, gate)
	shadow := preserveShadowEvidence(prior, obs.shadow, res.ShadowResult)
	if res.Output.Action == canary.ActionPromote || res.Output.Action == canary.ActionRollback {
		res = startGatewayHandoff(md, primary, candidate, config, route, res)
		res.Gateway.Shadow = shadow
		if shadow != nil {
			shadow.Ready = false
		}
		return res
	}
	if inFlight && res.Active && res.CanaryReplicas == 0 && desiredReplicas(candidate) > 0 {
		// A scale-down made the fixed split impossible. Restore stable
		// routing before removing the candidate, without rejecting its revision.
		res.Output.State = state
		res.Output.Action = canary.ActionRollback
		return startGatewayHandoff(md, primary, candidate, config, route, res)
	}

	weight = gatewayCanaryWeight(res, primary, candidate, route, inFlight)
	res.Gateway = &v1alpha1.CanaryGatewayStatus{
		Config: config, Weight: weight, TotalReplicas: replicasFor(md),
		PrimaryReplicas: res.PrimaryReplicas, CanaryReplicas: res.CanaryReplicas,
	}
	res.ShadowCleanup = route.Acknowledged && (config.ShadowEvaluation != nil || prior != nil && prior.Shadow != nil)
	r.planShadowRoute(config.ShadowEvaluation, prior, shadow, obs.mirror, route, &res)
	if res.Active && res.Gateway.Weight != res.Output.DesiredWeight {
		route.Ready = false
		route.Reason = "BackendsNotReady"
		route.Message = "Waiting for both planned variants before changing Gateway weight"
	}
	return gatewayStatus(res, primary, candidate, route)
}

func gatewayCanaryWeight(res rollout, primary, candidate *appsv1.Deployment, route gatewayRouteObservation, inFlight bool) int32 {
	if !res.Active || res.CanaryReplicas == 0 {
		return 0
	}
	if deploymentReadyAt(primary, res.PrimaryRevision, res.PrimaryReplicas) &&
		deploymentReadyAt(candidate, res.CanaryRevision, res.CanaryReplicas) {
		return res.Output.DesiredWeight
	}
	if inFlight && route.Acknowledged && readyReplicasFor(candidate) > 0 {
		return route.Weight
	}
	return 0
}

func gatewayStatus(res rollout, primary, candidate *appsv1.Deployment, route gatewayRouteObservation) rollout {
	gw := res.Gateway
	gw.RouteReady = route.Ready && route.Weight == gw.Weight
	gw.RouteUID = string(route.UID)
	gw.RouteGeneration = route.Generation
	gw.PrimaryReadyReplicas = readyReplicasFor(primary)
	gw.SurgeReplicas = max(0, observedReplicas(primary)+observedReplicas(candidate)-gw.TotalReplicas)
	res.Output.ReadyReplicas = readyReplicasFor(candidate)
	res.Output.RealizedWeight = 0
	if route.Acknowledged {
		res.Output.RealizedWeight = route.Weight
	}
	res.GatewayReason, res.GatewayMessage = route.Reason, route.Message
	if !gw.RouteReady && route.Ready {
		res.GatewayReason = "AwaitingRouteAcknowledgement"
		res.GatewayMessage = "Waiting for the Gateway to acknowledge the requested weight"
	}
	res.RequeueAfter = soonest(res.RequeueAfter, gatewayPoll)
	return res
}

func gatewayRouteApplicable(gw *v1alpha1.CanaryGatewayStatus, primary, candidate *appsv1.Deployment) bool {
	return gw != nil && (gw.Stage == "" ||
		((gw.Weight == 100 || readyReplicasFor(primary) > 0) && (gw.Weight == 0 || readyReplicasFor(candidate) > 0)))
}

func startGatewayHandoff(
	md *v1alpha1.ModelDeployment, primary, candidate *appsv1.Deployment, config *v1alpha1.GatewayAPIRoutingSpec,
	route gatewayRouteObservation, res rollout,
) rollout {
	primaryCount, candidateCount := desiredReplicas(primary), desiredReplicas(candidate)
	total := max(replicasFor(md), primaryCount+candidateCount)
	stage := promoteToCandidate
	if res.Output.Action == canary.ActionRollback {
		stage = restorePrimary
	}
	weight := int32(0)
	if route.Acknowledged {
		weight = route.Weight
	} else if prior := savedGateway(md); prior != nil {
		// Preserve the last requested split while waiting for acknowledgement.
		weight = prior.Weight
	}
	gw := &v1alpha1.CanaryGatewayStatus{
		Config: config, Stage: stage, TotalReplicas: total, Weight: weight,
		PrimaryReplicas: primaryCount, CanaryReplicas: candidateCount,
	}
	if prior := savedGateway(md); prior != nil {
		gw.Shadow = prior.Shadow.DeepCopy()
		if gw.Shadow != nil {
			gw.Shadow.Ready = false
		}
	}
	res.Gateway = gw
	res.PersistGatewayIntent = true
	return gatewayStatus(gatewayHandoffRollout(res, gw), primary, candidate, route)
}

func (r *ModelDeploymentReconciler) planGatewayHandoff(
	md *v1alpha1.ModelDeployment,
	target string,
	primary, candidate *appsv1.Deployment,
	route gatewayRouteObservation,
	podCount int32,
	configChanged bool,
) rollout {
	prior := savedGateway(md)
	gw := prior.DeepCopy()
	state := canaryStateFrom(md)
	out := canary.Output{State: state, Reason: v1alpha1.ReasonCanaryPromoted, Action: canary.ActionPromote}
	res := rollout{Output: out, Gateway: gw}

	if (gw.Stage == promoteToCandidate || gw.Stage == promoteToPrimary) &&
		(annotationTrue(md, naming.AnnoAbort) || target != state.Revision || configChanged) {
		if gw.Stage == promoteToPrimary {
			gw.Stage = rollbackToCandidate
		} else {
			gw.Stage = restorePrimary
		}
		gw.DrainUntil = nil
		if annotationTrue(md, naming.AnnoAbort) {
			res.Output.State.FailedRevision = state.Revision
			res.Output.Reason = v1alpha1.ReasonCanaryAborted
		}
		res.PersistGatewayIntent = true
		return gatewayStatus(gatewayHandoffRollout(res, gw), primary, candidate, route)
	}

	res = gatewayHandoffRollout(res, gw)
	now := r.now()
	toCandidate := gw.Stage == promoteToCandidate || gw.Stage == rollbackToCandidate
	done, changed := advanceGatewayHandoff(now, gw, toCandidate, primary, candidate, res, route, podCount)
	res.PersistGatewayIntent = changed
	if done && toCandidate {
		gw.Stage = promoteToPrimary
		if prior.Stage == rollbackToCandidate {
			gw.Stage = restorePrimary
		}
		gw.DrainUntil = nil
		res.PersistGatewayIntent = true
	} else if done {
		// Account for an upstream replica write only after the route and
		// the promoted/restored primary have completed the handoff.
		gw.TotalReplicas = replicasFor(md)
		gw.PrimaryReplicas = gw.TotalReplicas
		if deploymentReadyAt(primary, res.PrimaryRevision, gw.PrimaryReplicas) && candidate == nil {
			gw.Stage = ""
			gw.DrainUntil = nil
			res.Active = false
			res.Output = canary.Output{
				State: canary.State{FailedRevision: state.FailedRevision}, Action: canary.ActionNone,
			}
		}
	}
	return gatewayStatus(gatewayHandoffRollout(res, gw), primary, candidate, route)
}

func gatewayHandoffRollout(res rollout, gw *v1alpha1.CanaryGatewayStatus) rollout {
	res.PrimaryReplicas, res.CanaryReplicas = gw.PrimaryReplicas, gw.CanaryReplicas
	res.Output.Primary, res.Output.Canary = gw.PrimaryReplicas, gw.CanaryReplicas
	res.Output.DesiredWeight = gw.Weight
	if gw.Stage == "" {
		res.CanaryRevision = ""
		return res
	}
	st := &res.Output.State
	res.Active = true // Retain last-good history until the full handoff completes.
	res.PrimaryRevision = st.StableRevision
	res.CanaryRevision = st.Revision
	if gw.Stage == promoteToPrimary || gw.Stage == rollbackToCandidate {
		res.PrimaryRevision = st.Revision
	}
	if gw.Stage == restorePrimary || gw.Stage == rollbackToCandidate {
		res.RolledBack = true
		res.Output.Action = canary.ActionRollback
		st.Phase = canary.PhaseRollingBack
		if res.Output.Reason == v1alpha1.ReasonCanaryPromoted {
			res.Output.Reason = v1alpha1.ReasonCanaryRolledBack
		}
	} else {
		res.Output.Action = canary.ActionPromote
		st.Phase = canary.PhasePromoting
	}
	if res.Output.Message == "" {
		res.Output.Message = "Gateway capacity handoff: " + gw.Stage
	}
	return res
}

// advanceGatewayHandoff grows the destination, shifts traffic and waits for
// acknowledgement and drain, then shrinks the source. Each mutation is recorded
// in status before any Deployment or route is changed.
func advanceGatewayHandoff(
	now time.Time,
	gw *v1alpha1.CanaryGatewayStatus,
	toCandidate bool,
	primary, candidate *appsv1.Deployment,
	plan rollout,
	route gatewayRouteObservation,
	podCount int32,
) (done, changed bool) {
	if gw.DrainUntil != nil && (!route.Ready || gw.RouteUID != string(route.UID) || gw.RouteGeneration != route.Generation) {
		gw.DrainUntil = nil
		return false, true
	}
	dest, source := &gw.PrimaryReplicas, &gw.CanaryReplicas
	destDep, destRevision := primary, plan.PrimaryRevision
	if toCandidate {
		dest, source = source, dest
		destDep, destRevision = candidate, plan.CanaryRevision
	}
	if !deploymentSettledAt(primary, gw.PrimaryReplicas) || !deploymentSettledAt(candidate, gw.CanaryReplicas) {
		return false, false
	}
	surgeLimit := gw.Config.ResolvedHandoffSurgeReplicas()
	desired := int64(*dest) + int64(*source)
	budget := int64(gw.TotalReplicas) + int64(surgeLimit)
	growth := min(int64(gw.TotalReplicas-*dest), budget-desired)
	if growth > 0 {
		// Deployment status can acknowledge a lower replica count before the
		// old pods disappear. Verify live occupancy before using that slot.
		growth = min(growth, budget-int64(podCount))
		if growth <= 0 {
			return false, false
		}
		*dest += int32(growth)
		return false, true
	}
	if *dest == 0 || !deploymentReadyAt(destDep, destRevision, *dest) {
		return false, false
	}
	// Round toward the sending backend. At most the destination's ready
	// share of steady-state capacity receives traffic in this stage.
	destinationWeight := int32(int64(*dest) * 100 / int64(gw.TotalReplicas))
	weight := 100 - destinationWeight
	if toCandidate {
		weight = destinationWeight
	}
	if weight != gw.Weight {
		gw.Weight = weight
		gw.DrainUntil = nil
		return false, true
	}
	if !route.Ready || route.Weight != weight {
		return false, false
	}
	if *source == 0 && *dest == gw.TotalReplicas && podCount == gw.TotalReplicas &&
		gw.DrainUntil != nil && !now.Before(gw.DrainUntil.Time) {
		return true, false
	}
	if gw.DrainUntil == nil {
		gw.DrainUntil = ptr.To(metav1.NewTime(now.Add(gatewayDrain)))
		return false, true
	}
	if now.Before(gw.DrainUntil.Time) {
		return false, false
	}
	if remainder := max(0, gw.TotalReplicas-*dest); *source > remainder {
		*source = remainder
		return false, true
	}
	return false, false
}

func desiredReplicas(dep *appsv1.Deployment) int32 {
	if dep == nil {
		return 0
	}
	return ptr.Deref(dep.Spec.Replicas, 1)
}

func observedReplicas(dep *appsv1.Deployment) int32 {
	if dep == nil {
		return 0
	}
	return dep.Status.Replicas + ptr.Deref(dep.Status.TerminatingReplicas, 0)
}

func deploymentSettledAt(dep *appsv1.Deployment, count int32) bool {
	if dep == nil {
		return count == 0
	}
	return desiredReplicas(dep) == count && dep.Status.ObservedGeneration >= dep.Generation &&
		observedReplicas(dep) == count
}

func deploymentReadyAt(dep *appsv1.Deployment, revision string, count int32) bool {
	if count == 0 {
		return deploymentSettledAt(dep, 0)
	}
	return dep != nil && deploymentSettledAt(dep, count) && dep.Spec.Template.Labels[naming.LabelRevision] == revision &&
		dep.Status.UpdatedReplicas == count && dep.Status.ReadyReplicas == count && dep.Status.AvailableReplicas == count
}

func (r *ModelDeploymentReconciler) persistRolloutIntent(
	ctx context.Context, md *v1alpha1.ModelDeployment, plan rollout,
) error {
	next := md.DeepCopy()
	next.Status.Canary = canaryStatusFrom(plan.Output, plan.Round, md.Status.Canary)
	if next.Status.Canary != nil {
		next.Status.Canary.Gateway = plan.Gateway
	}
	next.Status.RolloutReports = upsertRolloutReport(md.Status.RolloutReports, plan.Report)
	next.Status.Phase = derivePhase(false, true, false, md.Status.LastGoodRevision, plan)
	if err := r.Status().Update(ctx, next); apierrors.IsConflict(err) {
		return errStalePlan
	} else if err != nil {
		return err
	}
	r.emitRolloutEvents(md, plan)
	return nil
}
