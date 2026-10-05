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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

const (
	testGoldenPVC   = "cs2-golden"
	testImage       = "example.org/steamcmd:1"
	testWorkload    = "gameserver"
	testWorkloadKey = "sxcs.de/workload"

	testCS2Image        = "example.org/cs2:1"
	testSpawnpointImage = "example.org/spawnpoint:1"
)

var _ = Describe("GameBuild Controller", func() {
	var (
		ns       string
		recorder *events.FakeRecorder
		r        *GameBuildReconciler
	)

	BeforeEach(func() {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "gb-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		ns = namespace.Name
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })

		recorder = events.NewFakeRecorder(100)
		r = newTestReconciler(recorder)
		createGoldenPVC(ns)
	})

	It("builds a GameBuild up to Verifying with a ready snapshot", func() {
		gb := createBuild(ns, "20412345")

		By("creating the build Job")
		res := reconcileBuild(r, gb)
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		gb = getBuild(gb)
		Expect(gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseDownloading))
		Expect(gb.Status.JobName).To(Equal("cs2-20412345-build"))
		Expect(gb.Status.StartedAt).NotTo(BeNil())
		Expect(gb.Status.ObservedGeneration).To(Equal(gb.Generation))
		expectCondition(gb, spawnpointv1alpha1.GameBuildConditionDownloaded, metav1.ConditionFalse, ReasonJobRunning)

		job := getJob(ns, gb.Status.JobName)
		Expect(metav1.IsControlledBy(job, gb)).To(BeTrue())
		Expect(job.Labels).To(HaveKeyWithValue(LabelGameBuild, gb.Name))
		Expect(*job.Spec.BackoffLimit).To(BeNumerically("<=", 3))
		Expect(*job.Spec.ActiveDeadlineSeconds).To(Equal(int64(3600)))
		Expect(job.Spec.PodFailurePolicy.Rules[0].Action).To(Equal(batchv1.PodFailurePolicyActionFailJob))
		Expect(job.Spec.PodFailurePolicy.Rules[0].OnExitCodes.Values).To(Equal([]int32{exitBuildIDMismatch}))
		pod := job.Spec.Template.Spec
		Expect(pod.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
		Expect(*pod.SecurityContext.RunAsUser).To(Equal(int64(1000)))
		Expect(*pod.SecurityContext.RunAsGroup).To(Equal(int64(1000)))
		Expect(*pod.SecurityContext.FSGroup).To(Equal(int64(1000)))
		Expect(pod.NodeSelector).To(BeEmpty(), "builds stay off the game server node")
		Expect(pod.Tolerations).To(BeEmpty())
		bres := pod.Containers[0].Resources
		Expect(bres.Requests.Cpu().String()).To(Equal("500m"))
		Expect(bres.Requests.Memory().String()).To(Equal("1Gi"))
		Expect(bres.Limits.Memory().String()).To(Equal("2Gi"))
		Expect(bres.Limits).NotTo(HaveKey(corev1.ResourceCPU))
		Expect(pod.Volumes[0].PersistentVolumeClaim.ClaimName).To(Equal(testGoldenPVC))
		Expect(pod.Containers[0].Image).To(Equal(testImage))
		Expect(pod.Containers[0].Env).To(ContainElements(
			corev1.EnvVar{Name: "SPAWNPOINT_APP_ID", Value: "730"},
			corev1.EnvVar{Name: "SPAWNPOINT_BRANCH", Value: "public"},
			corev1.EnvVar{Name: "SPAWNPOINT_BUILD_ID", Value: "20412345"},
		))
		Expect(pod.Containers[0].Command[2]).To(ContainSubstring("+app_update"))
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring(EventBuildJobCreated)))

		By("reconciling again without changes")
		expectNoChange(r, gb)

		By("finishing the Job while its pod still exists")
		buildPod := createBuildPod(ns, job.Name, 0, "buildid 20412345 installed")
		markJobComplete(job)
		downloads := buildDurationCount("Downloading")
		reconcileBuild(r, gb)
		gb = getBuild(gb)
		Expect(gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseSnapshotting))
		Expect(buildDurationCount("Downloading")).To(Equal(downloads+1), "spawnpoint_build_duration_seconds{phase=Downloading}")
		expectCondition(gb, spawnpointv1alpha1.GameBuildConditionDownloaded, metav1.ConditionTrue, ReasonJobSucceeded)
		expectCondition(gb, spawnpointv1alpha1.GameBuildConditionSnapshotReady, metav1.ConditionFalse, ReasonWaitingForBuildPod)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPod), &corev1.Pod{}))).
			To(BeTrue(), "the finished build pod is deleted so the golden PVC is unmounted")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key(ns, gb.Name), &snapshotv1.VolumeSnapshot{}))).
			To(BeTrue(), "no snapshot while the build pod exists")
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring(EventDownloaded)))

		By("taking the snapshot once the pod is gone")
		reconcileBuild(r, gb)
		gb = getBuild(gb)
		Expect(gb.Status.SnapshotName).To(Equal(gb.Name))
		expectCondition(gb, spawnpointv1alpha1.GameBuildConditionSnapshotReady, metav1.ConditionFalse, ReasonSnapshotPending)
		snap := &snapshotv1.VolumeSnapshot{}
		Expect(k8sClient.Get(ctx, key(ns, gb.Name), snap)).To(Succeed())
		Expect(*snap.Spec.Source.PersistentVolumeClaimName).To(Equal(testGoldenPVC))
		Expect(*snap.Spec.VolumeSnapshotClassName).To(Equal("csi-rbd-snap"))
		Expect(snap.OwnerReferences).To(BeEmpty(), "snapshots outlive their GameBuild (spec §6.3)")
		Expect(snap.Annotations).To(HaveKeyWithValue(AnnotationGameBuild, gb.Name))
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring(EventSnapshotCreated)))
		expectNoChange(r, gb)

		By("moving to Verifying with a test pod when the snapshot is ready")
		snap.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true)}
		Expect(k8sClient.Status().Update(ctx, snap)).To(Succeed())
		snapshots := buildDurationCount("Snapshotting")
		res = reconcileBuild(r, gb)
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		gb = getBuild(gb)
		Expect(gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseVerifying))
		Expect(buildDurationCount("Snapshotting")).To(Equal(snapshots + 1))
		expectCondition(gb, spawnpointv1alpha1.GameBuildConditionSnapshotReady, metav1.ConditionTrue, ReasonSnapshotReadyToUse)
		expectCondition(gb, spawnpointv1alpha1.GameBuildConditionVerified, metav1.ConditionUnknown, ReasonVerificationRunning)
		Expect(gb.Status.FinishedAt).To(BeNil())
		Expect(drainEvents(recorder)).To(ContainElements(ContainSubstring(EventSnapshotReady), ContainSubstring(EventVerificationStarted)))
		Expect(k8sClient.Get(ctx, key(ns, verifyName(gb.Name)), &corev1.Pod{})).To(Succeed())

		By("staying in Verifying with exactly one Job and one snapshot")
		expectNoChange(r, gb)
		Expect(countJobs(ns)).To(Equal(1))
		snaps := &snapshotv1.VolumeSnapshotList{}
		Expect(k8sClient.List(ctx, snaps, client.InNamespace(ns))).To(Succeed())
		Expect(snaps.Items).To(HaveLen(1))
	})

	It("fails the build when the Job fails", func() {
		gb := createBuild(ns, "100")
		reconcileBuild(r, gb)
		job := getJob(ns, buildJobName(gb.Name))
		markJobFailed(job, batchv1.JobReasonBackoffLimitExceeded, "Job has reached the specified backoff limit")

		Expect(reconcileBuild(r, gb)).To(Equal(ctrl.Result{}))
		gb = getBuild(gb)
		Expect(gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseFailed))
		Expect(gb.Status.FinishedAt).NotTo(BeNil())
		c := expectCondition(gb, spawnpointv1alpha1.GameBuildConditionDownloaded, metav1.ConditionFalse, ReasonJobFailed)
		Expect(c.Message).To(ContainSubstring("BackoffLimitExceeded"))
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring(EventBuildFailed)))

		expectNoChange(r, gb)
		Expect(countJobs(ns)).To(Equal(1))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key(ns, gb.Name), &snapshotv1.VolumeSnapshot{}))).To(BeTrue())
	})

	It("fails with BuildIDMismatch when Steam installed another build", func() {
		gb := createBuild(ns, "200")
		reconcileBuild(r, gb)
		job := getJob(ns, buildJobName(gb.Name))
		createBuildPod(ns, job.Name, exitBuildIDMismatch,
			"installed buildid 201 does not match requested buildid 200 (Steam has moved on to another build)")
		markJobFailed(job, batchv1.JobReasonPodFailurePolicy,
			"Container build for pod x failed with exit code 3 matching FailJob rule at index 0")

		reconcileBuild(r, gb)
		gb = getBuild(gb)
		Expect(gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseFailed))
		c := expectCondition(gb, spawnpointv1alpha1.GameBuildConditionDownloaded, metav1.ConditionFalse, ReasonBuildIDMismatch)
		Expect(c.Message).To(ContainSubstring("installed buildid 201 does not match requested buildid 200"))
		expectNoChange(r, gb)
	})

	It("runs only one build Job at a time, oldest build first", func() {
		first := createBuild(ns, "300")
		reconcileBuild(r, first)
		Expect(getBuild(first).Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseDownloading))

		second := createBuild(ns, "400")
		third := createBuild(ns, "500")
		for _, gb := range []*spawnpointv1alpha1.GameBuild{third, second} {
			res := reconcileBuild(r, gb)
			Expect(res.RequeueAfter).To(BeNumerically(">", 0))
			got := getBuild(gb)
			Expect(got.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhasePending))
			c := expectCondition(got, spawnpointv1alpha1.GameBuildConditionDownloaded, metav1.ConditionFalse, ReasonWaitingForGoldenPVC)
			Expect(c.Message).To(ContainSubstring("cs2-300"))
			expectNoChange(r, got)
		}
		Expect(countJobs(ns)).To(Equal(1))

		By("the first build releasing the PVC once its snapshot is ready")
		markJobComplete(getJob(ns, buildJobName(first.Name)))
		reconcileBuild(r, first) // Snapshotting, snapshot created
		Expect(getBuild(first).Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseSnapshotting))
		reconcileBuild(r, third)
		Expect(countJobs(ns)).To(Equal(1), "no new Job while the first build is snapshotting")
		snap := &snapshotv1.VolumeSnapshot{}
		Expect(k8sClient.Get(ctx, key(ns, first.Name), snap)).To(Succeed())
		snap.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true)}
		Expect(k8sClient.Status().Update(ctx, snap)).To(Succeed())
		reconcileBuild(r, first)
		Expect(getBuild(first).Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseVerifying))

		By("the older of the waiting builds going next")
		reconcileBuild(r, third)
		got := getBuild(third)
		Expect(got.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhasePending))
		Expect(meta.FindStatusCondition(got.Status.Conditions, spawnpointv1alpha1.GameBuildConditionDownloaded).Message).
			To(ContainSubstring("older build cs2-400"))
		reconcileBuild(r, second)
		Expect(getBuild(second).Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseDownloading))
		Expect(countJobs(ns)).To(Equal(2))
	})

	It("waits while the golden PVC is missing", func() {
		// envtest has no PVC protection controller to finish a deletion, so point at another PVC.
		r.Config.GoldenPVC = "does-not-exist"
		gb := createBuild(ns, "600")
		res := reconcileBuild(r, gb)
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		gb = getBuild(gb)
		Expect(gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhasePending))
		expectCondition(gb, spawnpointv1alpha1.GameBuildConditionDownloaded, metav1.ConditionFalse, ReasonGoldenPVCMissing)
		Expect(countJobs(ns)).To(Equal(0))
	})

	It("fails the build when the snapshot reports an error", func() {
		gb := createBuild(ns, "700")
		reconcileBuild(r, gb)
		markJobComplete(getJob(ns, buildJobName(gb.Name)))
		reconcileBuild(r, gb)
		snap := &snapshotv1.VolumeSnapshot{}
		Expect(k8sClient.Get(ctx, key(ns, gb.Name), snap)).To(Succeed())
		snap.Status = &snapshotv1.VolumeSnapshotStatus{
			ReadyToUse: new(false),
			Error:      &snapshotv1.VolumeSnapshotError{Message: new("rbd: snapshot quota exceeded")},
		}
		Expect(k8sClient.Status().Update(ctx, snap)).To(Succeed())

		reconcileBuild(r, gb)
		gb = getBuild(gb)
		Expect(gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseFailed))
		c := expectCondition(gb, spawnpointv1alpha1.GameBuildConditionSnapshotReady, metav1.ConditionFalse, ReasonSnapshotFailed)
		Expect(c.Message).To(ContainSubstring("snapshot quota exceeded"))
		Expect(gb.Status.FinishedAt).NotTo(BeNil())
	})

	It("refuses a foreign snapshot with the build's name", func() {
		Expect(k8sClient.Create(ctx, &snapshotv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{Name: "cs2-800", Namespace: ns},
			Spec: snapshotv1.VolumeSnapshotSpec{
				Source: snapshotv1.VolumeSnapshotSource{PersistentVolumeClaimName: new("something-else")},
			},
		})).To(Succeed())
		gb := createBuild(ns, "800")
		reconcileBuild(r, gb)
		markJobComplete(getJob(ns, buildJobName(gb.Name)))
		reconcileBuild(r, gb)
		gb = getBuild(gb)
		Expect(gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseFailed))
		expectCondition(gb, spawnpointv1alpha1.GameBuildConditionSnapshotReady, metav1.ConditionFalse, ReasonSnapshotConflict)
	})

	It("leaves the snapshot behind and never adopts an old Job when a GameBuild is deleted", func() {
		gb := createBuild(ns, "900")
		reconcileBuild(r, gb)
		job := getJob(ns, buildJobName(gb.Name))
		ref := metav1.GetControllerOf(job)
		Expect(ref).NotTo(BeNil())
		Expect(ref.UID).To(Equal(gb.UID))
		Expect(*ref.BlockOwnerDeletion).To(BeTrue(), "garbage collection removes the Job with the GameBuild")
		markJobComplete(job)
		reconcileBuild(r, gb)
		snap := &snapshotv1.VolumeSnapshot{}
		Expect(k8sClient.Get(ctx, key(ns, gb.Name), snap)).To(Succeed())

		By("deleting the GameBuild")
		Expect(k8sClient.Delete(ctx, gb)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(gb), &spawnpointv1alpha1.GameBuild{}))).
			To(BeTrue(), "no finalizer holds the GameBuild")
		Expect(reconcileBuild(r, gb)).To(Equal(ctrl.Result{}))
		Expect(k8sClient.Get(ctx, key(ns, gb.Name), snap)).To(Succeed())
		Expect(snap.DeletionTimestamp).To(BeNil())

		By("recreating it while the old Job still waits for garbage collection (envtest has none)")
		again := createBuild(ns, "900")
		res := reconcileBuild(r, again)
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		got := getBuild(again)
		Expect(got.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhasePending))
		expectCondition(got, spawnpointv1alpha1.GameBuildConditionDownloaded, metav1.ConditionFalse, ReasonJobConflict)
		Expect(metav1.IsControlledBy(getJob(ns, job.Name), got)).To(BeFalse())
	})
})

