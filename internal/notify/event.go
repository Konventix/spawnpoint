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

// Package notify builds the Spawnpoint events (spec §7 "Events") and delivers them by webhook. The
// controller uses it for the webhooks (delivery state in status.notifiedPhase), the API for the
// SSE stream; both derive the same event from the same resource state.
package notify

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

// EventType is the type of an event (contract schema EventType).
type EventType string

// Event types (spec §7).
const (
	LeaseReady     EventType = "lease.ready"
	LeaseFailed    EventType = "lease.failed"
	LeaseExpired   EventType = "lease.expired"
	LeaseReleased  EventType = "lease.released"
	BuildVerified  EventType = "build.verified"
	BuildFailed    EventType = "build.failed"
	eventIDPrefix            = "evt-"
	occurredLayout           = time.RFC3339
)

// Event is the envelope shared by webhooks and SSE (contract schema Event). Field order and
// encoding are fixed, so the same resource state always gives the same bytes.
type Event struct {
	ID         string            `json:"id"`
	Type       EventType         `json:"type"`
	OccurredAt string            `json:"occurredAt"`
	Lease      string            `json:"lease,omitempty"`
	Build      string            `json:"build,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
}

// Marshal returns the JSON body of the event (map keys sorted, no trailing newline).
func (e Event) Marshal() ([]byte, error) {
	return json.Marshal(e)
}

// EventID is "evt-" plus the first 8 bytes of SHA-256 over "<name>/<uid>/<phase>", hex (spec §7).
func EventID(name, uid, phase string) string {
	sum := sha256.Sum256([]byte(name + "/" + uid + "/" + phase))
	return eventIDPrefix + hex.EncodeToString(sum[:8])
}

var leaseEventTypes = map[spawnpointv1alpha1.LeasePhase]EventType{
	spawnpointv1alpha1.LeasePhaseReady:    LeaseReady,
	spawnpointv1alpha1.LeasePhaseFailed:   LeaseFailed,
	spawnpointv1alpha1.LeasePhaseExpired:  LeaseExpired,
	spawnpointv1alpha1.LeasePhaseReleased: LeaseReleased,
}

var buildEventTypes = map[spawnpointv1alpha1.GameBuildPhase]EventType{
	spawnpointv1alpha1.GameBuildPhaseVerified: BuildVerified,
	spawnpointv1alpha1.GameBuildPhaseFailed:   BuildFailed,
}

// LeaseEvent returns the event for the lease's current phase and the time of the phase
// transition, or false if the phase emits no event (Pending, Allocating). occurredAt is
// status.allocatedAt for Ready (the reconciler moves a lease to Ready in the run that first sees
// its GameServer) and status.finishedAt for Released, Expired and Failed.
func LeaseEvent(l *spawnpointv1alpha1.ServerLease) (Event, time.Time, bool) {
	typ, ok := leaseEventTypes[l.Status.Phase]
	if !ok {
		return Event{}, time.Time{}, false
	}
	at := l.CreationTimestamp.Time
	switch {
	case l.Status.Phase == spawnpointv1alpha1.LeasePhaseReady && l.Status.AllocatedAt != nil:
		at = l.Status.AllocatedAt.Time
	case l.Status.Phase != spawnpointv1alpha1.LeasePhaseReady && l.Status.FinishedAt != nil:
		at = l.Status.FinishedAt.Time
	}
	labels := make(map[string]string, len(l.Spec.Labels))
	for k, v := range l.Spec.Labels {
		labels[k] = string(v)
	}
	return Event{
		ID:         EventID(l.Name, string(l.UID), string(l.Status.Phase)),
		Type:       typ,
		OccurredAt: at.UTC().Format(occurredLayout),
		Lease:      l.Name,
		Labels:     labels,
	}, at, true
}

// BuildEvent returns the event for the build's current phase and the time of the phase transition
// (status.finishedAt), or false if the phase emits no event.
func BuildEvent(b *spawnpointv1alpha1.GameBuild) (Event, time.Time, bool) {
	typ, ok := buildEventTypes[b.Status.Phase]
	if !ok {
		return Event{}, time.Time{}, false
	}
	at := b.CreationTimestamp.Time
	if b.Status.FinishedAt != nil {
		at = b.Status.FinishedAt.Time
	}
	return Event{
		ID:         EventID(b.Name, string(b.UID), string(b.Status.Phase)),
		Type:       typ,
		OccurredAt: at.UTC().Format(occurredLayout),
		Build:      b.Name,
	}, at, true
}
