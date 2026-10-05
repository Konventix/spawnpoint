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
	"encoding/hex"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/verifier"
)

var _ = Describe("GameBuild verification", func() {
	var (
		ns       string
		recorder *events.FakeRecorder
		r        *GameBuildReconciler
	)

	BeforeEach(func() {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "gbv-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		ns = namespace.Name
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })
		recorder = events.NewFakeRecorder(100)
		r = newTestReconciler(recorder)
		createGoldenPVC(ns)
	})

	// toVerifying runs a build through the build Job and snapshot into Verifying.
	toVerifying := func(buildID string, restoreSize *resource.Quantity) *spawnpointv1alpha1.GameBuild {
		gb := createBuild(ns, buildID)
		reconcileBuild(r, gb)
		markJobComplete(getJob(ns, buildJobName(gb.Name)))
		reconcileBuild(r, gb)
		snap := &snapshotv1.VolumeSnapshot{}
		ExpectWithOffset(1, k8sClient.Get(ctx, key(ns, gb.Name), snap)).To(Succeed())
		snap.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true), RestoreSize: restoreSize}
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, snap)).To(Succeed())
		reconcileBuild(r, gb)
		gb = getBuild(gb)
		ExpectWithOffset(1, gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseVerifying))
		return gb
	}

	It("starts one test pod on a clone of the snapshot and verifies the build", func() {
		size := resource.MustParse("100Gi")
		gb := toVerifying("1000", &size)
		expectCondition(gb, spawnpointv1alpha1.GameBuildConditionVerified, metav1.ConditionUnknown, ReasonVerificationRunning)
		evts := drainEvents(recorder)
		Expect(evts).To(ContainElement(ContainSubstring(EventVerificationStarted)))

		By("creating the RCON Secret owned by the build")
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, key(ns, "cs2-1000-verify"), secret)).To(Succeed())
		Expect(metav1.IsControlledBy(secret, gb)).To(BeTrue())
		Expect(*secret.Immutable).To(BeTrue())
		password := string(secret.Data[rconPasswordKey])
		Expect(password).To(HaveLen(32))
		_, err := hex.DecodeString(password)
		Expect(err).NotTo(HaveOccurred())

		By("creating the entry.sh ConfigMap without owner")
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, key(ns, EntryConfigMapName), cm)).To(Succeed())
		Expect(cm.OwnerReferences).To(BeEmpty())
		Expect(cm.Data[entryConfigMapKey]).To(Equal(cs2EntryScript))
		Expect(cm.Data[entryConfigMapKey]).To(ContainSubstring(`CS2_SKIP_UPDATE:-0}" == "1"`))

		By("creating the test pod")
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key(ns, "cs2-1000-verify"), pod)).To(Succeed())
		Expect(metav1.IsControlledBy(pod, gb)).To(BeTrue())
		Expect(pod.Labels).To(HaveKeyWithValue(LabelGameBuild, gb.Name))
		Expect(pod.Labels).To(HaveKeyWithValue(LabelComponent, ComponentVerify))
		spec := pod.Spec
		Expect(spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
		Expect(*spec.AutomountServiceAccountToken).To(BeFalse())
		Expect(spec.ImagePullSecrets).To(Equal(testPullSecrets), "the verifier runs the private Spawnpoint image")
		Expect(*spec.SecurityContext.RunAsUser).To(Equal(int64(1000)))
		Expect(*spec.SecurityContext.FSGroup).To(Equal(int64(1000)))
		Expect(spec.NodeSelector).To(HaveKeyWithValue(testWorkloadKey, testWorkload))
		Expect(spec.Tolerations).To(ContainElement(corev1.Toleration{
			Key: testWorkloadKey, Operator: corev1.TolerationOpEqual, Value: testWorkload, Effect: corev1.TaintEffectNoSchedule,
		}))
		Expect(pod.Status.QOSClass).To(Equal(corev1.PodQOSGuaranteed))

		Expect(spec.Containers).To(HaveLen(2))
		server, check := spec.Containers[0], spec.Containers[1]
		Expect(server.Name).To(Equal(cs2Container))
		Expect(server.Image).To(Equal(testCS2Image))
		Expect(server.Env).To(ContainElements(
			corev1.EnvVar{Name: "CS2_SKIP_UPDATE", Value: "1"},
			corev1.EnvVar{Name: "CS2_SERVER_HIBERNATE", Value: "0"},
			corev1.EnvVar{Name: "CS2_LAN", Value: "1"},
			rconPasswordEnv("CS2_RCONPW", secret.Name),
		))
		Expect(server.Resources.Requests).To(Equal(server.Resources.Limits))
		Expect(server.Resources.Limits.Cpu().String()).To(Equal("2"))
		Expect(server.Resources.Limits.Memory().String()).To(Equal("4Gi"))
		Expect(server.VolumeMounts).To(ContainElements(
			corev1.VolumeMount{Name: gameVolume, MountPath: "/home/steam/cs2-dedicated"},
			corev1.VolumeMount{Name: entryVolume, MountPath: "/home/steam/entry.sh", SubPath: "entry.sh", ReadOnly: true},
		))
		Expect(check.Name).To(Equal(verifierContainer))
		Expect(check.Image).To(Equal(testSpawnpointImage))
		Expect(check.Args).To(Equal([]string{"--role=build-verifier", "--rcon-address=127.0.0.1:27015", "--rcon-timeout=13m30s",
			"--zap-devel=false", "--zap-encoder=json"}))
		Expect(check.Env).To(Equal([]corev1.EnvVar{rconPasswordEnv(verifier.PasswordEnv, secret.Name)}))
		Expect(check.Resources.Requests).To(Equal(check.Resources.Limits))

		claim := spec.Volumes[0].Ephemeral.VolumeClaimTemplate.Spec
		Expect(*claim.StorageClassName).To(Equal("ceph-rbd"))
		Expect(claim.DataSource.Kind).To(Equal("VolumeSnapshot"))
		Expect(*claim.DataSource.APIGroup).To(Equal("snapshot.storage.k8s.io"))
		Expect(claim.DataSource.Name).To(Equal(gb.Status.SnapshotName))
		Expect(claim.Resources.Requests.Storage().String()).To(Equal("100Gi"))
		Expect(spec.Volumes[1].ConfigMap.Name).To(Equal(EntryConfigMapName))

		By("reconciling again without duplicates")
		expectNoChange(r, gb)
		expectVerifyObjects(ns, 1)

		By("starting a new test pod when the old one disappears")
		Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		reconcileBuild(r, gb)
		again := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key(ns, pod.Name), again)).To(Succeed())
		Expect(again.UID).NotTo(Equal(pod.UID))
		expectVerifyObjects(ns, 1)

		By("passing when the verifier reports a version")
		setVerifierResult(again, 0, `{"version":"1.40.2.1","raw":"Protocol version 14062 [1460/1460]\nExe version 1.40.2.1 (csgo)"}`)
		Expect(reconcileBuild(r, gb)).To(Equal(ctrl.Result{}))
		gb = getBuild(gb)
		Expect(gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseVerified))
		Expect(gb.Status.ReportedVersion).To(Equal("1.40.2.1"))
		Expect(gb.Status.FinishedAt).NotTo(BeNil())
		c := expectCondition(gb, spawnpointv1alpha1.GameBuildConditionVerified, metav1.ConditionTrue, ReasonVerificationSucceeded)
		Expect(c.Message).To(ContainSubstring("Exe version 1.40.2.1 (csgo)"))
		evts = drainEvents(recorder)
		Expect(evts).To(ContainElement(ContainSubstring(EventBuildVerified)))

		By("never exposing the RCON password")
		for _, e := range evts {
			Expect(e).NotTo(ContainSubstring(password))
		}
		for _, cond := range gb.Status.Conditions {
			Expect(cond.Message).NotTo(ContainSubstring(password))
		}

		By("removing the test pod and the Secret, keeping the ConfigMap")
		expectVerifyObjects(ns, 0)
		Expect(k8sClient.Get(ctx, key(ns, EntryConfigMapName), cm)).To(Succeed())
		expectNoChange(r, gb)
	})

	It("fails when the verifier reports an error", func() {
		gb := toVerifying("1100", nil)
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key(ns, verifyName(gb.Name)), pod)).To(Succeed())
		By("sizing the clone like the golden PVC without a restore size")
		Expect(pod.Spec.Volumes[0].Ephemeral.VolumeClaimTemplate.Spec.Resources.Requests.Storage().String()).To(Equal("1Gi"))

		setVerifierResult(pod, 1, `{"error":"no RCON version answer within 13m30s after 400 attempts, last error: connection refused"}`)
		reconcileBuild(r, gb)
		gb = getBuild(gb)
		Expect(gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseFailed))
		Expect(gb.Status.ReportedVersion).To(BeEmpty())
		Expect(gb.Status.FinishedAt).NotTo(BeNil())
		c := expectCondition(gb, spawnpointv1alpha1.GameBuildConditionVerified, metav1.ConditionFalse, ReasonVerificationFailed)
		Expect(c.Message).To(ContainSubstring("connection refused"))
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring(EventBuildFailed)))
		expectVerifyObjects(ns, 0)
		expectNoChange(r, gb)
	})

	It("fails when the verifier exits without a result", func() {
		gb := toVerifying("1150", nil)
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key(ns, verifyName(gb.Name)), pod)).To(Succeed())
		setVerifierResult(pod, 2, "")
		reconcileBuild(r, gb)
		gb = getBuild(gb)
		c := expectCondition(gb, spawnpointv1alpha1.GameBuildConditionVerified, metav1.ConditionFalse, ReasonVerificationFailed)
		Expect(c.Message).To(ContainSubstring("verifier exited with code 2"))
	})

	It("fails when the game server exits first", func() {
		gb := toVerifying("1200", nil)
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key(ns, verifyName(gb.Name)), pod)).To(Succeed())
		pod.Status = corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: cs2Container, Image: testCS2Image, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 139, Reason: "Error", Message: "rcon_password must never show up",
				}}},
				{Name: verifierContainer, Image: testSpawnpointImage, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		reconcileBuild(r, gb)
		gb = getBuild(gb)
		Expect(gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseFailed))
		c := expectCondition(gb, spawnpointv1alpha1.GameBuildConditionVerified, metav1.ConditionFalse, ReasonServerExited)
		Expect(c.Message).To(ContainSubstring("exited with code 139"))
		Expect(c.Message).NotTo(ContainSubstring("rcon_password"))
		expectVerifyObjects(ns, 0)
	})

	It("fails when the verification takes too long", func() {
		gb := toVerifying("1300", nil)
		expectVerifyObjects(ns, 1)
		r.Config.VerifyTimeout = time.Nanosecond
		Expect(reconcileBuild(r, gb)).To(Equal(ctrl.Result{}))
		gb = getBuild(gb)
		Expect(gb.Status.Phase).To(Equal(spawnpointv1alpha1.GameBuildPhaseFailed))
		c := expectCondition(gb, spawnpointv1alpha1.GameBuildConditionVerified, metav1.ConditionFalse, ReasonVerificationTimeout)
		Expect(c.Message).To(ContainSubstring("no verification result after"))
		Expect(c.Message).To(ContainSubstring("pod Pending"))
		expectVerifyObjects(ns, 0)
		expectNoChange(r, gb)
	})

	It("waits for a foreign pod with the test pod's name", func() {
		Expect(k8sClient.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "cs2-1400-verify", Namespace: ns},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "x", Image: testImage}}},
		})).To(Succeed())
		gb := toVerifying("1400", nil)
		c := expectCondition(gb, spawnpointv1alpha1.GameBuildConditionVerified, metav1.ConditionUnknown, ReasonTestPodConflict)
		Expect(c.Message).To(ContainSubstring("does not belong to this build"))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key(ns, "cs2-1400-verify"), &corev1.Secret{}))).To(BeTrue())
		expectNoChange(r, gb)
	})

	It("brings an outdated entry.sh ConfigMap up to date", func() {
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: EntryConfigMapName, Namespace: ns},
			Data:       map[string]string{entryConfigMapKey: "#!/bin/bash\nold\n"},
		})).To(Succeed())
		toVerifying("1500", nil)
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, key(ns, EntryConfigMapName), cm)).To(Succeed())
		Expect(cm.Data[entryConfigMapKey]).To(Equal(cs2EntryScript))
	})

	It("runs the fake game server instead of CS2 when configured", func() {
		r.Config.VerifyFakeServer = true
		gb := toVerifying("1600", nil)
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key(ns, verifyName(gb.Name)), pod)).To(Succeed())
		server := pod.Spec.Containers[0]
		Expect(server.Image).To(Equal(testSpawnpointImage))
		Expect(server.Args).To(ContainElements("--role=fake-cs2", "--app-id=730"))
		Expect(server.Env).To(Equal([]corev1.EnvVar{rconPasswordEnv(verifier.PasswordEnv, verifyName(gb.Name))}))
	})

	It("leaves the test pod and Secret to garbage collection when the GameBuild is deleted", func() {
		gb := toVerifying("1700", nil)
		for _, obj := range []client.Object{&corev1.Pod{}, &corev1.Secret{}} {
			Expect(k8sClient.Get(ctx, key(ns, verifyName(gb.Name)), obj)).To(Succeed())
			ref := metav1.GetControllerOf(obj)
			Expect(ref).NotTo(BeNil())
			Expect(ref.UID).To(Equal(gb.UID))
			Expect(*ref.BlockOwnerDeletion).To(BeTrue())
		}
		Expect(k8sClient.Delete(ctx, gb)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(gb), &spawnpointv1alpha1.GameBuild{}))).
			To(BeTrue(), "no finalizer holds the GameBuild")
		Expect(reconcileBuild(r, gb)).To(Equal(ctrl.Result{}))
		Expect(k8sClient.Get(ctx, key(ns, EntryConfigMapName), &corev1.ConfigMap{})).To(Succeed())
	})
})

