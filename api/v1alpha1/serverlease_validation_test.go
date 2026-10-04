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

package v1alpha1_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

// Expected error substrings and shared values.
const (
	errIdempotencyKey  = "spec.idempotencyKey"
	errTTL             = "spec.ttlSeconds"
	errLabelKey        = "labels keys must be valid Kubernetes label keys"
	errReservedLabel   = "reserved prefixes"
	errLabelValue      = "spec.labels.k"
	errLabelsImmutable = "labels are immutable"
)

// labelMap is the type of ServerLeaseSpec.Labels.
type labelMap = map[string]spawnpointv1alpha1.LabelValue

// labelValue converts a string to a LabelValue.
func labelValue(s string) spawnpointv1alpha1.LabelValue { return spawnpointv1alpha1.LabelValue(s) }

// minimalLease returns the smallest ServerLease the schema accepts.
func minimalLease(name string) *spawnpointv1alpha1.ServerLease {
	return &spawnpointv1alpha1.ServerLease{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: spawnpointv1alpha1.ServerLeaseSpec{
			TemplateRef:    "cs2-competitive",
			IdempotencyKey: "key-" + name,
			TTLSeconds:     7200,
		},
	}
}

func TestServerLeaseDefaults(t *testing.T) {
	ctx := t.Context()
	key := uniqueName("konventix-match")
	lease := minimalLease(spawnpointv1alpha1.LeaseNameForIdempotencyKey(key))
	lease.Spec.IdempotencyKey = key
	if err := k8sClient.Create(ctx, lease); err != nil {
		t.Fatalf("create minimal lease: %v", err)
	}
	got := &spawnpointv1alpha1.ServerLease{}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lease), got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.AllocationDeadlineSeconds == nil || *got.Spec.AllocationDeadlineSeconds != 300 {
		t.Errorf("allocationDeadlineSeconds = %v, want 300", got.Spec.AllocationDeadlineSeconds)
	}
}

func TestServerLeaseCreateValidation(t *testing.T) {
	tooManyLabels := labelMap{}
	for i := range 33 {
		tooManyLabels[fmt.Sprintf("l%d", i)] = "v"
	}
	tests := []struct {
		name   string
		mutate func(*spawnpointv1alpha1.ServerLease)
		want   string // empty: must be accepted; otherwise substring of the error
	}{
		{"full valid", func(l *spawnpointv1alpha1.ServerLease) {
			l.Spec.IdempotencyKey = "Konventix match 4711 ~!@#$%^&*()"
			l.Spec.AllocationDeadlineSeconds = new(int32(60))
			l.Spec.Labels = labelMap{
				"konventix.match-id":            "4711",
				"konventix.sxcs.de/team":        "Team_A.1",
				"empty":                         "",
				strings.Repeat("k", 63):         labelValue(strings.Repeat("v", 63)),
				"example.com/" + "x":            "y",
				strings.Repeat("a", 253) + "/n": "v",
			}
		}, ""},
		{"templateRef not a DNS label", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.TemplateRef = "CS2_Competitive" }, "spec.templateRef"},
		{"templateRef empty", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.TemplateRef = "" }, "spec.templateRef"},
		{"idempotencyKey empty", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.IdempotencyKey = "" }, errIdempotencyKey},
		{"idempotencyKey too long", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.IdempotencyKey = strings.Repeat("k", 256) }, errIdempotencyKey},
		{"idempotencyKey non-ASCII", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.IdempotencyKey = "spiel-ä" }, errIdempotencyKey},
		{"idempotencyKey control char", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.IdempotencyKey = "a\nb" }, errIdempotencyKey},
		{"ttl missing", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.TTLSeconds = 0 }, errTTL},
		{"ttl too small", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.TTLSeconds = 59 }, errTTL},
		{"ttl too large", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.TTLSeconds = 604801 }, errTTL},
		{"allocationDeadline too small", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.AllocationDeadlineSeconds = new(int32(9)) }, "spec.allocationDeadlineSeconds"},
		{"allocationDeadline too large", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.AllocationDeadlineSeconds = new(int32(3601)) }, "spec.allocationDeadlineSeconds"},
		{"too many labels", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.Labels = tooManyLabels }, "spec.labels"},
		{"label key with space", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.Labels = labelMap{"bad key": "v"} }, errLabelKey},
		{"label key name too long", func(l *spawnpointv1alpha1.ServerLease) {
			l.Spec.Labels = labelMap{strings.Repeat("k", 64): "v"}
		}, errLabelKey},
		{"label key prefix too long", func(l *spawnpointv1alpha1.ServerLease) {
			l.Spec.Labels = labelMap{strings.Repeat("a", 254) + "/n": "v"}
		}, errLabelKey},
		{"label key uppercase prefix", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.Labels = labelMap{"Example.com/n": "v"} }, errLabelKey},
		{"label key empty name", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.Labels = labelMap{"example.com/": "v"} }, errLabelKey},
		{"label key reserved spawnpoint", func(l *spawnpointv1alpha1.ServerLease) {
			l.Spec.Labels = labelMap{"spawnpoint.sxcs.de/lease": "lease-0000000000000000"}
		}, errReservedLabel},
		{"label key reserved agones subdomain", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.Labels = labelMap{"x.agones.dev/fleet": "f"} }, errReservedLabel},
		{"label key reserved kubernetes.io", func(l *spawnpointv1alpha1.ServerLease) {
			l.Spec.Labels = labelMap{"app.kubernetes.io/name": "x"}
		}, errReservedLabel},
		{"label value too long", func(l *spawnpointv1alpha1.ServerLease) {
			l.Spec.Labels = labelMap{"k": labelValue(strings.Repeat("v", 64))}
		}, errLabelValue},
		{"label value with space", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.Labels = labelMap{"k": "a b"} }, errLabelValue},
		{"label value ends with dash", func(l *spawnpointv1alpha1.ServerLease) { l.Spec.Labels = labelMap{"k": "a-"} }, errLabelValue},
		{"name too long", func(l *spawnpointv1alpha1.ServerLease) { l.Name = strings.Repeat("l", 64) }, "at most 63 characters"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lease := minimalLease(uniqueName("sl"))
			tc.mutate(lease)
			expectResult(t, k8sClient.Create(t.Context(), lease), tc.want)
		})
	}
}

