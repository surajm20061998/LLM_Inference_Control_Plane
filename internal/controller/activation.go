package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/activation"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

const (
	activationPoll          = 2 * time.Second
	demandFreshness         = 5 * time.Second
	operationOpen           = "open"
	operationDrain          = "drain"
	reasonDemandUnavailable = "DemandUnavailable"
)

var activationHTTPClient = &http.Client{
	Transport:     &http.Transport{MaxIdleConns: 32, IdleConnTimeout: 30 * time.Second},
	Timeout:       2 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
}

func validateActivation(spec *v1alpha1.ActivationSpec) error {
	if spec == nil {
		return nil
	}
	if strings.TrimSpace(spec.Image) == "" || spec.TokenSecretRef.Name == "" || spec.TokenSecretRef.Key == "" {
		return errors.New("serving.activation requires an image and a named control Secret key")
	}
	if n := spec.ResolvedIdleTimeout(); n < 2*time.Second || n > 24*time.Hour {
		return errors.New("activation idleTimeout must be within 2s and 24h")
	}
	if n := spec.ResolvedWaitTimeout(); n < time.Second || n > 10*time.Minute {
		return errors.New("activation waitTimeout must be within 1s and 10m")
	}
	if ptr.Deref(spec.MaxBufferedBytes, 4194304) < ptr.Deref(spec.MaxRequestBytes, 262144) {
		return errors.New("activation maxBufferedBytes must be at least maxRequestBytes")
	}
	return nil
}

// reconcileActivation persists replica intent before the serving planner acts
// on it. A restart can repeat the gate handshake without reopening a drain.
func (r *ModelDeploymentReconciler) reconcileActivation(ctx context.Context, md *v1alpha1.ModelDeployment,
	target string, primary, candidate *appsv1.Deployment,
) (bool, error) {
	spec, previous := md.Spec.Serving.Activation, md.Status.Activation
	if spec == nil {
		return r.disableActivation(ctx, md, primary)
	}
	demand, token, err := r.observeActivation(ctx, md)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("Could not observe activator demand", "error", err.Error())
	}
	hpa, hpaErr := r.externalScalerConflict(ctx, md)
	in := activationInput{
		now: r.now(), spec: spec, demand: demand,
		ready:    activationBackendReady(md, primary, candidate),
		conflict: hpa != "" || hpaErr != nil,
		pinned:   activationFloor(md, target, primary, candidate),
		serving:  desiredReplicas(primary) > 0 || readyReplicasFor(primary) > 0,
	}
	next, operation := nextActivation(previous, in)
	if operation != "" {
		result, callErr := r.activationRequest(ctx, md, token, operation, demand)
		if callErr == nil {
			in.demand = result
			if operation == operationDrain {
				next.Phase = v1alpha1.ActivationDraining
				next.Reason = "GateClosed"
			} else {
				next, _ = nextActivation(&next, in)
			}
		} else {
			next.Reason = "GateOperationPending"
		}
	}
	return r.persistActivation(ctx, md, &next)
}

func activationFloor(md *v1alpha1.ModelDeployment, target string, primary, candidate *appsv1.Deployment) bool {
	if candidate != nil || md.Status.Canary != nil && md.Status.Canary.Revision != "" {
		return true
	}
	if primary == nil {
		return false
	}
	revision := primary.Spec.Template.Labels[naming.LabelRevision]
	// A rejected target stays on the known good revision and can still sleep.
	return md.Status.Activation != nil && md.Status.Activation.Phase == v1alpha1.ActivationActive &&
		(revision != target && canaryFailedRevision(md) != target ||
			desiredReplicas(primary) > 0 && !deploymentReadyAt(primary, revision, desiredReplicas(primary)))
}

func activationBackendReady(md *v1alpha1.ModelDeployment, primary, candidate *appsv1.Deployment) bool {
	if gateway := savedGateway(md); gateway != nil && gateway.Weight == 100 && gateway.RouteReady {
		return desiredReplicas(candidate) > 0 && readyReplicasFor(candidate) > 0
	}
	return desiredReplicas(primary) > 0 && readyReplicasFor(primary) > 0
}