// newTestReconciler returns a reconciler talking to envtest without a cache.
func newTestReconciler(recorder *events.FakeRecorder) *GameBuildReconciler {
	tolerations, err := ParseTolerations(DefaultVerifyTolerations)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return &GameBuildReconciler{
		Client:    k8sClient,
		APIReader: k8sClient,
		Scheme:    scheme.Scheme,
		Recorder:  recorder,
		Config: BuildConfig{
			GoldenPVC:           testGoldenPVC,
			VolumeSnapshotClass: "csi-rbd-snap",
			SteamCMDImage:       testImage,
			// The build Job has no placement (default); the test pod runs on the game server node.
			BuildCPURequest:    resource.MustParse(DefaultBuildCPURequest),
			BuildMemoryRequest: resource.MustParse(DefaultBuildMemoryRequest),
			BuildMemoryLimit:   resource.MustParse(DefaultBuildMemoryLimit),
			VerifyNodeSelector: map[string]string{testWorkloadKey: testWorkload},
			VerifyTolerations:  tolerations,
			JobDeadline:        time.Hour,
			SnapshotTimeout:    30 * time.Minute,
			CS2Image:           testCS2Image,
			SpawnpointImage:    testSpawnpointImage,
			VerifyStorageClass: "ceph-rbd",
			VerifyTimeout:      15 * time.Minute,
			VerifyCPU:          resource.MustParse("2"),
			VerifyMemory:       resource.MustParse("4Gi"),
			ImagePullSecrets:   testPullSecrets,
			LogArgs:            testLogArgs,
		},
	}
}

