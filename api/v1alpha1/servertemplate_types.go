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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// BuildPolicy decides how a ServerTemplate switches to a new GameBuild.
// +kubebuilder:validation:Enum=auto;manual
type BuildPolicy string

const (
	// BuildPolicyAuto switches status.activeBuild to the newest Verified GameBuild automatically.
	BuildPolicyAuto BuildPolicy = "auto"
	// BuildPolicyManual switches only after POST /v1/builds/{name}/promote.
	BuildPolicyManual BuildPolicy = "manual"
)

// SteamTokenPolicy decides whether the servers of a template need a Steam game server login token
// (GSLT) from the token pool (spec §5.1, §9).
// +kubebuilder:validation:Enum=required;disabled
type SteamTokenPolicy string

const (
	// SteamTokenRequired adds the token-claim init container: no server starts without a GSLT.
	SteamTokenRequired SteamTokenPolicy = "required"
	// SteamTokenDisabled starts servers without a GSLT (LAN operation, Steam outage).
	SteamTokenDisabled SteamTokenPolicy = "disabled"
)

// Condition types set on a ServerTemplate.
const (
	// ServerTemplateConditionReady is True when the Fleet matches the template and the active build.
	ServerTemplateConditionReady = "Ready"
	// ServerTemplateConditionBuildSelected is True when status.activeBuild is the build the
	// buildPolicy asks for (auto: newest Verified build, manual: promotedBuild).
	ServerTemplateConditionBuildSelected = "BuildSelected"
	// ServerTemplateConditionPoolExhausted is True when a GameServer Service got no IP from the
	// MetalLB pool "gameserver".
	ServerTemplateConditionPoolExhausted = "PoolExhausted"
)

// ServerResources are the CPU and memory of the CS2 container. Requests equal limits (Guaranteed
// QoS).
type ServerResources struct {
	// cpu is the CPU request and limit. Must be a whole, positive number of CPUs, because the
	// static CPU manager pins whole cores and fractional limits cause CFS throttling.
	// +kubebuilder:validation:XValidation:rule="isQuantity(string(self)) && quantity(string(self)).isInteger() && quantity(string(self)).isGreaterThan(quantity('0'))",message="cpu must be a positive whole number of CPUs"
	// +required
	CPU resource.Quantity `json:"cpu"`

	// memory is the memory request and limit.
	// +kubebuilder:validation:XValidation:rule="isQuantity(string(self)) && quantity(string(self)).isGreaterThan(quantity('0'))",message="memory must be positive"
	// +required
	Memory resource.Quantity `json:"memory"`
}