func (r *ModelDeploymentReconciler) disableActivation(ctx context.Context, md *v1alpha1.ModelDeployment,
	primary *appsv1.Deployment,
) (bool, error) {
	if md.Status.Activation == nil || readyReplicasFor(primary) == 0 {
		return false, nil
	}
	// Switch the serving Service back first. The remaining activator listeners
	// can drain pre-existing connections during their bounded termination.
	if err := r.Apply(ctx, buildDirectService(md), client.FieldOwner(naming.FieldManager), client.ForceOwnership); err != nil {
		return false, err
	}
	if requestedGateway(md) != nil || savedGateway(md) != nil {
		if err := r.reconcileGatewayBackendServices(ctx, md); err != nil {
			return false, err
		}
	}
	if err := r.retireActivationChildren(ctx, md); err != nil {
		return false, err
	}
	return r.persistActivation(ctx, md, nil)
}

func (r *ModelDeploymentReconciler) persistActivation(ctx context.Context, md *v1alpha1.ModelDeployment,
	next *v1alpha1.ActivationStatus,
) (bool, error) {
	if apiequality.Semantic.DeepEqual(md.Status.Activation, next) {
		return false, nil
	}
	md.Status.Activation = next
	if err := r.Status().Update(ctx, md); err != nil && !apierrors.IsConflict(err) {
		return false, err
	}
	return true, nil
}

func (r *ModelDeploymentReconciler) observeActivation(ctx context.Context, md *v1alpha1.ModelDeployment) (*activation.Demand, string, error) {
	if err := r.ensureActivationChildren(ctx, md); err != nil {
		return nil, "", err
	}
	ref := md.Spec.Serving.Activation.TokenSecretRef
	var secret corev1.Secret
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: ref.Name}, &secret); err != nil {
		return nil, "", errors.New("could not read the activation control Secret")
	}
	token := string(secret.Data[ref.Key])
	if len(token) < 32 || len(token) > 4096 || strings.ContainsAny(token, " \t\r\n") {
		return nil, "", errors.New("activation control Secret must contain a bearer token of at least 32 bytes")
	}
	sample, err := r.activationRequest(ctx, md, token, "demand", nil)
	return sample, token, err
}

func (r *ModelDeploymentReconciler) activationRequest(ctx context.Context, md *v1alpha1.ModelDeployment,
	token, operation string, expected *activation.Demand,
) (*activation.Demand, error) {
	method := http.MethodGet
	if expected != nil {
		method = http.MethodPost
	}
	endpoint := activationServiceURL(md, "", activationControlPort) + "/" + operation
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return nil, errors.New("invalid activation control endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if expected != nil {
		req.Header.Set("If-Match", expected.Epoch)
		req.Header.Set("X-LLMCP-Activity", strconv.FormatUint(expected.Activity, 10))
		if gateway := savedGateway(md); gateway != nil && gateway.Weight == 100 && gateway.RouteReady {
			req.Header.Set("X-LLMCP-Backend", "candidate")
		}
	}
	resp, err := activationHTTPClient.Do(req)
	if err != nil {
		return nil, errors.New("activation control endpoint unavailable")
	}
	defer resp.Body.Close() //nolint:errcheck // the control request has completed
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("activation control returned HTTP %d", resp.StatusCode)
	}
	var sample activation.Demand
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&sample); err != nil ||
		!validDemand(md, sample, r.now(), expected) {
		return nil, errors.New("activator returned stale or mismatched demand")
	}
	return &sample, nil
}