// setVerifierResult gives the test pod the status the kubelet reports once the verifier container
// has terminated while the game server still runs.
func setVerifierResult(pod *corev1.Pod, exitCode int32, message string) {
	reason := "Completed"
	if exitCode != 0 {
		reason = "Error"
	}
	pod.Status = corev1.PodStatus{
		Phase: corev1.PodRunning,
		ContainerStatuses: []corev1.ContainerStatus{
			{Name: cs2Container, Image: testCS2Image, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			{Name: verifierContainer, Image: testSpawnpointImage, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: exitCode, Reason: reason, Message: message,
			}}},
		},
	}
	ExpectWithOffset(1, k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

// expectVerifyObjects checks the number of test pods and RCON Secrets in the namespace.
func expectVerifyObjects(ns string, n int) {
	sel := client.MatchingLabels{LabelComponent: ComponentVerify}
	pods := &corev1.PodList{}
	ExpectWithOffset(1, k8sClient.List(ctx, pods, client.InNamespace(ns), sel)).To(Succeed())
	ExpectWithOffset(1, pods.Items).To(HaveLen(n), "test pods")
	secrets := &corev1.SecretList{}
	ExpectWithOffset(1, k8sClient.List(ctx, secrets, client.InNamespace(ns), sel)).To(Succeed())
	ExpectWithOffset(1, secrets.Items).To(HaveLen(n), "RCON secrets")
	cms := &corev1.ConfigMapList{}
	ExpectWithOffset(1, k8sClient.List(ctx, cms, client.InNamespace(ns))).To(Succeed())
	var entry int
	for _, cm := range cms.Items {
		if strings.HasPrefix(cm.Name, EntryConfigMapName) {
			entry++
		}
	}
	ExpectWithOffset(1, entry).To(Equal(1), "entry.sh ConfigMaps")
}
