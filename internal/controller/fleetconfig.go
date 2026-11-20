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
	"net/url"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

// Defaults for FleetConfig, matching the RKE2 cluster (spec §6.2).
const (
	// DefaultFleetStorageClass is the StorageClass of the game server clones.
	DefaultFleetStorageClass = "ceph-rbd"
	// DefaultFleetMaxReplicas is maxReplicas of the FleetAutoscaler: the MetalLB pool has 41
	// addresses, one stays in reserve.
	DefaultFleetMaxReplicas = 40
	// DefaultMetalLBAddressPool is the MetalLB pool of the per-GameServer Services.
	DefaultMetalLBAddressPool = "gameserver"
	// DefaultServiceIPTimeout is how long a Service may wait for an IP before the template reports
	// PoolExhausted.
	DefaultServiceIPTimeout = time.Minute
	// DefaultInternalAPIURL is the internal endpoint of the api role (spec §7) that token-claim and
	// the sidecar call.
	// The api runs in the release namespace (spawnpoint), not in the game namespace of the pods.
	DefaultInternalAPIURL = "http://spawnpoint-api.spawnpoint.svc.cluster.local:8082"
)

// FleetConfig configures the template controller. It is filled from flags in cmd/main.go.
type FleetConfig struct {
	// GoldenPVC is the fallback for the clone size if a snapshot reports no restore size.
	GoldenPVC string
	// CS2Image is the game server image (the same pinned image as the build test pod).
	CS2Image string
	// SpawnpointImage is the image of the rcon-init and sidecar containers.
	SpawnpointImage string
	// StorageClass is the StorageClass of the clone of the active build's snapshot.
	StorageClass string
	// MaxReplicas is maxReplicas of the FleetAutoscaler (raised to bufferSize and minReplicas if smaller).
	MaxReplicas int32
	// AddressPool is the MetalLB address pool of the per-GameServer Services.
	AddressPool string
	// ServiceIPTimeout is how long a Service may stay without an IP before PoolExhausted.
	ServiceIPTimeout time.Duration
	// FakeServer replaces the cs2 container by the Spawnpoint image in the fake-cs2 role. Only for
	// tests and kind.
	FakeServer bool
	// SteamToken is the steamToken policy of templates without their own (flag --steam-token).
	// Empty means required.
	SteamToken spawnpointv1alpha1.SteamTokenPolicy
	// InternalAPIURL is the base URL of the internal API that token-claim and the sidecar call.
	InternalAPIURL string
	// ImagePullSecrets of the game server pods (Spawnpoint image in rcon-init, sidecar, token-claim).
	ImagePullSecrets []corev1.LocalObjectReference
	// LogArgs are the controller's own --zap-* flags, passed on to rcon-init, sidecar, token-claim
	// (and fake-cs2), so they log like the controller (JSON in the cluster).
	LogArgs []string
}

// withLogArgs returns args followed by the log flags. It always copies, so containers never share
// a backing array.
func withLogArgs(logArgs []string, args ...string) []string {
	return append(args, logArgs...)
}

// Validate reports configuration errors that would make every fleet fail.
func (c FleetConfig) Validate() error {
	var errs []string
	if c.GoldenPVC == "" {
		errs = append(errs, "golden PVC must be set")
	}
	errs = append(errs, checkImage("cs2", c.CS2Image)...)
	errs = append(errs, checkImage("spawnpoint", c.SpawnpointImage)...)
	if c.StorageClass == "" {
		errs = append(errs, "fleet storage class must be set")
	}
	if c.MaxReplicas < 1 {
		errs = append(errs, "fleet max replicas must be positive")
	}
	if c.AddressPool == "" {
		errs = append(errs, "MetalLB address pool must be set")
	}
	if c.ServiceIPTimeout <= 0 {
		errs = append(errs, "service IP timeout must be positive")
	}
	switch c.SteamToken {
	case "", spawnpointv1alpha1.SteamTokenRequired, spawnpointv1alpha1.SteamTokenDisabled:
	default:
		errs = append(errs, fmt.Sprintf("steam token policy %q is neither required nor disabled", c.SteamToken))
	}
	if u, err := url.Parse(c.InternalAPIURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, fmt.Sprintf("internal API URL %q must be an absolute http or https URL", c.InternalAPIURL))
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid fleet config: %s", strings.Join(errs, "; "))
	}
	return nil
}