func TestServerLeaseUpdateValidation(t *testing.T) {
	tests := []struct {
		name   string
		labels labelMap
		mutate func(*spawnpointv1alpha1.ServerLease)
		want   string
	}{
		{"renew ttl", nil, func(l *spawnpointv1alpha1.ServerLease) { l.Spec.TTLSeconds = 10800 }, ""},
		{"shorten ttl", nil, func(l *spawnpointv1alpha1.ServerLease) { l.Spec.TTLSeconds = 3600 }, "ttlSeconds can only be increased"},
		{"change allocationDeadline", nil, func(l *spawnpointv1alpha1.ServerLease) { l.Spec.AllocationDeadlineSeconds = new(int32(600)) }, ""},
		{"same labels", labelMap{"a": "1"}, func(l *spawnpointv1alpha1.ServerLease) { l.Spec.Labels = labelMap{"a": "1"} }, ""},
		{"change templateRef", nil, func(l *spawnpointv1alpha1.ServerLease) { l.Spec.TemplateRef = "cs2-other" }, "templateRef is immutable"},
		{"change idempotencyKey", nil, func(l *spawnpointv1alpha1.ServerLease) { l.Spec.IdempotencyKey = "other" }, "idempotencyKey is immutable"},
		{"change label value", labelMap{"a": "1"}, func(l *spawnpointv1alpha1.ServerLease) { l.Spec.Labels["a"] = "2" }, errLabelsImmutable},
		{"add labels", nil, func(l *spawnpointv1alpha1.ServerLease) { l.Spec.Labels = labelMap{"a": "1"} }, errLabelsImmutable},
		{"remove labels", labelMap{"a": "1"}, func(l *spawnpointv1alpha1.ServerLease) { l.Spec.Labels = nil }, errLabelsImmutable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			lease := minimalLease(uniqueName("sl-update"))
			lease.Spec.Labels = tc.labels
			if err := k8sClient.Create(ctx, lease); err != nil {
				t.Fatalf("create: %v", err)
			}
			tc.mutate(lease)
			expectResult(t, k8sClient.Update(ctx, lease), tc.want)
		})
	}
}

func TestServerLeaseStatusSubresource(t *testing.T) {
	ctx := t.Context()
	lease := minimalLease(uniqueName("sl-status"))
	lease.Status.Phase = spawnpointv1alpha1.LeasePhaseReady
	if err := k8sClient.Create(ctx, lease); err != nil {
		t.Fatalf("create: %v", err)
	}
	if lease.Status.Phase != "" {
		t.Fatalf("status was written on create: %+v", lease.Status)
	}

	// A main-resource update must not change the status.
	lease.Status.Phase = spawnpointv1alpha1.LeasePhaseReady
	if err := k8sClient.Update(ctx, lease); err != nil {
		t.Fatalf("update: %v", err)
	}
	if lease.Status.Phase != "" {
		t.Fatalf("status was written through the main resource: %+v", lease.Status)
	}

	now := metav1.NewTime(time.Now().Truncate(time.Second))
	expires := metav1.NewTime(now.Add(2 * time.Hour))
	lease.Status = spawnpointv1alpha1.ServerLeaseStatus{
		Phase:          spawnpointv1alpha1.LeasePhaseReady,
		GameServerName: "cs2-competitive-abcde-xyz12",
		Build:          exampleBuild,
		Endpoint:       &spawnpointv1alpha1.LeaseEndpoint{Host: "10.99.142.111", Port: 27015, TVPort: 27020},
		CredentialsRef: lease.Name + "-credentials",
		AllocatedAt:    &now,
		ExpiresAt:      &expires,
		NotifiedPhase:  spawnpointv1alpha1.LeasePhaseAllocating,
		Conditions: []metav1.Condition{{
			Type:               spawnpointv1alpha1.ServerLeaseConditionAllocated,
			Status:             metav1.ConditionTrue,
			Reason:             "Allocated",
			LastTransitionTime: now,
		}},
		ObservedGeneration: lease.Generation,
	}
	if err := k8sClient.Status().Update(ctx, lease); err != nil {
		t.Fatalf("status update: %v", err)
	}
	got := &spawnpointv1alpha1.ServerLease{}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lease), got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.Phase != spawnpointv1alpha1.LeasePhaseReady || got.Status.Endpoint == nil ||
		got.Status.Endpoint.Host != "10.99.142.111" || !got.Status.ExpiresAt.Equal(&expires) {
		t.Fatalf("status not persisted: %+v", got.Status)
	}

	for name, mutate := range map[string]func(*spawnpointv1alpha1.ServerLeaseStatus){
		"unknown phase":         func(s *spawnpointv1alpha1.ServerLeaseStatus) { s.Phase = "Bogus" },
		"unknown notifiedPhase": func(s *spawnpointv1alpha1.ServerLeaseStatus) { s.NotifiedPhase = "Bogus" },
		"port out of range":     func(s *spawnpointv1alpha1.ServerLeaseStatus) { s.Endpoint.Port = 70000 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := got.DeepCopy()
			mutate(&bad.Status)
			expectResult(t, k8sClient.Status().Update(t.Context(), bad), "status.")
		})
	}
}
