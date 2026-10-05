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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

var _ = Describe("Build retention", func() {
	var (
		ns       string
		recorder *events.FakeRecorder
		r        *BuildRetentionReconciler
		now      time.Time
	)

	BeforeEach(func() {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "retention-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		ns = namespace.Name
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })

		recorder = events.NewFakeRecorder(100)
		now = time.Now()
		r = &BuildRetentionReconciler{
			Client: k8sClient, Recorder: recorder,
			Keep: 2, Grace: 24 * time.Hour,
			Now: func() time.Time { return now },
		}
	})

	reconcileRetention := func() ctrl.Result {
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(ns, string(spawnpointv1alpha1.GameCS2))})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return res
	}
	// finished creates a GameBuild in phase with its own snapshot, finished age ago.
	finished := func(buildID string, phase spawnpointv1alpha1.GameBuildPhase, age time.Duration) *spawnpointv1alpha1.GameBuild {
		gb := createBuild(ns, buildID)
		createBuildSnapshot(ns, gb.Name, gb.Name)
		got := getBuild(gb)
		got.Status.Phase = phase
		got.Status.SnapshotName = gb.Name
		t := metav1.NewTime(now.Add(-age))
		got.Status.FinishedAt = &t
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, got)).To(Succeed())
		return got
	}
	exists := func(gb *spawnpointv1alpha1.GameBuild) bool {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(gb), &spawnpointv1alpha1.GameBuild{})
		if apierrors.IsNotFound(err) {
			return false
		}
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return true
	}
	snapshotExists := func(name string) bool {
		err := k8sClient.Get(ctx, key(ns, name), &snapshotv1.VolumeSnapshot{})
		if apierrors.IsNotFound(err) {
			return false
		}
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return true
	}
	deletedCount := func(phase spawnpointv1alpha1.GameBuildPhase) float64 {
		return testutil.ToFloat64(buildsDeleted.WithLabelValues(string(spawnpointv1alpha1.GameCS2), string(phase)))
	}

	It("keeps the newest Verified builds and deletes older ones with their snapshot", func() {
		old := finished("100", spawnpointv1alpha1.GameBuildPhaseVerified, 72*time.Hour)
		older := finished("90", spawnpointv1alpha1.GameBuildPhaseVerified, 96*time.Hour)
		keep1 := finished("200", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		keep2 := finished("300", spawnpointv1alpha1.GameBuildPhaseVerified, 30*time.Hour)
		before := deletedCount(spawnpointv1alpha1.GameBuildPhaseVerified)

		res := reconcileRetention()
		Expect(res.RequeueAfter).To(Equal(buildRetentionInterval))
		Expect(exists(old)).To(BeFalse())
		Expect(exists(older)).To(BeFalse())
		Expect(snapshotExists(old.Name)).To(BeFalse(), "the snapshot goes with its build")
		Expect(snapshotExists(older.Name)).To(BeFalse())
		Expect(exists(keep1)).To(BeTrue())
		Expect(exists(keep2)).To(BeTrue())
		Expect(snapshotExists(keep1.Name)).To(BeTrue())
		Expect(deletedCount(spawnpointv1alpha1.GameBuildPhaseVerified)).To(Equal(before+2), "spawnpoint_builds_deleted_total")
		evs := drainEvents(recorder)
		Expect(evs).To(HaveLen(2))
		Expect(evs).To(HaveEach(ContainSubstring(EventBuildDeleted)))

		By("reconciling again without changes")
		reconcileRetention()
		Expect(exists(keep1)).To(BeTrue())
		Expect(exists(keep2)).To(BeTrue())
		Expect(drainEvents(recorder)).To(BeEmpty())
		Expect(deletedCount(spawnpointv1alpha1.GameBuildPhaseVerified)).To(Equal(before + 2))
	})

	It("waits for the grace period and requeues when it ends", func() {
		finished("300", spawnpointv1alpha1.GameBuildPhaseVerified, time.Hour)
		finished("200", spawnpointv1alpha1.GameBuildPhaseVerified, time.Hour)
		young := finished("100", spawnpointv1alpha1.GameBuildPhaseVerified, 23*time.Hour)
		failed := finished("150", spawnpointv1alpha1.GameBuildPhaseFailed, 20*time.Hour)

		res := reconcileRetention()
		Expect(exists(young)).To(BeTrue())
		Expect(exists(failed)).To(BeTrue())
		Expect(res.RequeueAfter).To(BeNumerically("~", time.Hour, time.Second), "the young build's grace ends in an hour")

		now = now.Add(time.Hour + time.Second)
		res = reconcileRetention()
		Expect(exists(young)).To(BeFalse())
		Expect(exists(failed)).To(BeTrue())
		Expect(res.RequeueAfter).To(Equal(buildRetentionInterval), "the failed build waits 3h more, capped at the interval")

		now = now.Add(3 * time.Hour)
		reconcileRetention()
		Expect(exists(failed)).To(BeFalse())
		Expect(snapshotExists(failed.Name)).To(BeFalse())
	})

	It("keeps active, promoted and running builds", func() {
		finished("500", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		finished("400", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		active := finished("100", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		promoted := finished("110", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		labelled := finished("120", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		cloned := finished("130", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		unused := finished("140", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)

		tpl := createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) {
			t.Spec.BuildPolicy = spawnpointv1alpha1.BuildPolicyManual
			t.Spec.PromotedBuild = promoted.Name
		})
		tpl.Status.ActiveBuild = active.Name
		Expect(k8sClient.Status().Update(ctx, tpl)).To(Succeed())

		gs := createGameServer(ns, testTemplate, "cs2-competitive-label")
		gs.Labels[spawnpointv1alpha1.LabelGameBuild] = labelled.Name
		Expect(k8sClient.Update(ctx, gs)).To(Succeed())
		// A GameServer without the label (e.g. a long build name) still holds its clone's snapshot.
		clone := createGameServer(ns, testTemplate, "cs2-competitive-clone")
		clone.Spec.Template.Spec.Volumes = []corev1.Volume{{
			Name: "game",
			VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{
				VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					DataSource: &corev1.TypedLocalObjectReference{
						APIGroup: new(snapshotv1.GroupName), Kind: "VolumeSnapshot", Name: cloned.Name,
					},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
					},
				}},
			}},
		}}
		Expect(k8sClient.Update(ctx, clone)).To(Succeed())

		reconcileRetention()
		Expect(exists(active)).To(BeTrue(), "active build of a template")
		Expect(exists(promoted)).To(BeTrue(), "promoted build of a template")
		Expect(exists(labelled)).To(BeTrue(), "build a GameServer runs")
		Expect(exists(cloned)).To(BeTrue(), "build whose snapshot a GameServer clones")
		Expect(exists(unused)).To(BeFalse())

		By("deleting the GameServer frees its build")
		Expect(k8sClient.Delete(ctx, gs)).To(Succeed())
		reconcileRetention()
		Expect(exists(labelled)).To(BeFalse())
		Expect(exists(active)).To(BeTrue())
	})

	It("deletes old Failed builds but keeps the newest build and builds in progress", func() {
		finished("100", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		oldFailed := finished("150", spawnpointv1alpha1.GameBuildPhaseFailed, 48*time.Hour)
		downloading := finished("160", spawnpointv1alpha1.GameBuildPhaseDownloading, 48*time.Hour)
		verifying := finished("170", spawnpointv1alpha1.GameBuildPhaseVerifying, 48*time.Hour)
		pending := createBuild(ns, "180")
		// The newest build failed: deleting it would only make the version watcher create it again
		// and hide the failure from SpawnpointBuildDrift.
		newest := finished("900", spawnpointv1alpha1.GameBuildPhaseFailed, 48*time.Hour)
		before := deletedCount(spawnpointv1alpha1.GameBuildPhaseFailed)

		reconcileRetention()
		Expect(exists(oldFailed)).To(BeFalse())
		Expect(snapshotExists(oldFailed.Name)).To(BeFalse())
		Expect(deletedCount(spawnpointv1alpha1.GameBuildPhaseFailed)).To(Equal(before + 1))
		Expect(exists(newest)).To(BeTrue(), "newest build of the game")
		Expect(exists(downloading)).To(BeTrue(), "in progress")
		Expect(exists(verifying)).To(BeTrue(), "in progress")
		Expect(exists(pending)).To(BeTrue(), "in progress")
	})

	It("leaves a snapshot that belongs to someone else", func() {
		finished("300", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		finished("200", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		gb := createBuild(ns, "100")
		createBuildSnapshot(ns, gb.Name, "someone-else")
		got := getBuild(gb)
		got.Status.Phase = spawnpointv1alpha1.GameBuildPhaseFailed
		t := metav1.NewTime(now.Add(-48 * time.Hour))
		got.Status.FinishedAt = &t
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())

		reconcileRetention()
		Expect(exists(gb)).To(BeFalse())
		Expect(snapshotExists(gb.Name)).To(BeTrue(), "foreign snapshot of the same name")
	})

	It("re-reads the templates past the cache before deleting a build", func() {
		finished("300", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		finished("200", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		promoted := finished("100", spawnpointv1alpha1.GameBuildPhaseVerified, 48*time.Hour)
		// The cache has not seen the promotion yet: it lists no templates.
		r.Client = staleTemplates{k8sClient}
		r.APIReader = k8sClient
		createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) {
			t.Spec.BuildPolicy = spawnpointv1alpha1.BuildPolicyManual
			t.Spec.PromotedBuild = promoted.Name
		})

		reconcileRetention()
		Expect(exists(promoted)).To(BeTrue(), "promoted since the cache read")
		Expect(snapshotExists(promoted.Name)).To(BeTrue(), "its snapshot stays")
	})

	It("does nothing with keep 0", func() {
		r.Keep = 0
		old := finished("100", spawnpointv1alpha1.GameBuildPhaseVerified, 480*time.Hour)
		finished("200", spawnpointv1alpha1.GameBuildPhaseVerified, 480*time.Hour)
		Expect(reconcileRetention()).To(Equal(ctrl.Result{}))
		Expect(exists(old)).To(BeTrue())
	})

	It("maps GameBuilds and templates to their game", func() {
		gb := &spawnpointv1alpha1.GameBuild{ObjectMeta: metav1.ObjectMeta{Namespace: "cs2", Name: "cs2-1"},
			Spec: spawnpointv1alpha1.GameBuildSpec{Game: spawnpointv1alpha1.GameCS2}}
		Expect(byGame(ctx, gb)).To(ConsistOf(ctrl.Request{NamespacedName: key("cs2", "cs2")}))
		tpl := &spawnpointv1alpha1.ServerTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: "cs2", Name: "t"},
			Spec: spawnpointv1alpha1.ServerTemplateSpec{Game: spawnpointv1alpha1.GameCS2}}
		Expect(byGame(ctx, tpl)).To(ConsistOf(ctrl.Request{NamespacedName: key("cs2", "cs2")}))
		Expect(byGame(ctx, &corev1.Pod{})).To(BeEmpty())
	})
})

// staleTemplates is a client whose ServerTemplate lists are empty, like a cache that has not seen
// a template change yet.
type staleTemplates struct{ client.Client }

func (c staleTemplates) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*spawnpointv1alpha1.ServerTemplateList); ok {
		return nil
	}
	return c.Client.List(ctx, list, opts...)
}

// createBuildSnapshot creates a VolumeSnapshot as the GameBuild controller does: no owner
// reference, annotation spawnpoint.sxcs.de/gamebuild naming the build (owner).
func createBuildSnapshot(ns, name, owner string) {
	snap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns,
			Labels:      map[string]string{LabelGameBuild: owner},
			Annotations: map[string]string{AnnotationGameBuild: owner},
		},
		Spec: snapshotv1.VolumeSnapshotSpec{
			Source:                  snapshotv1.VolumeSnapshotSource{PersistentVolumeClaimName: new(testGoldenPVC)},
			VolumeSnapshotClassName: new("csi-rbd-snap"),
		},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, snap)).To(Succeed())
}
