package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/activation"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/naming"
)

const activationTestEpoch = "one"

func TestActivationTransitionsAreDurableAndFailWarm(t *testing.T) {
	t.Parallel()
	now := time.Unix(10000, 0)
	in := activationInput{
		now: now, ready: true,
		spec:   &v1alpha1.ActivationSpec{IdleTimeout: ptr.To(metav1.Duration{Duration: 2 * time.Second})},
		demand: &activation.Demand{Epoch: activationTestEpoch, Open: true, IdleSince: now.Add(-3 * time.Second).UnixMilli(), IdleMillis: 3000},
	}
	active, op := nextActivation(&v1alpha1.ActivationStatus{Phase: v1alpha1.ActivationActive}, in)
	if op != operationDrain || active.Phase != v1alpha1.ActivationActive {
		t.Fatal("the idle window should request an atomic drain before changing replica intent")
	}
	active.Phase = v1alpha1.ActivationDraining
	in.demand.Open = false
	in.demand.IdleMillis = 1
	if next, _ := nextActivation(&active, in); next.Phase == v1alpha1.ActivationDormant {
		t.Fatal("traffic canceled after drain acknowledgement must reset the idle window")
	}
	in.demand.IdleMillis = 3000
	dormant, op := nextActivation(&active, in)
	if op != "" || dormant.Phase != v1alpha1.ActivationDormant {
		t.Fatal("the acknowledged closed gate should allow sleeping")
	}
	in.demand.Pending = 1
	starting, op := nextActivation(&dormant, in)
	if op != "" || starting.Phase != v1alpha1.ActivationStarting || starting.ReadyBy == nil {
		t.Fatal("wake intent must be persisted before an open operation")
	}
	if _, op = nextActivation(&starting, in); op != operationOpen {
		t.Fatal("the ready backend should admit queued requests")
	}
	in.demand = nil
	held, op := nextActivation(&active, in)
	if held.Phase == v1alpha1.ActivationDormant || op == operationDrain {
		t.Fatal("stale demand must not scale to zero")
	}
}

func TestActivationStartsDormantWithoutDemandAndPreservesExistingCapacity(t *testing.T) {
	t.Parallel()
	in := activationInput{
		now: time.Unix(10000, 0), spec: &v1alpha1.ActivationSpec{},
		demand: &activation.Demand{Epoch: activationTestEpoch},
	}
	if state, op := nextActivation(nil, in); state.Phase != v1alpha1.ActivationDormant || op != "" {
		t.Fatal("a new deployment should wait for demand before allocating model capacity")
	}
	in.serving = true
	if state, _ := nextActivation(nil, in); state.Phase != v1alpha1.ActivationStarting {
		t.Fatal("enabling activation must keep existing capacity up through the routing change")
	}
}

func TestActivationKeepsTheServingFloorDuringRollout(t *testing.T) {
	t.Parallel()
	now := time.Unix(10000, 0)
	next, op := nextActivation(&v1alpha1.ActivationStatus{Phase: v1alpha1.ActivationActive}, activationInput{
		now: now, pinned: true, ready: true, spec: &v1alpha1.ActivationSpec{},
		demand: &activation.Demand{Epoch: activationTestEpoch, Open: true, IdleSince: now.Add(-time.Hour).UnixMilli(), IdleMillis: 3600000},
	})
	if next.Phase != v1alpha1.ActivationActive || op != "" || next.Reason != "RolloutFloor" {
		t.Fatal("an idle canary must keep its serving floor")
	}
}

func TestActivationRoutesThroughTheSameGateAndKeepsTheAwakeBudget(t *testing.T) {
	t.Parallel()
	md := testGatewayModelDeployment()
	md.Spec.Replicas = ptr.To(int32(3))
	md.Spec.Serving.Activation = &v1alpha1.ActivationSpec{}
	md.Status.Activation = &v1alpha1.ActivationStatus{RoutingReady: true, Phase: v1alpha1.ActivationDormant}
	primary := buildService(md)
	canary := gatewayBackendService(md, v1alpha1.VariantCanary)
	if replicasFor(md) != 0 || *md.Spec.Replicas != 3 ||
		primary.Spec.Selector["llmcp.io/activation"] == "" ||
		primary.Spec.Selector["llmcp.io/activation"] != canary.Spec.Selector["llmcp.io/activation"] ||
		canary.Spec.Ports[0].TargetPort.StrVal == naming.PortNameHTTP {
		t.Fatal("the public and candidate Services should use the same gate and preserve the configured awake capacity")
	}
}
