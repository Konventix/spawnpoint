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

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

// Expected error substrings and shared values.
const (
	errCPU       = "cpu must be a positive whole number of CPUs"
	errConfigURL = "configBundleURL must be an absolute http or https URL"
	// errMinReplicas is the CEL message for a floor Agones would refuse (spec §5.2, §6.2).
	errMinReplicas = "minReplicas above 0 needs bufferSize above 0 and must be at least bufferSize"
	exampleBuild   = "cs2-12345678"
)

// minimalTemplate returns the smallest ServerTemplate the schema accepts.
func minimalTemplate(name string) *spawnpointv1alpha1.ServerTemplate {
	return &spawnpointv1alpha1.ServerTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: spawnpointv1alpha1.ServerTemplateSpec{
			Game: spawnpointv1alpha1.GameCS2,
			Resources: spawnpointv1alpha1.ServerResources{
				CPU:    resource.MustParse("2"),
				Memory: resource.MustParse("4Gi"),
			},
		},
	}
}

func TestServerTemplateDefaults(t *testing.T) {
	ctx := t.Context()
	tpl := minimalTemplate(uniqueName("stpl-defaults"))
	if err := k8sClient.Create(ctx, tpl); err != nil {
		t.Fatalf("create minimal template: %v", err)
	}
	got := &spawnpointv1alpha1.ServerTemplate{}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(tpl), got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.BuildPolicy != spawnpointv1alpha1.BuildPolicyAuto {
		t.Errorf("buildPolicy = %q, want auto", got.Spec.BuildPolicy)
	}
	for field, tc := range map[string]struct {
		got  *int32
		want int32
	}{
		"bufferSize":        {got.Spec.BufferSize, 2},
		"defaultTTLSeconds": {got.Spec.DefaultTTLSeconds, 7200},
		"maxTTLSeconds":     {got.Spec.MaxTTLSeconds, 21600},
	} {
		if tc.got == nil || *tc.got != tc.want {
			t.Errorf("%s = %v, want %d", field, tc.got, tc.want)
		}
	}
}

func TestServerTemplateCreateValidation(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*spawnpointv1alpha1.ServerTemplate)
		want   string // empty: must be accepted; otherwise substring of the error
	}{
		{"full valid", func(s *spawnpointv1alpha1.ServerTemplate) {
			s.Spec.BuildPolicy = spawnpointv1alpha1.BuildPolicyManual
			s.Spec.BufferSize = new(int32(0))
			s.Spec.DefaultTTLSeconds = new(int32(3600))
			s.Spec.MaxTTLSeconds = new(int32(3600))
			s.Spec.CPUClass = "fast"
			s.Spec.PromotedBuild = exampleBuild
			s.Spec.ConfigBundleURL = "https://cfg.sxcs.de/cs2/competitive.tar.gz"
			s.Spec.Env = map[string]string{"CS2_SERVER_HIBERNATE": "0", "_X1": ""}
			s.Spec.SteamToken = spawnpointv1alpha1.SteamTokenDisabled
		}, ""},
		{"steamToken required", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.SteamToken = spawnpointv1alpha1.SteamTokenRequired }, ""},
		{"steamToken unknown", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.SteamToken = "optional" }, "spec.steamToken"},
		{"promotedBuild not a name", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.PromotedBuild = "CS2_Build" }, "spec.promotedBuild"},
		{"invalid game", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.Game = "csgo" }, "spec.game"},
		{"invalid buildPolicy", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.BuildPolicy = "sometimes" }, "spec.buildPolicy"},
		{"negative bufferSize", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.BufferSize = new(int32(-1)) }, "spec.bufferSize"},
		{"bufferSize too large", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.BufferSize = new(int32(101)) }, "spec.bufferSize"},
		{"defaultTTL too small", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.DefaultTTLSeconds = new(int32(59)) }, "spec.defaultTTLSeconds"},
		{"maxTTL too large", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.MaxTTLSeconds = new(int32(604801)) }, "spec.maxTTLSeconds"},
		{"default above max", func(s *spawnpointv1alpha1.ServerTemplate) {
			s.Spec.DefaultTTLSeconds = new(int32(7200))
			s.Spec.MaxTTLSeconds = new(int32(3600))
		}, "defaultTTLSeconds must not exceed maxTTLSeconds"},
		{"default above defaulted max", func(s *spawnpointv1alpha1.ServerTemplate) {
			s.Spec.DefaultTTLSeconds = new(int32(30000))
		}, "defaultTTLSeconds must not exceed maxTTLSeconds"},
		{"cpu in millicores of whole CPUs", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.Resources.CPU = resource.MustParse("2000m") }, ""},
		{"cpu fractional millicores", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.Resources.CPU = resource.MustParse("1500m") }, errCPU},
		{"cpu fractional decimal", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.Resources.CPU = resource.MustParse("2.5") }, errCPU},
		{"cpu zero", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.Resources.CPU = resource.MustParse("0") }, errCPU},
		{"memory zero", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.Resources.Memory = resource.MustParse("0") }, "memory must be positive"},
		{"cpuClass not a label value", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.CPUClass = "fast!" }, "spec.cpuClass"},
		{"cpuClass too long", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.CPUClass = strings.Repeat("a", 64) }, "spec.cpuClass"},
		{"configBundleURL ftp", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.ConfigBundleURL = "ftp://cfg.sxcs.de/x" }, errConfigURL},
		{"configBundleURL relative", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.ConfigBundleURL = "/cs2/cfg.tar.gz" }, errConfigURL},
		{"configBundleURL garbage", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.ConfigBundleURL = "not a url" }, errConfigURL},
		{"env key starts with digit", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.Env = map[string]string{"1BAD": "x"} }, "env keys must be environment variable names"},
		{"env key with dash", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.Env = map[string]string{"BAD-KEY": "x"} }, "env keys must be environment variable names"},
		{"env sets SRCDS_TOKEN", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.Env = map[string]string{"SRCDS_TOKEN": "x"} }, "env must not set SRCDS_TOKEN"},
		{"env sets CS2_RCONPW", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.Env = map[string]string{"CS2_RCONPW": "x"} }, "env must not set SRCDS_TOKEN"},
		{"env value too long", func(s *spawnpointv1alpha1.ServerTemplate) {
			s.Spec.Env = map[string]string{"LONG": strings.Repeat("x", 4097)}
		}, "env values must be at most 4096 characters"},
		{"too many env entries", func(s *spawnpointv1alpha1.ServerTemplate) {
			s.Spec.Env = map[string]string{}
			for i := range 65 {
				s.Spec.Env[fmt.Sprintf("E%d", i)] = "1"
			}
		}, "spec.env"},
		{"name too long", func(s *spawnpointv1alpha1.ServerTemplate) { s.Name = strings.Repeat("t", 64) }, "at most 63 characters"},
		{"minReplicas above bufferSize", func(s *spawnpointv1alpha1.ServerTemplate) {
			s.Spec.BufferSize = new(int32(1))
			s.Spec.MinReplicas = new(int32(6))
		}, ""},
		{"minReplicas equal to bufferSize", func(s *spawnpointv1alpha1.ServerTemplate) {
			s.Spec.BufferSize = new(int32(3))
			s.Spec.MinReplicas = new(int32(3))
		}, ""},
		{"minReplicas zero with bufferSize zero", func(s *spawnpointv1alpha1.ServerTemplate) {
			s.Spec.BufferSize = new(int32(0))
			s.Spec.MinReplicas = new(int32(0))
		}, ""},
		{"minReplicas below bufferSize", func(s *spawnpointv1alpha1.ServerTemplate) {
			s.Spec.BufferSize = new(int32(3))
			s.Spec.MinReplicas = new(int32(2))
		}, errMinReplicas},
		{"minReplicas below defaulted bufferSize", func(s *spawnpointv1alpha1.ServerTemplate) { s.Spec.MinReplicas = new(int32(1)) }, errMinReplicas},
		{"minReplicas without a buffer", func(s *spawnpointv1alpha1.ServerTemplate) {
			s.Spec.BufferSize = new(int32(0))
			s.Spec.MinReplicas = new(int32(4))
		}, errMinReplicas},
		{"minReplicas above 100", func(s *spawnpointv1alpha1.ServerTemplate) {
			s.Spec.BufferSize = new(int32(1))
			s.Spec.MinReplicas = new(int32(101))
		}, "spec.minReplicas"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tpl := minimalTemplate(uniqueName("stpl"))
			tc.mutate(tpl)
			expectResult(t, k8sClient.Create(t.Context(), tpl), tc.want)
		})
	}
}

