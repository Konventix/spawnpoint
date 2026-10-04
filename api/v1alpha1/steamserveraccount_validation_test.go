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
	"context"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

func newSteamServerAccount(name string, mutate func(*spawnpointv1alpha1.SteamServerAccount)) *spawnpointv1alpha1.SteamServerAccount {
	a := &spawnpointv1alpha1.SteamServerAccount{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: spawnpointv1alpha1.SteamServerAccountSpec{
			AppID: 730,
			Memo:  "spawnpoint/" + name,
		},
	}
	if mutate != nil {
		mutate(a)
	}
	return a
}

func TestSteamServerAccountCreateValidation(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		mutate  func(*spawnpointv1alpha1.SteamServerAccount)
		wantErr bool
	}{
		{"minimal valid", nil, false},
		{"memo at max length", func(a *spawnpointv1alpha1.SteamServerAccount) { a.Spec.Memo = strings.Repeat("m", 128) }, false},
		{"memo too long", func(a *spawnpointv1alpha1.SteamServerAccount) { a.Spec.Memo = strings.Repeat("m", 129) }, true},
		{"empty memo", func(a *spawnpointv1alpha1.SteamServerAccount) { a.Spec.Memo = "" }, true},
		{"zero app id", func(a *spawnpointv1alpha1.SteamServerAccount) { a.Spec.AppID = 0 }, true},
		{"negative app id", func(a *spawnpointv1alpha1.SteamServerAccount) { a.Spec.AppID = -5 }, true},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newSteamServerAccount("ssa-create-"+strconv.Itoa(i), tc.mutate)
			err := k8sClient.Create(ctx, a)
			if tc.wantErr && err == nil {
				t.Fatalf("expected rejection, object was created")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected acceptance, got %v", err)
			}
		})
	}
}

func TestSteamServerAccountSpecImmutable(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		mutate func(*spawnpointv1alpha1.SteamServerAccount)
	}{
		{"appId", func(a *spawnpointv1alpha1.SteamServerAccount) { a.Spec.AppID = 731 }},
		{"memo", func(a *spawnpointv1alpha1.SteamServerAccount) { a.Spec.Memo = "spawnpoint/other" }},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newSteamServerAccount("ssa-immutable-"+strconv.Itoa(i), nil)
			if err := k8sClient.Create(ctx, a); err != nil {
				t.Fatal(err)
			}
			tc.mutate(a)
			if err := k8sClient.Update(ctx, a); err == nil {
				t.Fatalf("expected spec update to be rejected")
			}
		})
	}

	t.Run("label update still allowed", func(t *testing.T) {
		a := newSteamServerAccount("ssa-immutable-labels", nil)
		if err := k8sClient.Create(ctx, a); err != nil {
			t.Fatal(err)
		}
		a.Labels = map[string]string{"spawnpoint.sxcs.de/app-id": "730"}
		if err := k8sClient.Update(ctx, a); err != nil {
			t.Fatalf("label update rejected: %v", err)
		}
	})
}

func TestSteamServerAccountStatusSubresource(t *testing.T) {
	ctx := context.Background()
	a := newSteamServerAccount("ssa-status", nil)
	a.Status.Phase = spawnpointv1alpha1.SteamAccountPhaseAssigned
	if err := k8sClient.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	if a.Status.Phase != "" {
		t.Errorf("status accepted on create: %q", a.Status.Phase)
	}

	a.Status.Phase = spawnpointv1alpha1.SteamAccountPhaseAssigned
	if err := k8sClient.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	if a.Status.Phase != "" {
		t.Errorf("status changed through main resource: %q", a.Status.Phase)
	}

	now := metav1.Now()
	a.Status = spawnpointv1alpha1.SteamServerAccountStatus{
		Phase:          spawnpointv1alpha1.SteamAccountPhaseAssigned,
		SteamID:        "90123456789012345",
		TokenSecretRef: "ssa-status-token",
		AssignedTo:     "cs2-competitive-abcde-xyz12",
		AssignedAt:     &now,
		LastCheckedAt:  &now,
	}
	if err := k8sClient.Status().Update(ctx, a); err != nil {
		t.Fatalf("status update: %v", err)
	}
	if a.Status.AssignedTo != "cs2-competitive-abcde-xyz12" {
		t.Errorf("assignedTo = %q", a.Status.AssignedTo)
	}

	a.Status.Phase = "Bogus"
	if err := k8sClient.Status().Update(ctx, a); err == nil {
		t.Errorf("invalid phase accepted")
	}
}