// ServerTemplateSpec defines the desired state of ServerTemplate.
// +kubebuilder:validation:XValidation:rule="!has(self.defaultTTLSeconds) || !has(self.maxTTLSeconds) || self.defaultTTLSeconds <= self.maxTTLSeconds",message="defaultTTLSeconds must not exceed maxTTLSeconds"
// +kubebuilder:validation:XValidation:rule="!has(self.minReplicas) || self.minReplicas == 0 || ((has(self.bufferSize) ? self.bufferSize : 2) > 0 && self.minReplicas >= (has(self.bufferSize) ? self.bufferSize : 2))",message="minReplicas above 0 needs bufferSize above 0 and must be at least bufferSize"
type ServerTemplateSpec struct {
	// game is the game the servers run.
	// +required
	Game Game `json:"game"`

	// buildPolicy decides how the template switches builds: "auto" follows the newest Verified
	// GameBuild, "manual" waits for an explicit promote.
	// +kubebuilder:default=auto
	// +optional
	BuildPolicy BuildPolicy `json:"buildPolicy,omitempty"`

	// promotedBuild is the GameBuild to run when buildPolicy is "manual" (set by
	// POST /v1/builds/{name}/promote). The template reconciler switches status.activeBuild to it.
	// Ignored with buildPolicy "auto".
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +optional
	PromotedBuild string `json:"promotedBuild,omitempty"`

	// bufferSize is the number of Ready (unallocated) servers kept in the Fleet on top of the
	// allocated ones.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=2
	// +optional
	BufferSize *int32 `json:"bufferSize,omitempty"`

	// minReplicas is the fewest servers the Fleet holds, Ready and allocated together (the
	// FleetAutoscaler's minReplicas): that many are started ahead, and bufferSize only adds
	// servers once allocated + bufferSize exceeds it. With minReplicas N and bufferSize 1, N servers
	// wait for a round of matches and one more starts per lease beyond them. 0 (default): bufferSize
	// alone. Above 0 it needs bufferSize above 0 and at least bufferSize (Agones).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	MinReplicas *int32 `json:"minReplicas,omitempty"`

	// defaultTTLSeconds is the lease TTL used when a lease request does not name one.
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:validation:Maximum=604800
	// +kubebuilder:default=7200
	// +optional
	DefaultTTLSeconds *int32 `json:"defaultTTLSeconds,omitempty"`

	// maxTTLSeconds is the upper bound for a lease TTL, on create and on renew. The REST API and
	// the lease reconciler enforce it, because CEL cannot read the template from a lease.
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:validation:Maximum=604800
	// +kubebuilder:default=21600
	// +optional
	MaxTTLSeconds *int32 `json:"maxTTLSeconds,omitempty"`

	// cpuClass adds the nodeSelector spawnpoint.sxcs.de/cpu-class=<cpuClass>. Empty means any
	// gameserver node. Must be a valid label value.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?$`
	// +optional
	CPUClass string `json:"cpuClass,omitempty"`

	// resources are the CPU and memory of the CS2 container (Guaranteed QoS, whole CPUs).
	// +required
	Resources ServerResources `json:"resources"`

	// configBundleURL is passed to the CS2 container as CS2_CFG_URL. Empty means none. Must be an
	// absolute http or https URL.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="self == '' || (isURL(self) && url(self).getScheme() in ['http', 'https'] && url(self).getHost() != '')",message="configBundleURL must be an absolute http or https URL"
	// +optional
	ConfigBundleURL string `json:"configBundleURL,omitempty"`

	// env is extra environment for the CS2 container. Keys must be valid environment variable
	// names (letters, digits, underscore, not starting with a digit). Variables the controller
	// manages (SRCDS_TOKEN, CS2_RCONPW, CS2_CFG_URL, CS2_SKIP_UPDATE) cannot be set here.
	// +kubebuilder:validation:MaxProperties=64
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.size() <= 128 && k.matches('^[A-Za-z_][A-Za-z0-9_]*$'))",message="env keys must be environment variable names of at most 128 characters"
	// +kubebuilder:validation:XValidation:rule="self.all(k, !(k in ['SRCDS_TOKEN', 'CS2_RCONPW', 'CS2_CFG_URL', 'CS2_SKIP_UPDATE']))",message="env must not set SRCDS_TOKEN, CS2_RCONPW, CS2_CFG_URL or CS2_SKIP_UPDATE"
	// +kubebuilder:validation:XValidation:rule="self.all(k, self[k].size() <= 4096)",message="env values must be at most 4096 characters"
	// +optional
	Env map[string]string `json:"env,omitempty"`

	// steamToken decides whether every server claims a GSLT from the token pool before it starts
	// ("required") or starts without one ("disabled", LAN operation). Empty means the controller's
	// default (flag --steam-token).
	// +optional
	SteamToken SteamTokenPolicy `json:"steamToken,omitempty"`
}

// ServerTemplateStatus defines the observed state of ServerTemplate.
type ServerTemplateStatus struct {
	// activeBuild is the name of the GameBuild the Fleet currently runs.
	// +optional
	ActiveBuild string `json:"activeBuild,omitempty"`

	// fleetRef is the name of the Agones Fleet managed for this template.
	// +optional
	FleetRef string `json:"fleetRef,omitempty"`

	// readyReplicas is the number of Ready (allocatable) GameServers in the Fleet.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// allocatedReplicas is the number of Allocated GameServers in the Fleet.
	// +optional
	AllocatedReplicas int32 `json:"allocatedReplicas,omitempty"`

	// observedGeneration is the metadata.generation the status was computed from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// conditions represent the current state of the ServerTemplate. Known types: Ready,
	// BuildSelected, PoolExhausted.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=stpl
// +kubebuilder:printcolumn:name="Game",type=string,JSONPath=`.spec.game`
// +kubebuilder:printcolumn:name="Build",type=string,JSONPath=`.status.activeBuild`
// +kubebuilder:printcolumn:name="Policy",type=string,JSONPath=`.spec.buildPolicy`,priority=1
// +kubebuilder:printcolumn:name="Buffer",type=integer,JSONPath=`.spec.bufferSize`
// +kubebuilder:printcolumn:name="Min",type=integer,JSONPath=`.spec.minReplicas`,priority=1
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Allocated",type=integer,JSONPath=`.status.allocatedReplicas`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="ServerTemplate name must be at most 63 characters (used as Fleet name and label value)"

// ServerTemplate is a server variant. Each template owns exactly one Agones Fleet.
type ServerTemplate struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ServerTemplate
	// +required
	Spec ServerTemplateSpec `json:"spec"`

	// status defines the observed state of ServerTemplate
	// +optional
	Status ServerTemplateStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ServerTemplateList contains a list of ServerTemplate
type ServerTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ServerTemplate `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ServerTemplate{}, &ServerTemplateList{})
		return nil
	})
}