func validDemand(md *v1alpha1.ModelDeployment, sample activation.Demand, now time.Time, expected *activation.Demand) bool {
	age := now.Sub(time.UnixMilli(sample.Observed))
	return sample.Namespace == md.Namespace && sample.Name == md.Name && sample.UID == string(md.UID) &&
		len(sample.Epoch) == 32 && sample.Pending >= 0 && sample.InFlight >= 0 &&
		sample.IdleSince >= 0 && sample.IdleSince <= sample.Observed && sample.IdleMillis >= 0 &&
		age >= -demandFreshness && age <= demandFreshness &&
		(expected == nil || expected.Epoch == sample.Epoch)
}

type activationInput struct {
	now                     time.Time
	spec                    *v1alpha1.ActivationSpec
	demand                  *activation.Demand
	ready, pinned, conflict bool
	serving                 bool
}

func nextActivation(previous *v1alpha1.ActivationStatus, in activationInput) (v1alpha1.ActivationStatus, string) {
	status := v1alpha1.ActivationStatus{}
	if previous != nil {
		status = *previous.DeepCopy()
	}
	if status.Phase == "" {
		if in.serving || in.pinned || in.conflict {
			startActivation(&status, in)
		} else {
			status = dormant(status)
		}
	}
	sample := in.demand
	if sample == nil {
		if status.Phase == v1alpha1.ActivationDraining || status.Phase == v1alpha1.ActivationDormant && in.conflict {
			startActivation(&status, in)
		}
		status.IdleSince = nil
		status.Reason = reasonDemandUnavailable
		return status, ""
	}
	status.RoutingReady = true
	switch status.Phase {
	case v1alpha1.ActivationDormant:
		if !sample.Open && sample.Pending+sample.InFlight == 0 && !in.conflict {
			status.Reason = "Idle"
			return status, ""
		}
		startActivation(&status, in)
		return status, ""
	case v1alpha1.ActivationDraining:
		if !sample.Open && sample.Epoch == status.Epoch && sample.Pending+sample.InFlight == 0 &&
			sample.IdleMillis >= in.spec.ResolvedIdleTimeout().Milliseconds() && !in.pinned && !in.conflict {
			return dormant(status), ""
		}
		startActivation(&status, in)
		return status, ""
	}
	status.Epoch = sample.Epoch
	if !sample.Open {
		return closedActivation(status, in)
	}
	status.Phase, status.Reason = v1alpha1.ActivationActive, "Serving"
	status.ReadyBy, status.IdleSince = nil, nil
	switch {
	case in.conflict:
		status.Reason = "ExternalScalerConflict"
	case in.pinned:
		status.Reason = "RolloutFloor"
	case sample.Pending+sample.InFlight == 0 && sample.IdleSince > 0:
		idle := time.UnixMilli(sample.IdleSince)
		status.IdleSince = ptr.To(metav1.NewTime(idle))
		if sample.IdleMillis >= in.spec.ResolvedIdleTimeout().Milliseconds() {
			return status, operationDrain
		}
	}
	return status, ""
}

func closedActivation(status v1alpha1.ActivationStatus, in activationInput) (v1alpha1.ActivationStatus, string) {
	if status.Phase != v1alpha1.ActivationStarting {
		startActivation(&status, in)
	}
	if in.ready {
		return status, operationOpen
	}
	if status.ReadyBy != nil && !in.now.Before(status.ReadyBy.Time) {
		status.Reason = "StartupDeadlineExceeded"
		if in.demand.Pending+in.demand.InFlight == 0 && !in.pinned && !in.conflict {
			next := dormant(status)
			next.Reason = status.Reason
			return next, ""
		}
	}
	return status, ""
}

func startActivation(status *v1alpha1.ActivationStatus, in activationInput) {
	status.Phase = v1alpha1.ActivationStarting
	status.Reason = "WakingBackend"
	status.IdleSince = nil
	status.ReadyBy = ptr.To(metav1.NewTime(in.now.Add(in.spec.ResolvedWaitTimeout())))
}

func dormant(status v1alpha1.ActivationStatus) v1alpha1.ActivationStatus {
	status.Phase, status.Reason = v1alpha1.ActivationDormant, "Idle"
	status.IdleSince, status.ReadyBy = nil, nil
	return status
}
