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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// LeasePhase summarises where a ServerLease is in its lifecycle. Code decides on conditions and
// fields, not on the phase.
// +kubebuilder:validation:Enum=Pending;Allocating;Ready;Released;Expired;Failed
type LeasePhase string

const (
	// LeasePhasePending is a new lease that has not started allocating yet.
	LeasePhasePending LeasePhase = "Pending"
	// LeasePhaseAllocating is trying to allocate a GameServer from the template's Fleet.
	LeasePhaseAllocating LeasePhase = "Allocating"
	// LeasePhaseReady has an allocated GameServer, endpoint and credentials.
	LeasePhaseReady LeasePhase = "Ready"
	// LeasePhaseReleased was deleted by the consumer; its GameServer is gone.
	LeasePhaseReleased LeasePhase = "Released"
	// LeasePhaseExpired ran past status.expiresAt; its GameServer is gone.
	LeasePhaseExpired LeasePhase = "Expired"
	// LeasePhaseFailed got no GameServer within spec.allocationDeadlineSeconds.
	LeasePhaseFailed LeasePhase = "Failed"
)

// Condition types set on a ServerLease.
const (
	// ServerLeaseConditionAllocated is True once a GameServer is allocated to the lease.
	ServerLeaseConditionAllocated = "Allocated"
	// ServerLeaseConditionReady is True once endpoint and credentials Secret are in place.
	ServerLeaseConditionReady = "Ready"
)

// LeaseEndpoint is the player-facing address of a leased server.
type LeaseEndpoint struct {
	// host is the IP of the GameServer's own LoadBalancer Service (MetalLB pool "gameserver"),
	// not the node IP from GameServer.status.address.
	// +kubebuilder:validation:MaxLength=253
	// +required
	Host string `json:"host"`

	// port is the game port (UDP) and RCON port (TCP).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +required
	Port int32 `json:"port"`

	// tvPort is the CSTV port (UDP).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	TVPort int32 `json:"tvPort,omitempty"`
}

// LabelValue is a Kubernetes label value. It is a named type so that the schema can bound its
// length (CEL over unbounded map values exceeds the cost budget).
// +kubebuilder:validation:MaxLength=63
// +kubebuilder:validation:Pattern=`^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?$`
type LabelValue string

// ServerLeaseSpec defines the desired state of ServerLease.
// +kubebuilder:validation:XValidation:rule="has(self.labels) == has(oldSelf.labels) && (!has(self.labels) || self.labels == oldSelf.labels)",message="labels are immutable"
type ServerLeaseSpec struct {
	// templateRef is the name of the ServerTemplate (same namespace) to allocate from. Immutable.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="templateRef is immutable"
	// +required
	TemplateRef string `json:"templateRef"`

	// idempotencyKey is the Idempotency-Key of the REST request that created the lease. The lease
	// name is derived from it (see LeaseNameForIdempotencyKey). Printable ASCII. Immutable.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[ -~]+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="idempotencyKey is immutable"
	// +required
	IdempotencyKey string `json:"idempotencyKey"`

	// ttlSeconds is the lease lifetime, counted from status.allocatedAt. Renew raises it (it can
	// never shrink) and the reconciler recomputes status.expiresAt. The REST API fills in the
	// template's defaultTTLSeconds when a request names none. The template's maxTTLSeconds is
	// enforced by the REST API and the reconciler, not by this schema (CEL cannot read the
	// ServerTemplate).
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:validation:Maximum=604800
	// +kubebuilder:validation:XValidation:rule="self >= oldSelf",message="ttlSeconds can only be increased"
	// +required
	TTLSeconds int32 `json:"ttlSeconds"`

	// allocationDeadlineSeconds is how long the lease may wait for a free server before it goes
	// Failed.
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=3600
	// +kubebuilder:default=300
	// +optional
	AllocationDeadlineSeconds *int32 `json:"allocationDeadlineSeconds,omitempty"`

	// labels are copied onto the allocated GameServer. Keys and values must be valid Kubernetes
	// label keys and values. Keys under spawnpoint.sxcs.de, agones.dev, kubernetes.io and k8s.io
	// are reserved. At most 32 entries. Immutable.
	// +kubebuilder:validation:MaxProperties=32
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.size() <= 317 && k.indexOf('/') <= 253 && k.matches('^([a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$'))",message="labels keys must be valid Kubernetes label keys"
	// +kubebuilder:validation:XValidation:rule="self.all(k, !k.matches('^([^/]*[.])?(spawnpoint[.]sxcs[.]de|agones[.]dev|kubernetes[.]io|k8s[.]io)/'))",message="labels keys must not use the reserved prefixes spawnpoint.sxcs.de, agones.dev, kubernetes.io or k8s.io"
	// +optional
	Labels map[string]LabelValue `json:"labels,omitempty"`
}

// ServerLeaseStatus defines the observed state of ServerLease.
type ServerLeaseStatus struct {
	// phase summarises the lease lifecycle.
	// +optional
	Phase LeasePhase `json:"phase,omitempty"`

	// gameServerName is the Agones GameServer allocated to this lease.
	// +optional
	GameServerName string `json:"gameServerName,omitempty"`

	// build is the GameBuild the allocated GameServer runs.
	// +optional
	Build string `json:"build,omitempty"`

	// endpoint is where players and TMT2 reach the server.
	// +optional
	Endpoint *LeaseEndpoint `json:"endpoint,omitempty"`

	// credentialsRef is the name of the Secret (same namespace) holding the server's RCON and
	// server passwords. Credentials are never in the status itself.
	// +optional
	CredentialsRef string `json:"credentialsRef,omitempty"`

	// allocatedAt is when the GameServer was allocated.
	// +optional
	AllocatedAt *metav1.Time `json:"allocatedAt,omitempty"`

	// expiresAt is when the lease expires (allocatedAt plus spec.ttlSeconds, recomputed on renew).
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// finishedAt is when the lease reached a final phase (Released, Expired or Failed). The
	// controller deletes Expired and Failed leases once its --lease-retention has passed since then.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// notifiedPhase is the last phase whose webhook delivery is finished: acknowledged with a 2xx
	// answer, or given up after the controller's --webhook-give-up. While it differs from phase
	// (and webhooks are configured) the reconciler keeps retrying the webhook.
	// +optional
	NotifiedPhase LeasePhase `json:"notifiedPhase,omitempty"`

	// observedGeneration is the metadata.generation the status was computed from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// conditions represent the current state of the ServerLease. Known types: Allocated, Ready.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=sl
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Template",type=string,JSONPath=`.spec.templateRef`
// +kubebuilder:printcolumn:name="GameServer",type=string,JSONPath=`.status.gameServerName`
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=`.status.endpoint.host`
// +kubebuilder:printcolumn:name="Build",type=string,JSONPath=`.status.build`,priority=1
// Expires is a string, not a date: kubectl renders a future date as <invalid>.
// +kubebuilder:printcolumn:name="Expires",type=string,JSONPath=`.status.expiresAt`,description="status.expiresAt (RFC 3339, UTC)"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="ServerLease name must be at most 63 characters (used as label value on the GameServer)"

// ServerLease is one server assigned to a consumer (e.g. a match) for a limited time.
type ServerLease struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ServerLease
	// +required
	Spec ServerLeaseSpec `json:"spec"`

	// status defines the observed state of ServerLease
	// +optional
	Status ServerLeaseStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ServerLeaseList contains a list of ServerLease
type ServerLeaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ServerLease `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ServerLease{}, &ServerLeaseList{})
		return nil
	})
}
