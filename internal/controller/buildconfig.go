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
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Defaults for BuildConfig, matching the RKE2 cluster (spec §6.3, §8).
const (
	// DefaultNamespace is the game namespace (spec §5): the CRs and everything the controller
	// manages. Spawnpoint itself runs in its own release namespace (spec §3).
	DefaultNamespace           = "cs2"
	DefaultGoldenPVC           = "cs2-golden"
	DefaultVolumeSnapshotClass = "csi-rbd-snap"
	// DefaultSteamCMDImage is joedwards32/cs2 pinned by digest (the digest the prototype fleet runs,
	// still the "latest" tag on Docker Hub as of 2026-10-05). It ships steamcmd and runs as uid 1000.
	DefaultSteamCMDImage = "docker.io/joedwards32/cs2@sha256:f7f567ef5f5e1e6ca2f43b3239b01b917442ea08f4a7ea62f6a1cf4e5cec0cd6"
	// DefaultBuildTolerations is empty: the build Job must not land on the tainted game server node
	// (spec §6.3).
	DefaultBuildTolerations = ""
	DefaultBuildJobDeadline = 3 * time.Hour
	DefaultSnapshotTimeout  = 30 * time.Minute
	// Resources of the build container. CPU has no limit by default: a download should not be
	// throttled hard, but it must not starve other pods either, so memory is capped.
	DefaultBuildCPURequest    = "500m"
	DefaultBuildMemoryRequest = "1Gi"
	DefaultBuildMemoryLimit   = "2Gi"
	// Placement of the verification test pod: the game server node (CS2 needs AVX).
	DefaultVerifyNodeSelector = "sxcs.de/workload=gameserver"
	DefaultVerifyTolerations  = "sxcs.de/workload=gameserver:NoSchedule"
	// DefaultCS2Image is the game server image of the test pod, the same pinned image the build
	// Job uses. The embedded entry.sh must match it.
	DefaultCS2Image = DefaultSteamCMDImage
	// DefaultVerifyStorageClass is the StorageClass of the test pod's clone of the snapshot.
	DefaultVerifyStorageClass = "ceph-rbd"
	DefaultVerifyTimeout      = 15 * time.Minute
	DefaultVerifyCPU          = "2"
	DefaultVerifyMemory       = "4Gi"
	// SpawnpointImageEnv is the environment variable --spawnpoint-image defaults to. The manager
	// Deployment sets it to its own image (config/manager).
	SpawnpointImageEnv = "SPAWNPOINT_IMAGE"
)

// BuildConfig configures the build controller. It is filled from flags in cmd/main.go.
type BuildConfig struct {
	// GoldenPVC is the base PVC the build Job writes to and the snapshots are taken from. It lives
	// in the namespace of the GameBuild.
	GoldenPVC string
	// VolumeSnapshotClass is the class of the build snapshots.
	VolumeSnapshotClass string
	// SteamCMDImage is the image of the build Job. It must contain steamcmd unless DownloadScript
	// replaces the download step.
	SteamCMDImage string
	// DownloadScript replaces the steamcmd download step of the build Job (a POSIX shell snippet).
	// Only for tests and kind; the buildid check after it always runs. Empty means steamcmd.
	DownloadScript string
	// NodeSelector and Tolerations are set on the build Job's pod. By default both are empty, so
	// the Job never runs on the tainted game server node.
	NodeSelector map[string]string
	Tolerations  []corev1.Toleration
	// BuildCPURequest, BuildMemoryRequest and BuildMemoryLimit are the resources of the build
	// container. BuildCPULimit is optional: zero means no CPU limit.
	BuildCPURequest    resource.Quantity
	BuildMemoryRequest resource.Quantity
	BuildMemoryLimit   resource.Quantity
	BuildCPULimit      resource.Quantity
	// VerifyNodeSelector and VerifyTolerations are set on the verification test pod, which must run
	// on the game server node (AVX).
	VerifyNodeSelector map[string]string
	VerifyTolerations  []corev1.Toleration
	// JobDeadline is the Job's activeDeadlineSeconds.
	JobDeadline time.Duration
	// SnapshotTimeout is how long a snapshot may take to become readyToUse before the build fails.
	SnapshotTimeout time.Duration
	// PollInterval is how often the controller looks at a running Job or pending snapshot again,
	// in addition to watch events. Zero means 10s.
	PollInterval time.Duration
	// WaitInterval is how often a build waiting for the golden PVC checks again. Zero means 30s.
	WaitInterval time.Duration

	// CS2Image is the game server image of the verification test pod.
	CS2Image string
	// SpawnpointImage is the image of the verifier container (the Spawnpoint image itself).
	SpawnpointImage string
	// VerifyStorageClass is the StorageClass of the test pod's clone of the build snapshot.
	VerifyStorageClass string
	// VerifyTimeout is how long a verification may take from entering Verifying until the
	// verifier reports, before the build fails.
	VerifyTimeout time.Duration
	// VerifyCPU and VerifyMemory are requests and limits of the cs2 container (Guaranteed QoS).
	VerifyCPU    resource.Quantity
	VerifyMemory resource.Quantity
	// VerifyFakeServer replaces the cs2 container by the Spawnpoint image in the fake-cs2 role, a
	// tiny RCON server that answers "version". Only for tests and kind.
	VerifyFakeServer bool
	// ImagePullSecrets are set on the pods the controller creates that run the Spawnpoint image
	// (the private registry): the verification pod and the game server pods (spec §9).
	ImagePullSecrets []corev1.LocalObjectReference
	// LogArgs are the controller's own --zap-* flags, passed on to the verifier (and fake-cs2)
	// container so every container Spawnpoint runs logs the same way (JSON in the cluster).
	LogArgs []string
}

