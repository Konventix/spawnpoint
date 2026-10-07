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

// GameBuildPhase is a summary of where a GameBuild is in its lifecycle. Controllers decide based on
// conditions and fields, not on the phase.
// +kubebuilder:validation:Enum=Pending;Downloading;Snapshotting;Verifying;Verified;Failed
type GameBuildPhase string

const (
	// GameBuildPhasePending means the build was accepted but no work has started.
	GameBuildPhasePending GameBuildPhase = "Pending"
	// GameBuildPhaseDownloading means the build Job is downloading the game files.
	GameBuildPhaseDownloading GameBuildPhase = "Downloading"
	// GameBuildPhaseSnapshotting means a VolumeSnapshot of the base PVC is being taken.
	GameBuildPhaseSnapshotting GameBuildPhase = "Snapshotting"
	// GameBuildPhaseVerifying means a test GameServer started from the snapshot is being checked.
	GameBuildPhaseVerifying GameBuildPhase = "Verifying"
	// GameBuildPhaseVerified means the build is usable as a snapshot source.
	GameBuildPhaseVerified GameBuildPhase = "Verified"
	// GameBuildPhaseFailed means the build failed and will not be retried automatically.
	GameBuildPhaseFailed GameBuildPhase = "Failed"
)

// Condition types set on GameBuild.status.conditions.
const (
	// GameBuildConditionDownloaded is True once the build Job finished successfully.
	GameBuildConditionDownloaded = "Downloaded"
	// GameBuildConditionSnapshotReady is True once the VolumeSnapshot is readyToUse.
	GameBuildConditionSnapshotReady = "SnapshotReady"
	// GameBuildConditionVerified is True once the verification run passed.
	GameBuildConditionVerified = "Verified"
	// GameBuildConditionUpToDate is True while Steam accepts the build's reportedVersion
	// (ISteamApps/UpToDateCheck) and False once Steam requires a newer one (clients of the current
	// version cannot join). The controller's version check sets it on the templates' active builds
	// only, every --steam-version-check-interval (spec §6.4); without a check it is absent.
	GameBuildConditionUpToDate = "UpToDate"
)

// GameBuildName returns the conventional object name for a build, "<game>-<buildID>"
// (for example "cs2-12345678"). The version watcher uses it to create builds idempotently.
func GameBuildName(game Game, buildID string) string {
	return string(game) + "-" + buildID
}

// GameBuildSpec defines the desired state of GameBuild. A GameBuild describes exactly one Steam
// build, so the whole spec is immutable; to build something else, create a new GameBuild.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type GameBuildSpec struct {
	// game is the game this build belongs to.
	// +required
	Game Game `json:"game"`

	// steamAppId is the Steam app ID that is downloaded (730 for cs2).
	// +kubebuilder:validation:Minimum=1
	// +required
	SteamAppID int32 `json:"steamAppId"`

	// branch is the Steam beta branch the build was taken from.
	// +kubebuilder:default=public
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._-]*$`
	// +optional
	Branch string `json:"branch,omitempty"`

	// buildId is the Steam build ID as a decimal string.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=20
	// +kubebuilder:validation:Pattern=`^[0-9]+$`
	// +required
	BuildID string `json:"buildId"`
}

// GameBuildStatus defines the observed state of GameBuild.
type GameBuildStatus struct {
	// observedGeneration is the generation of the spec the controller last acted on.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// phase is a summary of the build lifecycle.
	// +optional
	Phase GameBuildPhase `json:"phase,omitempty"`

	// snapshotName is the name of the VolumeSnapshot holding the game files of this build.
	// +optional
	SnapshotName string `json:"snapshotName,omitempty"`

	// jobName is the name of the Job that downloads the build onto the base PVC.
	// +optional
	JobName string `json:"jobName,omitempty"`

	// reportedVersion is the output of the RCON "version" command in the verification run.
	// +optional
	ReportedVersion string `json:"reportedVersion,omitempty"`

	// startedAt is when the controller started working on the build.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// finishedAt is when the build reached Verified or Failed.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// notifiedPhase is the last phase (Verified or Failed) whose webhook delivery is finished:
	// acknowledged with a 2xx answer, or given up after the controller's --webhook-give-up. While it
	// differs from phase the controller keeps retrying the webhook.
	// +optional
	NotifiedPhase GameBuildPhase `json:"notifiedPhase,omitempty"`

	// conditions represent the current state of the GameBuild resource.
	// Each condition has a unique type and reflects the status of a specific aspect of the resource.
	// Types used: Downloaded, SnapshotReady, Verified, UpToDate.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=gb
// +kubebuilder:printcolumn:name="Game",type=string,JSONPath=`.spec.game`
// +kubebuilder:printcolumn:name="Build",type=string,JSONPath=`.spec.buildId`
// +kubebuilder:printcolumn:name="Branch",type=string,JSONPath=`.spec.branch`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Snapshot",type=string,JSONPath=`.status.snapshotName`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// GameBuild is one Steam build of a game, downloaded, snapshotted and verified by the build controller.
type GameBuild struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of GameBuild
	// +required
	Spec GameBuildSpec `json:"spec"`

	// status defines the observed state of GameBuild
	// +optional
	Status GameBuildStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// GameBuildList contains a list of GameBuild
type GameBuildList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []GameBuild `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &GameBuild{}, &GameBuildList{})
		return nil
	})
}
