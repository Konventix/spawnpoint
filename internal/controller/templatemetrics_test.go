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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

var _ = Describe("Template and build metrics", func() {
	var ns string

	BeforeEach(func() {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "tmetrics-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		ns = namespace.Name
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })
	})

	It("reports servers and the installed and latest build per template", func() {
		setBuildPhase(createBuild(ns, "900"), spawnpointv1alpha1.GameBuildPhaseVerified, "")
		setBuildPhase(createBuild(ns, "1000"), spawnpointv1alpha1.GameBuildPhaseVerified, "")
		// The newest build failed: latest is still 5000, so the drift alert sees it.
		setBuildPhase(createBuild(ns, "5000"), spawnpointv1alpha1.GameBuildPhaseFailed, "")

		auto := createTemplate(ns, nil)
		auto.Status.ActiveBuild = "cs2-1000"
		auto.Status.ReadyReplicas = 2
		auto.Status.AllocatedReplicas = 1
		Expect(k8sClient.Status().Update(ctx, auto)).To(Succeed())
		// A deleted active build keeps its ID through the name.
		gone := createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) {
			t.Name = "cs2-old"
			t.Spec.BuildPolicy = spawnpointv1alpha1.BuildPolicyManual
		})
		gone.Status.ActiveBuild = "cs2-800"
		Expect(k8sClient.Status().Update(ctx, gone)).To(Succeed())
		createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) {
			t.Name = "cs2-new"
			t.Spec.BufferSize = new(int32(0))
		})
		createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) {
			t.Name = "cs2-big"
			t.Spec.BufferSize = new(int32(5))
		})
		// A floor above --fleet-max-replicas raises the template's maximum to it.
		createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) {
			t.Name = "cs2-floor"
			t.Spec.BufferSize = new(int32(1))
			t.Spec.MinReplicas = new(int32(4))
		})

		Expect(testutil.CollectAndCompare(NewTemplateCollector(k8sClient, ns, 3), strings.NewReader(`
# HELP spawnpoint_allocated_servers Allocated game servers of a template (status.allocatedReplicas of its Fleet).
# TYPE spawnpoint_allocated_servers gauge
spawnpoint_allocated_servers{template="cs2-big"} 0
spawnpoint_allocated_servers{template="cs2-competitive"} 1
spawnpoint_allocated_servers{template="cs2-floor"} 0
spawnpoint_allocated_servers{template="cs2-new"} 0
spawnpoint_allocated_servers{template="cs2-old"} 0
# HELP spawnpoint_build_installed Steam build ID of the template's active build (status.activeBuild); 0 without an active build.
# TYPE spawnpoint_build_installed gauge
spawnpoint_build_installed{game="cs2",policy="auto",template="cs2-big"} 0
spawnpoint_build_installed{game="cs2",policy="auto",template="cs2-competitive"} 1000
spawnpoint_build_installed{game="cs2",policy="auto",template="cs2-floor"} 0
spawnpoint_build_installed{game="cs2",policy="auto",template="cs2-new"} 0
spawnpoint_build_installed{game="cs2",policy="manual",template="cs2-old"} 800
# HELP spawnpoint_build_latest Highest Steam build ID of all GameBuilds of a game, whatever their phase (the newest the version watcher saw).
# TYPE spawnpoint_build_latest gauge
spawnpoint_build_latest{game="cs2"} 5000
# HELP spawnpoint_builds Number of GameBuilds by game and phase.
# TYPE spawnpoint_builds gauge
spawnpoint_builds{game="cs2",phase="Downloading"} 0
spawnpoint_builds{game="cs2",phase="Failed"} 1
spawnpoint_builds{game="cs2",phase="Pending"} 0
spawnpoint_builds{game="cs2",phase="Snapshotting"} 0
spawnpoint_builds{game="cs2",phase="Verified"} 2
spawnpoint_builds{game="cs2",phase="Verifying"} 0
# HELP spawnpoint_template_buffer_size Ready servers a template asks for (spec.bufferSize); 0 means no idle servers by design.
# TYPE spawnpoint_template_buffer_size gauge
spawnpoint_template_buffer_size{template="cs2-big"} 5
spawnpoint_template_buffer_size{template="cs2-competitive"} 2
spawnpoint_template_buffer_size{template="cs2-floor"} 1
spawnpoint_template_buffer_size{template="cs2-new"} 0
spawnpoint_template_buffer_size{template="cs2-old"} 2
# HELP spawnpoint_template_min_replicas Fewest game servers a template's Fleet holds, Ready and allocated together (spec.minReplicas; 0 without one or with bufferSize 0).
# TYPE spawnpoint_template_min_replicas gauge
spawnpoint_template_min_replicas{template="cs2-big"} 0
spawnpoint_template_min_replicas{template="cs2-competitive"} 0
spawnpoint_template_min_replicas{template="cs2-floor"} 4
spawnpoint_template_min_replicas{template="cs2-new"} 0
spawnpoint_template_min_replicas{template="cs2-old"} 0
# HELP spawnpoint_template_max_servers Most game servers a template's Fleet may grow to (maxReplicas of its FleetAutoscaler: --fleet-max-replicas, at least spec.bufferSize and spec.minReplicas).
# TYPE spawnpoint_template_max_servers gauge
spawnpoint_template_max_servers{template="cs2-big"} 5
spawnpoint_template_max_servers{template="cs2-competitive"} 3
spawnpoint_template_max_servers{template="cs2-floor"} 4
spawnpoint_template_max_servers{template="cs2-new"} 3
spawnpoint_template_max_servers{template="cs2-old"} 3
# HELP spawnpoint_ready_servers Ready game servers of a template (status.readyReplicas of its Fleet).
# TYPE spawnpoint_ready_servers gauge
spawnpoint_ready_servers{template="cs2-big"} 0
spawnpoint_ready_servers{template="cs2-competitive"} 2
spawnpoint_ready_servers{template="cs2-floor"} 0
spawnpoint_ready_servers{template="cs2-new"} 0
spawnpoint_ready_servers{template="cs2-old"} 0
`))).To(Succeed())
	})

	It("observes each finished build phase once", func() {
		t0 := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
		started := metav1.NewTime(t0)
		downloaded := metav1.Condition{Type: spawnpointv1alpha1.GameBuildConditionDownloaded, Status: metav1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(t0.Add(10 * time.Minute))}
		verifying := metav1.Condition{Type: spawnpointv1alpha1.GameBuildConditionVerified, Status: metav1.ConditionUnknown,
			LastTransitionTime: metav1.NewTime(t0.Add(11 * time.Minute))}
		before := map[string]uint64{}
		for _, p := range []string{"Downloading", "Snapshotting", "Verifying", "Total"} {
			before[p] = buildDurationCount(p)
		}

		downloading := &spawnpointv1alpha1.GameBuildStatus{Phase: spawnpointv1alpha1.GameBuildPhaseDownloading, StartedAt: &started}
		snapshotting := &spawnpointv1alpha1.GameBuildStatus{Phase: spawnpointv1alpha1.GameBuildPhaseSnapshotting, StartedAt: &started,
			Conditions: []metav1.Condition{downloaded}}
		verify := &spawnpointv1alpha1.GameBuildStatus{Phase: spawnpointv1alpha1.GameBuildPhaseVerifying, StartedAt: &started,
			Conditions: []metav1.Condition{downloaded, verifying}}
		verified := &spawnpointv1alpha1.GameBuildStatus{Phase: spawnpointv1alpha1.GameBuildPhaseVerified, StartedAt: &started}

		observeBuildPhase(downloading, snapshotting, downloaded.LastTransitionTime.Time)
		observeBuildPhase(snapshotting, snapshotting, t0.Add(time.Hour)) // no transition, nothing observed
		observeBuildPhase(snapshotting, verify, verifying.LastTransitionTime.Time)
		observeBuildPhase(verify, verified, t0.Add(15*time.Minute))

		for _, p := range []string{"Downloading", "Snapshotting", "Verifying", "Total"} {
			Expect(buildDurationCount(p)).To(Equal(before[p]+1), p)
		}
	})
})

// buildDurationCount reads the sample count of spawnpoint_build_duration_seconds{phase}.
func buildDurationCount(phase string) uint64 {
	m := &dto.Metric{}
	ExpectWithOffset(1, buildDuration.WithLabelValues(phase).(interface{ Write(*dto.Metric) error }).Write(m)).To(Succeed())
	return m.GetHistogram().GetSampleCount()
}
