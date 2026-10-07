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

package versionwatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

const (
	testNS       = "cs2"
	branchPublic = "public"
)

func readFixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "app_info_print_730.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBranchBuildID(t *testing.T) {
	info, err := ParseAppInfo(readFixture(t), 730)
	if err != nil {
		t.Fatalf("ParseAppInfo: %v", err)
	}
	tests := []struct {
		branch  string
		want    string
		wantErr string
	}{
		{branch: branchPublic, want: "20412345"},
		{branch: "animgraph_2_beta", want: "20419876"},
		{branch: "1.38.7.3", want: "18802211"},
		{branch: "PUBLIC", want: "20412345"}, // keys are case-insensitive
		{branch: "nope", wantErr: `branch "nope" not found`},
	}
	for _, tc := range tests {
		t.Run(tc.branch, func(t *testing.T) {
			got, err := info.BranchBuildID(tc.branch)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseAppInfoKeepsNestedValues(t *testing.T) {
	info, err := ParseAppInfo(readFixture(t), 730)
	if err != nil {
		t.Fatal(err)
	}
	desc := info.root.Path("depots", "branches", "animgraph_2_beta", "description")
	if desc == nil || desc.Value != `Animgraph 2 beta: "new" movement {test} // not a comment` {
		t.Fatalf("escaped description parsed wrong: %+v", desc)
	}
	exe := info.root.Path("config", "launch", "0", "executable")
	if exe == nil || exe.Value != `game\bin\win64\cs2.exe` {
		t.Fatalf("executable parsed wrong: %+v", exe)
	}
	// The depot manifests also have a "public" entry; it must not be mistaken for the branch.
	if gid := info.root.Path("depots", "731", "manifests", branchPublic, "buildid"); gid != nil {
		t.Fatalf("unexpected buildid in manifests: %+v", gid)
	}
}

func TestParseAppInfoErrors(t *testing.T) {
	fixture := readFixture(t)
	tests := []struct {
		name    string
		output  string
		appID   int32
		wantErr string
	}{
		{name: "other app", output: fixture, appID: 440, wantErr: "no app info block for app 440"},
		{name: "empty", output: "Loading Steam API...OK\n", appID: 730, wantErr: "no app info block"},
		{name: "truncated", output: fixture[:strings.Index(fixture, `"branches"`)], appID: 730, wantErr: "missing '}'"},
		{name: "not a block", output: "\"730\"\n\"x\"\n", appID: 730, wantErr: "not a block"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseAppInfo(tc.output, tc.appID)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestBranchBuildIDInvalid(t *testing.T) {
	out := "\"730\"\n{\n\t\"depots\"\n\t{\n\t\t\"branches\"\n\t\t{\n\t\t\t\"public\"\n\t\t\t{\n\t\t\t\t\"buildid\"\t\t\"12a\"\n\t\t\t}\n" +
		"\t\t\t\"beta\"\n\t\t\t{\n\t\t\t\t\"timeupdated\"\t\t\"1\"\n\t\t\t}\n\t\t}\n\t}\n}\n"
	info, err := ParseAppInfo(out, 730)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := info.BranchBuildID(branchPublic); err == nil || !strings.Contains(err.Error(), "invalid buildid") {
		t.Fatalf("want invalid buildid error, got %v", err)
	}
	if _, err := info.BranchBuildID("beta"); err == nil || !strings.Contains(err.Error(), "has no buildid") {
		t.Fatalf("want missing buildid error, got %v", err)
	}
}

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := spawnpointv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEnsureGameBuild(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()

	created, err := EnsureGameBuild(ctx, c, testNS, spawnpointv1alpha1.GameCS2, 730, branchPublic, "20412345")
	if err != nil || !created {
		t.Fatalf("first call: created=%v err=%v", created, err)
	}
	gb := &spawnpointv1alpha1.GameBuild{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: testNS, Name: "cs2-20412345"}, gb); err != nil {
		t.Fatal(err)
	}
	want := spawnpointv1alpha1.GameBuildSpec{Game: spawnpointv1alpha1.GameCS2, SteamAppID: 730, Branch: branchPublic, BuildID: "20412345"}
	if gb.Spec != want {
		t.Fatalf("spec = %+v, want %+v", gb.Spec, want)
	}
	if gb.Labels[LabelCreatedBy] != "version-watcher" {
		t.Fatalf("missing created-by label: %v", gb.Labels)
	}

	// Second run with the same build: no error, nothing new.
	created, err = EnsureGameBuild(ctx, c, testNS, spawnpointv1alpha1.GameCS2, 730, branchPublic, "20412345")
	if err != nil || created {
		t.Fatalf("second call: created=%v err=%v", created, err)
	}
	list := &spawnpointv1alpha1.GameBuildList{}
	if err := c.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("want 1 GameBuild, got %d", len(list.Items))
	}
}

func TestEnsureGameBuildErrors(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	if _, err := EnsureGameBuild(ctx, c, testNS, spawnpointv1alpha1.GameCS2, 730, branchPublic, "abc"); err == nil {
		t.Fatal("want error for non-numeric build ID")
	}

	forbidden := fake.NewClientBuilder().WithScheme(newScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return apierrors.NewForbidden(schema.GroupResource{Group: "spawnpoint.sxcs.de", Resource: "gamebuilds"}, "cs2-1", errors.New("no"))
		},
	}).Build()
	if _, err := EnsureGameBuild(ctx, forbidden, testNS, spawnpointv1alpha1.GameCS2, 730, branchPublic, "1"); !apierrors.IsForbidden(err) {
		t.Fatalf("want forbidden error passed through, got %v", err)
	}
}

func TestRun(t *testing.T) {
	ctx := context.Background()
	existing := &spawnpointv1alpha1.GameBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "cs2-20412345", Namespace: testNS},
		Spec:       spawnpointv1alpha1.GameBuildSpec{Game: spawnpointv1alpha1.GameCS2, SteamAppID: 730, Branch: branchPublic, BuildID: "20412345"},
	}
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(existing).Build()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	opts := Options{
		AppInfoFile: filepath.Join("testdata", "app_info_print_730.txt"),
		Namespace:   testNS, Game: spawnpointv1alpha1.GameCS2, AppID: 730, Branch: "animgraph_2_beta",
		Now: func() time.Time { return now },
	}
	if err := Run(ctx, c, opts); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: testNS, Name: "cs2-20419876"}, &spawnpointv1alpha1.GameBuild{}); err != nil {
		t.Fatalf("beta build not created: %v", err)
	}
	checkHeartbeat(t, c, Heartbeat{LastSuccess: now, Game: spawnpointv1alpha1.GameCS2, AppID: 730,
		Branch: "animgraph_2_beta", BuildID: "20419876"})

	// The second run updates the heartbeat in place, also when the GameBuild exists.
	now = now.Add(5 * time.Minute)
	opts.Branch = branchPublic
	if err := Run(ctx, c, opts); err != nil {
		t.Fatalf("existing build must not be an error: %v", err)
	}
	checkHeartbeat(t, c, Heartbeat{LastSuccess: now, Game: spawnpointv1alpha1.GameCS2, AppID: 730,
		Branch: branchPublic, BuildID: "20412345"})

	// A failed run leaves the heartbeat alone.
	opts.AppInfoFile = filepath.Join("testdata", "missing.txt")
	opts.Now = func() time.Time { return now.Add(time.Hour) }
	if err := Run(ctx, c, opts); err == nil {
		t.Fatal("want error for missing file")
	}
	checkHeartbeat(t, c, Heartbeat{LastSuccess: now, Game: spawnpointv1alpha1.GameCS2, AppID: 730,
		Branch: branchPublic, BuildID: "20412345"})
}

func checkHeartbeat(t *testing.T, c client.Client, want Heartbeat) {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: HeartbeatConfigMap}, cm); err != nil {
		t.Fatalf("heartbeat ConfigMap: %v", err)
	}
	got, ok := HeartbeatOf(cm)
	if !ok || !got.LastSuccess.Equal(want.LastSuccess) || got.Game != want.Game || got.AppID != want.AppID ||
		got.Branch != want.Branch || got.BuildID != want.BuildID {
		t.Fatalf("heartbeat = %+v (ok %v), want %+v; data %v", got, ok, want, cm.Data)
	}
	if cm.Labels[LabelCreatedBy] != "version-watcher" {
		t.Fatalf("heartbeat labels %v", cm.Labels)
	}
}

func TestHeartbeatOfInvalid(t *testing.T) {
	for _, data := range []map[string]string{nil, {HeartbeatKeyLastSuccess: "yesterday"}} {
		if _, ok := HeartbeatOf(&corev1.ConfigMap{Data: data}); ok {
			t.Errorf("HeartbeatOf(%v) ok, want not ok", data)
		}
	}
}