func key(ns, name string) types.NamespacedName {
	return types.NamespacedName{Namespace: ns, Name: name}
}

func createGoldenPVC(ns string) {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: testGoldenPVC, Namespace: ns},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, pvc)).To(Succeed())
}

func createBuild(ns, buildID string) *spawnpointv1alpha1.GameBuild {
	gb := &spawnpointv1alpha1.GameBuild{
		ObjectMeta: metav1.ObjectMeta{Name: spawnpointv1alpha1.GameBuildName(spawnpointv1alpha1.GameCS2, buildID), Namespace: ns},
		Spec: spawnpointv1alpha1.GameBuildSpec{
			Game: spawnpointv1alpha1.GameCS2, SteamAppID: 730, BuildID: buildID,
		},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, gb)).To(Succeed())
	return gb
}

func reconcileBuild(r *GameBuildReconciler, gb *spawnpointv1alpha1.GameBuild) ctrl.Result {
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gb)})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return res
}

func getBuild(gb *spawnpointv1alpha1.GameBuild) *spawnpointv1alpha1.GameBuild {
	got := &spawnpointv1alpha1.GameBuild{}
	ExpectWithOffset(1, k8sClient.Get(ctx, client.ObjectKeyFromObject(gb), got)).To(Succeed())
	return got
}

