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

// SteamAccountPhase is a summary of where a SteamServerAccount is in the token pool. Controllers
// decide based on conditions and fields, not on the phase.
// +kubebuilder:validation:Enum=Free;Assigned;Expired;Failed
type SteamAccountPhase string

const (
	// SteamAccountPhaseFree means the account is in the pool and not assigned to any GameServer.
	SteamAccountPhaseFree SteamAccountPhase = "Free"
	// SteamAccountPhaseAssigned means the account is assigned to exactly one GameServer.
	SteamAccountPhaseAssigned SteamAccountPhase = "Assigned"
	// SteamAccountPhaseExpired means Steam reports the token as expired; it is waiting for renewal.
	SteamAccountPhaseExpired SteamAccountPhase = "Expired"
	// SteamAccountPhaseFailed means the account has no valid Steam counterpart or cannot be managed.
	SteamAccountPhaseFailed SteamAccountPhase = "Failed"
)

// Condition types set on SteamServerAccount.status.conditions.
const (
	// SteamAccountConditionTokenReady is True while the token Secret exists and holds a valid token.
	SteamAccountConditionTokenReady = "TokenReady"
	// SteamAccountConditionSynced is True while the account matches the one reported by the Steam Web API.
	SteamAccountConditionSynced = "Synced"
	// SteamAccountConditionSurplus is True while the account is above the pool's target size. Its
	// lastTransitionTime starts the wait before the account is deleted (spec §6.5).
	SteamAccountConditionSurplus = "Surplus"
)

const (
	// LabelSteamAppID is the Steam app ID label of a SteamServerAccount.
	LabelSteamAppID = "spawnpoint.sxcs.de/app-id"
	// LabelSteamAccount names the SteamServerAccount a token Secret belongs to.
	LabelSteamAccount = "spawnpoint.sxcs.de/steam-account"
	// SteamAccountFinalizer deletes the Steam account before its SteamServerAccount goes away.
	SteamAccountFinalizer = "spawnpoint.sxcs.de/steam-account"
	// SteamTokenSecretKey is the key of the token in the token Secret.
	SteamTokenSecretKey = "token"
	// SteamMemoPrefix starts the memo of every Steam account Spawnpoint manages; the namespace and
	// the SteamServerAccount name follow (spec §5.4).
	SteamMemoPrefix = "spawnpoint/"
)

// SteamAccountMemo is the memo of the Steam account of SteamServerAccount name in namespace.
func SteamAccountMemo(namespace, name string) string {
	return SteamMemoPrefix + namespace + "/" + name
}

// SteamTokenSecretName is the name of the token Secret of a SteamServerAccount.
func SteamTokenSecretName(account string) string {
	return account + "-token"
}

// SteamServerAccountSpec defines the desired state of SteamServerAccount.
type SteamServerAccountSpec struct {
	// appId is the Steam app ID the account is created for (730 for CS2).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="appId is immutable"
	// +required
	AppID int32 `json:"appId"`

	// memo is the memo stored on the Steam account, by convention "spawnpoint/<name>". Spawnpoint uses
	// it to recognise its own accounts when reconciling against the Steam Web API.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="memo is immutable"
	// +required
	Memo string `json:"memo"`
}

// SteamServerAccountStatus defines the observed state of SteamServerAccount.
// The game server login token (GSLT) is never part of this type; it lives only in the Secret
// referenced by tokenSecretRef.
type SteamServerAccountStatus struct {
	// observedGeneration is the generation of the spec the controller last acted on.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// phase is a summary of the account's state in the pool.
	// +optional
	Phase SteamAccountPhase `json:"phase,omitempty"`

	// steamId is the SteamID of the game server account.
	// +optional
	SteamID string `json:"steamId,omitempty"`

	// tokenSecretRef is the name of the Secret in the same namespace that holds the token.
	// +optional
	TokenSecretRef string `json:"tokenSecretRef,omitempty"`

	// assignedTo is the name of the GameServer the account is assigned to. Empty while Free.
	// +optional
	AssignedTo string `json:"assignedTo,omitempty"`

	// assignedAt is when the account was assigned to the GameServer.
	// +optional
	AssignedAt *metav1.Time `json:"assignedAt,omitempty"`

	// lastCheckedAt is when the account was last compared with the Steam Web API.
	// +optional
	LastCheckedAt *metav1.Time `json:"lastCheckedAt,omitempty"`

	// conditions represent the current state of the SteamServerAccount resource.
	// Each condition has a unique type and reflects the status of a specific aspect of the resource.
	// Types used: TokenReady, Synced.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ssa
// +kubebuilder:printcolumn:name="App",type=integer,JSONPath=`.spec.appId`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Assigned To",type=string,JSONPath=`.status.assignedTo`
// +kubebuilder:printcolumn:name="Steam ID",type=string,JSONPath=`.status.steamId`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// SteamServerAccount is one Steam game server account (GSLT) in the token pool.
// The token itself is never stored in this object, neither in spec nor in status; it lives only in
// the Secret that status.tokenSecretRef names.
type SteamServerAccount struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of SteamServerAccount
	// +required
	Spec SteamServerAccountSpec `json:"spec"`

	// status defines the observed state of SteamServerAccount
	// +optional
	Status SteamServerAccountStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// SteamServerAccountList contains a list of SteamServerAccount
type SteamServerAccountList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []SteamServerAccount `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &SteamServerAccount{}, &SteamServerAccountList{})
		return nil
	})
}
