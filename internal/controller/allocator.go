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
	"fmt"

	"agones.dev/agones/pkg/apis"
	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	allocationv1 "agones.dev/agones/pkg/apis/allocation/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AllocationRequest asks for one Ready GameServer of a Fleet.
type AllocationRequest struct {
	Namespace string
	Fleet     string
	// Labels and Annotations are set on the GameServer atomically with the switch to Allocated.
	Labels      map[string]string
	Annotations map[string]string
}

// AllocationResult is the outcome of an allocation: the state (Allocated, UnAllocated or
// Contention) and, if Allocated, the GameServer's name.
type AllocationResult struct {
	State          allocationv1.GameServerAllocationState
	GameServerName string
}

// Allocator allocates GameServers. The real implementation goes through Agones'
// GameServerAllocation API; envtest has no Agones API server, the tests use a fake.
type Allocator interface {
	Allocate(ctx context.Context, req AllocationRequest) (AllocationResult, error)
}

// GameServerAllocator allocates by creating an allocation.agones.dev/v1 GameServerAllocation
// through the Kubernetes API (the Agones allocator service is not installed, spec §6.1). The
// object is not persisted; the API answers with the result in its status.
type GameServerAllocator struct {
	Client client.Client
}

// Allocate implements Allocator. Throttling and timeouts of the Agones API count as Contention, so
// the caller retries them like a busy allocator.
func (a *GameServerAllocator) Allocate(ctx context.Context, req AllocationRequest) (AllocationResult, error) {
	gsa := newGameServerAllocation(req)
	if err := a.Client.Create(ctx, gsa); err != nil {
		if apierrors.IsTooManyRequests(err) || apierrors.IsServiceUnavailable(err) ||
			apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) {
			return AllocationResult{State: allocationv1.GameServerAllocationContention}, nil
		}
		return AllocationResult{}, fmt.Errorf("creating GameServerAllocation for fleet %s: %w", req.Fleet, err)
	}
	return AllocationResult{State: gsa.Status.State, GameServerName: gsa.Status.GameServerName}, nil
}

// newGameServerAllocation builds the allocation of one Ready GameServer of req.Fleet.
func newGameServerAllocation(req AllocationRequest) *allocationv1.GameServerAllocation {
	ready := agonesv1.GameServerStateReady
	return &allocationv1.GameServerAllocation{
		ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace},
		Spec: allocationv1.GameServerAllocationSpec{
			Selectors: []allocationv1.GameServerSelector{{
				LabelSelector:   metav1.LabelSelector{MatchLabels: map[string]string{agonesv1.FleetNameLabel: req.Fleet}},
				GameServerState: &ready,
			}},
			Scheduling: apis.Packed,
			MetaPatch:  allocationv1.MetaPatch{Labels: req.Labels, Annotations: req.Annotations},
		},
	}
}
