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

func newGameBuild(name string, mutate func(*spawnpointv1alpha1.GameBuild)) *spawnpointv1alpha1.GameBuild {
	gb := &spawnpointv1alpha1.GameBuild{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: spawnpointv1alpha1.GameBuildSpec{
			Game:       spawnpointv1alpha1.GameCS2,
			SteamAppID: 730,
			BuildID:    "12345678",
		},
	}
	if mutate != nil {
		mutate(gb)
	}
	return gb
}

func TestGameBuildCreateValidation(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		mutate  func(*spawnpointv1alpha1.GameBuild)
		wantErr bool
	}{
		{"minimal valid", nil, false},
		{"explicit branch", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.Branch = "release-1.2" }, false},
		{"invalid game enum", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.Game = "csgo" }, true},
		{"empty game", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.Game = "" }, true},
		{"zero app id", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.SteamAppID = 0 }, true},
		{"negative app id", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.SteamAppID = -1 }, true},
		{"build id with letters", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.BuildID = "12ab" }, true},
		{"build id with dash", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.BuildID = "-1" }, true},
		{"empty build id", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.BuildID = "" }, true},
		{"build id too long", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.BuildID = strings.Repeat("1", 21) }, true},
		{"branch with space", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.Branch = "my branch" }, true},
		{"branch with slash", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.Branch = "a/b" }, true},
		{"branch too long", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.Branch = strings.Repeat("a", 64) }, true},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gb := newGameBuild("gb-create-"+strconv.Itoa(i), tc.mutate)
			err := k8sClient.Create(ctx, gb)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected rejection, object was created")
				}
				return
			}
			if err != nil {
				t.Fatalf("expected acceptance, got %v", err)
			}
			if gb.Spec.Branch == "" {
				t.Errorf("branch default not applied")
			}
		})
	}
}

func TestGameBuildDefaultBranch(t *testing.T) {
	gb := newGameBuild("gb-default-branch", nil)
	if err := k8sClient.Create(context.Background(), gb); err != nil {
		t.Fatal(err)
	}
	if gb.Spec.Branch != "public" {
		t.Errorf("branch = %q, want public", gb.Spec.Branch)
	}
}

func TestGameBuildSpecImmutable(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		mutate func(*spawnpointv1alpha1.GameBuild)
	}{
		{"buildId", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.BuildID = "999" }},
		{"branch", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.Branch = "beta" }},
		{"steamAppId", func(g *spawnpointv1alpha1.GameBuild) { g.Spec.SteamAppID = 731 }},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gb := newGameBuild("gb-immutable-"+strconv.Itoa(i), nil)
			if err := k8sClient.Create(ctx, gb); err != nil {
				t.Fatal(err)
			}
			tc.mutate(gb)
			if err := k8sClient.Update(ctx, gb); err == nil {
				t.Fatalf("expected spec update to be rejected")
			}
		})
	}

	t.Run("metadata update still allowed", func(t *testing.T) {
		gb := newGameBuild("gb-immutable-labels", nil)
		if err := k8sClient.Create(ctx, gb); err != nil {
			t.Fatal(err)
		}
		gb.Labels = map[string]string{"a": "b"}
		if err := k8sClient.Update(ctx, gb); err != nil {
			t.Fatalf("label update rejected: %v", err)
		}
	})
}

func TestGameBuildStatusSubresource(t *testing.T) {
	ctx := context.Background()
	gb := newGameBuild("gb-status", nil)
	gb.Status.Phase = spawnpointv1alpha1.GameBuildPhaseVerified
	if err := k8sClient.Create(ctx, gb); err != nil {
		t.Fatal(err)
	}
	if gb.Status.Phase != "" {
		t.Errorf("status accepted on create: %q", gb.Status.Phase)
	}

	// A regular update must not change status.
	gb.Status.Phase = spawnpointv1alpha1.GameBuildPhaseVerified
	if err := k8sClient.Update(ctx, gb); err != nil {
		t.Fatal(err)
	}
	if gb.Status.Phase != "" {
		t.Errorf("status changed through main resource: %q", gb.Status.Phase)
	}

	// The status subresource accepts it.
	now := metav1.Now()
	gb.Status = spawnpointv1alpha1.GameBuildStatus{
		Phase:        spawnpointv1alpha1.GameBuildPhaseDownloading,
		JobName:      "cs2-12345678-build",
		SnapshotName: "cs2-12345678",
		StartedAt:    &now,
	}
	if err := k8sClient.Status().Update(ctx, gb); err != nil {
		t.Fatalf("status update: %v", err)
	}
	if gb.Status.Phase != spawnpointv1alpha1.GameBuildPhaseDownloading {
		t.Errorf("phase = %q", gb.Status.Phase)
	}

	// An invalid phase is rejected.
	gb.Status.Phase = invalidPhase
	if err := k8sClient.Status().Update(ctx, gb); err == nil {
		t.Errorf("invalid phase accepted")
	}
}