func (c BuildConfig) pollInterval() time.Duration {
	if c.PollInterval > 0 {
		return c.PollInterval
	}
	return 10 * time.Second
}

func (c BuildConfig) waitInterval() time.Duration {
	if c.WaitInterval > 0 {
		return c.WaitInterval
	}
	return 30 * time.Second
}

// Validate reports configuration errors that would make every build fail.
func (c BuildConfig) Validate() error {
	var errs []string
	if c.GoldenPVC == "" {
		errs = append(errs, "golden PVC must be set")
	}
	if c.VolumeSnapshotClass == "" {
		errs = append(errs, "volume snapshot class must be set")
	}
	errs = append(errs, checkImage("steamcmd", c.SteamCMDImage)...)
	if c.JobDeadline <= 0 {
		errs = append(errs, "build job deadline must be positive")
	}
	if c.SnapshotTimeout <= 0 {
		errs = append(errs, "snapshot timeout must be positive")
	}
	if c.BuildCPURequest.Sign() <= 0 {
		errs = append(errs, "build cpu request must be positive")
	}
	if c.BuildMemoryRequest.Sign() <= 0 {
		errs = append(errs, "build memory request must be positive")
	}
	if c.BuildMemoryLimit.Sign() > 0 && c.BuildMemoryLimit.Cmp(c.BuildMemoryRequest) < 0 {
		errs = append(errs, "build memory limit must not be below the request")
	}
	if c.BuildCPULimit.Sign() > 0 && c.BuildCPULimit.Cmp(c.BuildCPURequest) < 0 {
		errs = append(errs, "build cpu limit must not be below the request")
	}
	errs = append(errs, checkImage("cs2", c.CS2Image)...)
	errs = append(errs, checkImage("spawnpoint", c.SpawnpointImage)...)
	if c.VerifyStorageClass == "" {
		errs = append(errs, "verify storage class must be set")
	}
	if c.VerifyTimeout <= 0 {
		errs = append(errs, "verify timeout must be positive")
	}
	if c.VerifyCPU.Sign() <= 0 {
		errs = append(errs, "verify cpu must be positive")
	}
	if c.VerifyMemory.Sign() <= 0 {
		errs = append(errs, "verify memory must be positive")
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid build config: %s", strings.Join(errs, "; "))
	}
	return nil
}

func checkImage(what, image string) []string {
	switch {
	case image == "":
		return []string{what + " image must be set"}
	case strings.HasSuffix(image, ":latest"):
		return []string{what + " image must be pinned by tag or digest, not :latest"}
	}
	return nil
}

// ParseImagePullSecrets parses "name,name2" into image pull secret references. An empty string
// yields nil.
func ParseImagePullSecrets(s string) ([]corev1.LocalObjectReference, error) {
	var out []corev1.LocalObjectReference
	for item := range strings.SplitSeq(s, ",") {
		name := strings.TrimSpace(item)
		if name == "" {
			continue
		}
		if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
			return nil, fmt.Errorf("image pull secret %q: %s", name, strings.Join(errs, "; "))
		}
		out = append(out, corev1.LocalObjectReference{Name: name})
	}
	return out, nil
}

// ParseNodeSelector parses "key=value,key2=value2". An empty string yields nil.
func ParseNodeSelector(s string) (map[string]string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	out := map[string]string{}
	for item := range strings.SplitSeq(s, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("node selector %q: want key=value", item)
		}
		if errs := validation.IsQualifiedName(key); len(errs) > 0 {
			return nil, fmt.Errorf("node selector key %q: %s", key, strings.Join(errs, "; "))
		}
		if errs := validation.IsValidLabelValue(value); len(errs) > 0 {
			return nil, fmt.Errorf("node selector value %q: %s", value, strings.Join(errs, "; "))
		}
		out[key] = value
	}
	return out, nil
}

// ParseTolerations parses "key=value:Effect,key:Effect". "key=value" uses operator Equal, a bare
// "key" uses Exists. The effect may be empty ("key=value:" or "key=value") to match all effects.
// An empty string yields nil.
func ParseTolerations(s string) ([]corev1.Toleration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	var out []corev1.Toleration
	for item := range strings.SplitSeq(s, ",") {
		item = strings.TrimSpace(item)
		kv, effect, _ := strings.Cut(item, ":")
		key, value, hasValue := strings.Cut(kv, "=")
		if key == "" {
			return nil, fmt.Errorf("toleration %q: want key[=value][:Effect]", item)
		}
		if errs := validation.IsQualifiedName(key); len(errs) > 0 {
			return nil, fmt.Errorf("toleration key %q: %s", key, strings.Join(errs, "; "))
		}
		t := corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists}
		if hasValue {
			t.Operator = corev1.TolerationOpEqual
			t.Value = value
		}
		switch corev1.TaintEffect(effect) {
		case "", corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute:
			t.Effect = corev1.TaintEffect(effect)
		default:
			return nil, fmt.Errorf("toleration %q: unknown effect %q", item, effect)
		}
		out = append(out, t)
	}
	return out, nil
}

// buildResources returns the resource requirements of the build container.
func (c BuildConfig) buildResources() corev1.ResourceRequirements {
	r := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    c.BuildCPURequest,
			corev1.ResourceMemory: c.BuildMemoryRequest,
		},
		Limits: corev1.ResourceList{},
	}
	if c.BuildMemoryLimit.Sign() > 0 {
		r.Limits[corev1.ResourceMemory] = c.BuildMemoryLimit
	}
	if c.BuildCPULimit.Sign() > 0 {
		r.Limits[corev1.ResourceCPU] = c.BuildCPULimit
	}
	return r
}