func TestServerTemplateStatusSubresource(t *testing.T) {
	ctx := t.Context()
	tpl := minimalTemplate(uniqueName("stpl-status"))
	tpl.Status.ActiveBuild = "cs2-1"
	if err := k8sClient.Create(ctx, tpl); err != nil {
		t.Fatalf("create: %v", err)
	}
	if tpl.Status.ActiveBuild != "" {
		t.Fatalf("status was written on create: %+v", tpl.Status)
	}

	// A main-resource update must not change the status.
	tpl.Status.ActiveBuild = "cs2-2"
	if err := k8sClient.Update(ctx, tpl); err != nil {
		t.Fatalf("update: %v", err)
	}
	if tpl.Status.ActiveBuild != "" {
		t.Fatalf("status was written through the main resource: %+v", tpl.Status)
	}

	tpl.Status = spawnpointv1alpha1.ServerTemplateStatus{
		ActiveBuild:        exampleBuild,
		FleetRef:           tpl.Name,
		ReadyReplicas:      2,
		AllocatedReplicas:  1,
		ObservedGeneration: tpl.Generation,
		Conditions: []metav1.Condition{{
			Type:               spawnpointv1alpha1.ServerTemplateConditionReady,
			Status:             metav1.ConditionTrue,
			Reason:             "FleetReady",
			LastTransitionTime: metav1.Now(),
		}},
	}
	if err := k8sClient.Status().Update(ctx, tpl); err != nil {
		t.Fatalf("status update: %v", err)
	}
	got := &spawnpointv1alpha1.ServerTemplate{}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(tpl), got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.ActiveBuild != exampleBuild || got.Status.ReadyReplicas != 2 || len(got.Status.Conditions) != 1 {
		t.Fatalf("status not persisted: %+v", got.Status)
	}
}

// TestServerTemplateCPUAsJSONNumber checks the CEL quantity rule with cpu given as a JSON number
// (as in "cpu: 2" in YAML), which the typed client never sends.
func TestServerTemplateCPUAsJSONNumber(t *testing.T) {
	tests := []struct {
		cpu  any
		want string
	}{
		{int64(2), ""},
		{int64(0), errCPU},
		{1.5, "spec.resources.cpu"}, // the int-or-string schema already rejects a float
	}
	for _, tc := range tests {
		t.Run(fmt.Sprint(tc.cpu), func(t *testing.T) {
			obj := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": spawnpointv1alpha1.GroupVersion.String(),
				"kind":       "ServerTemplate",
				"metadata":   map[string]any{"name": uniqueName("stpl-num"), "namespace": testNamespace},
				"spec": map[string]any{
					"game":      "cs2",
					"resources": map[string]any{"cpu": tc.cpu, "memory": "4Gi"},
				},
			}}
			expectResult(t, k8sClient.Create(t.Context(), obj), tc.want)
		})
	}
}