func getJob(ns, name string) *batchv1.Job {
	job := &batchv1.Job{}
	ExpectWithOffset(1, k8sClient.Get(ctx, key(ns, name), job)).To(Succeed())
	return job
}

func countJobs(ns string) int {
	jobs := &batchv1.JobList{}
	ExpectWithOffset(1, k8sClient.List(ctx, jobs, client.InNamespace(ns))).To(Succeed())
	return len(jobs.Items)
}

// expectNoChange reconciles once more and checks that neither the GameBuild nor its children
// changed (spec §16 rule 3).
func expectNoChange(r *GameBuildReconciler, gb *spawnpointv1alpha1.GameBuild) {
	before := getBuild(gb)
	jobsBefore := countJobs(gb.Namespace)
	recorder := r.Recorder.(*events.FakeRecorder)
	drainEvents(recorder)
	reconcileBuild(r, gb)
	after := getBuild(gb)
	ExpectWithOffset(1, after.ResourceVersion).To(Equal(before.ResourceVersion), "status changed on a second reconcile")
	ExpectWithOffset(1, countJobs(gb.Namespace)).To(Equal(jobsBefore))
	ExpectWithOffset(1, drainEvents(recorder)).To(BeEmpty(), "events on a second reconcile")
}

func drainEvents(recorder *events.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-recorder.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func expectCondition(gb *spawnpointv1alpha1.GameBuild, condType string, status metav1.ConditionStatus, reason string) *metav1.Condition {
	c := meta.FindStatusCondition(gb.Status.Conditions, condType)
	ExpectWithOffset(1, c).NotTo(BeNil(), "condition %s missing", condType)
	ExpectWithOffset(1, c.Status).To(Equal(status), "condition %s: %s", condType, c.Message)
	ExpectWithOffset(1, c.Reason).To(Equal(reason), "condition %s: %s", condType, c.Message)
	ExpectWithOffset(1, c.ObservedGeneration).To(Equal(gb.Generation))
	return c
}

// createBuildPod creates a pod as the Job controller would and gives its build container a
// terminated state. It is not scheduled, so deleting it removes it at once.
func createBuildPod(ns, jobName string, exitCode int32, message string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: jobName + "-",
			Namespace:    ns,
			Labels:       map[string]string{batchv1.JobNameLabel: jobName},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{{Name: buildContainer, Image: testImage}},
		},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, pod)).To(Succeed())
	phase := corev1.PodSucceeded
	if exitCode != 0 {
		phase = corev1.PodFailed
	}
	pod.Status = corev1.PodStatus{
		Phase: phase,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name:  buildContainer,
			Image: testImage,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode, Message: message}},
		}},
	}
	ExpectWithOffset(1, k8sClient.Status().Update(ctx, pod)).To(Succeed())
	return pod
}

// markJobComplete sets the status the Job controller writes for a finished Job.
func markJobComplete(job *batchv1.Job) {
	now := metav1.Now()
	start := metav1.NewTime(now.Add(-time.Minute))
	job.Status = batchv1.JobStatus{
		StartTime:      &start,
		CompletionTime: &now,
		Succeeded:      1,
		Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now, LastProbeTime: now, Reason: batchv1.JobReasonCompletionsReached},
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now, LastProbeTime: now, Reason: batchv1.JobReasonCompletionsReached},
		},
	}
	ExpectWithOffset(1, k8sClient.Status().Update(ctx, job)).To(Succeed())
}

// markJobFailed sets the status the Job controller writes for a failed Job.
func markJobFailed(job *batchv1.Job, reason, message string) {
	now := metav1.Now()
	start := metav1.NewTime(now.Add(-time.Minute))
	job.Status = batchv1.JobStatus{
		StartTime: &start,
		Failed:    1,
		Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, LastTransitionTime: now, LastProbeTime: now, Reason: reason, Message: message},
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: now, LastProbeTime: now, Reason: reason, Message: message},
		},
	}
	ExpectWithOffset(1, k8sClient.Status().Update(ctx, job)).To(Succeed())
}
