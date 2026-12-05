package v1alpha1

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ActivationSpec configures a per-ModelDeployment request activator.
type ActivationSpec struct {
	// Image supplies Dockerfile.activator. Pin an image digest in production.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Image string `json:"image"`

	// TokenSecretRef selects a same-namespace shared control credential.
	TokenSecretRef corev1.SecretKeySelector `json:"tokenSecretRef"`

	// IdleTimeout is how long fresh demand must remain empty before draining.
	// +optional
	// +kubebuilder:default="5m"
	IdleTimeout *metav1.Duration `json:"idleTimeout,omitempty"`

	// WaitTimeout bounds an individual cold request and the startup deadline.
	// +optional
	// +kubebuilder:default="90s"
	WaitTimeout *metav1.Duration `json:"waitTimeout,omitempty"`

	// MaxPending bounds the number of requests held while the gate is closed.
	// +optional
	// +kubebuilder:default=32
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=256
	MaxPending *int32 `json:"maxPending,omitempty"`

	// MaxRequestBytes bounds an individual request body.
	// +optional
	// +kubebuilder:default=262144
	// +kubebuilder:validation:Minimum=256
	// +kubebuilder:validation:Maximum=4194304
	MaxRequestBytes *int32 `json:"maxRequestBytes,omitempty"`

	// MaxBufferedBytes bounds all reserved request bodies combined.
	// +optional
	// +kubebuilder:default=4194304
	// +kubebuilder:validation:Minimum=256
	// +kubebuilder:validation:Maximum=16777216
	MaxBufferedBytes *int32 `json:"maxBufferedBytes,omitempty"`
}

// ResolvedIdleTimeout returns the no-demand window before draining.
func (a *ActivationSpec) ResolvedIdleTimeout() time.Duration {
	return durationOr(a.IdleTimeout, 5*time.Minute).Duration
}

// ResolvedWaitTimeout returns the cold request and readiness timeout.
func (a *ActivationSpec) ResolvedWaitTimeout() time.Duration {
	return durationOr(a.WaitTimeout, 90*time.Second).Duration
}

// ActivationPhase describes the operator's durable replica intent.
// +kubebuilder:validation:Enum=Dormant;Activating;Active;Draining
type ActivationPhase string

const (
	// ActivationDormant holds zero serving replicas while the listener accepts demand.
	ActivationDormant ActivationPhase = "Dormant"
	// ActivationStarting restores serving capacity while the request gate is closed.
	ActivationStarting ActivationPhase = "Activating"
	// ActivationActive admits requests through the warmed serving path.
	ActivationActive ActivationPhase = "Active"
	// ActivationDraining closes admission to upstreams before scaling to zero.
	ActivationDraining ActivationPhase = "Draining"
)

// ActivationStatus persists the lifecycle across controller restarts.
type ActivationStatus struct {
	Phase ActivationPhase `json:"phase"`
	// RoutingReady indicates that the client endpoints route through the activator.
	RoutingReady bool `json:"routingReady"`
	// Reason is the latest lifecycle or hold reason.
	Reason string `json:"reason"`
	// IdleSince records the beginning of uninterrupted empty demand.
	// +optional
	IdleSince *metav1.Time `json:"idleSince,omitempty"`
	// ReadyBy is the deadline for the current cold start.
	// +optional
	ReadyBy *metav1.Time `json:"readyBy,omitempty"`
	// Epoch binds the idle window to one activator process.
	// +optional
	Epoch string `json:"epoch,omitempty"`
}
