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

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	autoscalingv1 "agones.dev/agones/pkg/apis/autoscaling/v1"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

const testTemplate = "cs2-competitive"

// testPullSecrets are the --image-pull-secrets of the test configs.
var testPullSecrets = []corev1.LocalObjectReference{{Name: "spawnpoint-registry-pull"}}

// testLogArgs are the --zap-* flags the controller passes on to the containers it creates.
var testLogArgs = []string{"--zap-devel=false", "--zap-encoder=json"}

var _ = Describe("ServerTemplate Controller", func() {
	var (
		ns       string
		recorder *events.FakeRecorder
		r        *ServerTemplateReconciler
	)

	BeforeEach(func() {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "stpl-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		ns = namespace.Name
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })
		recorder = events.NewFakeRecorder(100)
		r = newTestTemplateReconciler(recorder)
		createGoldenPVC(ns)
	})

	It("runs the newest Verified build in a Fleet with the template's pod settings", func() {
		restore := resource.MustParse("200Gi")
		createVerifiedBuild(ns, "900", &restore)
		newest := createVerifiedBuild(ns, "1000", &restore)
		// Higher buildIds that must not win: not Verified.
		failed := createBuild(ns, "5000")
		setBuildPhase(failed, spawnpointv1alpha1.GameBuildPhaseFailed, "")
		createBuild(ns, "6000")

		tpl := createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) {
			t.Spec.CPUClass = "fast"
			t.Spec.ConfigBundleURL = "https://example.org/cfg.tar.gz"
			t.Spec.Env = map[string]string{"CS2_SERVERNAME": "sxcs", "CS2_PORT": "1234", "CS2_MAXPLAYERS": "12"}
		})
		reconcileTemplate(r, tpl)

		tpl = getTemplate(tpl)
		Expect(tpl.Status.ActiveBuild).To(Equal(newest.Name))
		Expect(tpl.Status.FleetRef).To(Equal(tpl.Name))
		Expect(tpl.Status.ObservedGeneration).To(Equal(tpl.Generation))
		expectTemplateCondition(tpl, spawnpointv1alpha1.ServerTemplateConditionBuildSelected, metav1.ConditionTrue, ReasonNewestVerified)
		expectTemplateCondition(tpl, spawnpointv1alpha1.ServerTemplateConditionReady, metav1.ConditionTrue, ReasonFleetUpToDate)
		expectTemplateCondition(tpl, spawnpointv1alpha1.ServerTemplateConditionPoolExhausted, metav1.ConditionFalse, ReasonAddressesAssigned)
		Expect(drainEvents(recorder)).To(ContainElements(
			ContainSubstring(EventFleetCreated), ContainSubstring(EventActiveBuildChanged)))

		fleet := getFleet(ns, tpl.Name)
		Expect(metav1.IsControlledBy(fleet, tpl)).To(BeTrue())
		Expect(fleet.Labels).To(HaveKeyWithValue(spawnpointv1alpha1.LabelTemplate, tpl.Name))
		Expect(fleet.Annotations).To(HaveKey(AnnotationSpecHash))
		Expect(fleet.Spec.Replicas).To(Equal(int32(2)), "starts with bufferSize")
		Expect(fleet.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
		gsSpec := fleet.Spec.Template.Spec
		Expect(fleet.Spec.Template.Labels).To(HaveKeyWithValue(spawnpointv1alpha1.LabelGameBuild, newest.Name))
		Expect(gsSpec.Container).To(Equal(cs2Container))
		Expect(gsSpec.Ports).To(BeEmpty())
		Expect(gsSpec.Health).To(Equal(agonesv1.Health{InitialDelaySeconds: 120, PeriodSeconds: 10, FailureThreshold: 3}))

		pod := gsSpec.Template.Spec
		Expect(pod.NodeSelector).To(Equal(map[string]string{testWorkloadKey: testWorkload, LabelCPUClass: "fast"}))
		Expect(pod.Tolerations).To(ConsistOf(corev1.Toleration{
			Key: testWorkloadKey, Operator: corev1.TolerationOpEqual, Value: testWorkload, Effect: corev1.TaintEffectNoSchedule,
		}))
		Expect(*pod.SecurityContext.RunAsUser).To(Equal(int64(1000)))
		Expect(*pod.SecurityContext.RunAsGroup).To(Equal(int64(1000)))
		Expect(*pod.SecurityContext.FSGroup).To(Equal(int64(1000)))
		Expect(pod.ServiceAccountName).To(BeEmpty(), "Agones sets its SDK service account")
		Expect(pod.ImagePullSecrets).To(Equal(testPullSecrets), "rcon-init and sidecar run the private Spawnpoint image")

		Expect(pod.InitContainers).To(HaveLen(1))
		Expect(pod.InitContainers[0].Image).To(Equal(testSpawnpointImage))
		Expect(pod.InitContainers[0].Args).To(ContainElement("--role=" + RoleRCONInit))
		Expect(pod.InitContainers[0].Args).To(ContainElements(testLogArgs))
		Expect(pod.Containers).To(HaveLen(2))
		cs2 := pod.Containers[0]
		Expect(cs2.Name).To(Equal(cs2Container))
		Expect(cs2.Image).To(Equal(testCS2Image))
		Expect(cs2.Resources.Requests).To(Equal(corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")}))
		Expect(cs2.Resources.Limits).To(Equal(cs2.Resources.Requests), "Guaranteed QoS")
		Expect(cs2.Env).To(Equal([]corev1.EnvVar{
			{Name: "CS2_MAXPLAYERS", Value: "12"},
			{Name: "CS2_SERVERNAME", Value: "sxcs"},
			{Name: "CS2_SKIP_UPDATE", Value: "1"},
			{Name: "CS2_SERVER_HIBERNATE", Value: "0"},
			{Name: "CS2_CFG_URL", Value: "https://example.org/cfg.tar.gz"},
			{Name: "CS2_PORT", Value: "27015"},
			{Name: "TV_PORT", Value: "27020"},
			{Name: "SPAWNPOINT_SHARED_DIR", Value: SharedDir},
		}))
		Expect(cs2.VolumeMounts).To(ContainElements(
			corev1.VolumeMount{Name: cs2DataVolume, MountPath: installDir},
			corev1.VolumeMount{Name: entryVolume, MountPath: entryPath, SubPath: entryConfigMapKey, ReadOnly: true},
			corev1.VolumeMount{Name: sharedVolume, MountPath: SharedDir, ReadOnly: true},
		))
		side := pod.Containers[1]
		Expect(side.Name).To(Equal(sidecarContainer))
		Expect(side.Args).To(ContainElements("--role="+RoleSidecar, "--rcon-password-file="+RCONPasswordFile,
			"--internal-api-url=http://spawnpoint-api.spawnpoint.svc:8082", "--internal-token-file="+InternalTokenFile))
		Expect(side.Args).To(ContainElements(testLogArgs), "sidecar logs like the controller (JSON)")
		By("the sidecar, and only it, gets the projected token for the internal API (RCON password, spec §9)")
		Expect(side.VolumeMounts).To(ContainElement(
			corev1.VolumeMount{Name: internalTokenVolume, MountPath: InternalTokenDir, ReadOnly: true}))
		for _, c := range append(pod.InitContainers, cs2) {
			Expect(c.VolumeMounts).NotTo(ContainElement(HaveField("Name", internalTokenVolume)), "container %s", c.Name)
		}
		var sidecarToken *corev1.ProjectedVolumeSource
		for _, v := range pod.Volumes {
			if v.Name == internalTokenVolume {
				sidecarToken = v.Projected
			}
		}
		Expect(sidecarToken).NotTo(BeNil())
		Expect(sidecarToken.Sources).To(ConsistOf(corev1.VolumeProjection{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
			Audience: InternalAudience, ExpirationSeconds: new(int64(600)), Path: "token"}}))
		for _, c := range append(pod.InitContainers, side) {
			Expect(c.Resources.Limits).To(Equal(c.Resources.Requests), "container %s", c.Name)
			Expect(c.VolumeMounts).To(ContainElement(HaveField("MountPath", saTokenPath)), "container %s", c.Name)
		}

		var clone *corev1.PersistentVolumeClaimTemplate
		for _, v := range pod.Volumes {
			if v.Name == cs2DataVolume {
				clone = v.Ephemeral.VolumeClaimTemplate
			}
			if v.Name == entryVolume {
				Expect(v.ConfigMap.Name).To(Equal(EntryConfigMapName))
			}
		}
		Expect(clone).NotTo(BeNil())
		Expect(*clone.Spec.StorageClassName).To(Equal("ceph-rbd"))
		Expect(clone.Spec.DataSource.Kind).To(Equal("VolumeSnapshot"))
		Expect(clone.Spec.DataSource.Name).To(Equal(newest.Name))
		Expect(clone.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(restore), "clone size is the restore size")

		fas := getAutoscaler(ns, tpl.Name)
		Expect(metav1.IsControlledBy(fas, tpl)).To(BeTrue())
		Expect(fas.Spec.FleetName).To(Equal(tpl.Name))
		Expect(fas.Spec.Policy.Type).To(Equal(autoscalingv1.BufferPolicyType))
		Expect(fas.Spec.Policy.Buffer.BufferSize).To(Equal(intstr.FromInt32(2)))
		Expect(fas.Spec.Policy.Buffer.MaxReplicas).To(Equal(int32(40)))

		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, key(ns, EntryConfigMapName), cm)).To(Succeed())
		Expect(cm.Data[entryConfigMapKey]).To(Equal(cs2EntryScript))

		By("reconciling again without changes")
		expectTemplateNoChange(r, tpl)
	})

	It("runs servers with a claimed Steam token when the template requires one", func() {
		createVerifiedBuild(ns, "1000", nil)
		tpl := createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) { t.Spec.SteamToken = spawnpointv1alpha1.SteamTokenRequired })
		reconcileTemplate(r, tpl)
		pod := getFleet(ns, tpl.Name).Spec.Template.Spec.Template.Spec
		Expect(pod.ServiceAccountName).To(BeEmpty(), "Agones sets its SDK service account, the token is for that one")
		Expect(pod.InitContainers).To(HaveLen(2))
		claim := pod.InitContainers[0]
		Expect(claim.Name).To(Equal(tokenClaimContainer), "the token comes first")
		Expect(claim.Image).To(Equal(testSpawnpointImage))
		Expect(claim.Args).To(ConsistOf("--role="+RoleTokenClaim, "--internal-api-url=http://spawnpoint-api.spawnpoint.svc:8082",
			"--internal-token-file="+InternalTokenFile, "--steam-token-file="+SteamTokenFile, "--zap-devel=false", "--zap-encoder=json"))
		Expect(claim.Env).To(ConsistOf(corev1.EnvVar{Name: GameServerNameEnv, ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.name"}}}))
		Expect(claim.VolumeMounts).To(ContainElements(
			corev1.VolumeMount{Name: internalTokenVolume, MountPath: InternalTokenDir, ReadOnly: true},
			corev1.VolumeMount{Name: noTokenVolume, MountPath: saTokenPath, ReadOnly: true},
			corev1.VolumeMount{Name: sharedVolume, MountPath: SharedDir}))
		Expect(claim.Resources.Limits).To(Equal(claim.Resources.Requests))
		Expect(pod.InitContainers[1].Name).To(Equal(rconInitContainer))
		var projected *corev1.ProjectedVolumeSource
		for _, v := range pod.Volumes {
			if v.Name == internalTokenVolume {
				projected = v.Projected
			}
		}
		Expect(projected).NotTo(BeNil())
		Expect(projected.Sources).To(ConsistOf(corev1.VolumeProjection{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
			Audience: InternalAudience, ExpirationSeconds: new(int64(600)), Path: "token"}}))
		tokenVolumes := 0
		for _, v := range pod.Volumes {
			if v.Name == internalTokenVolume {
				tokenVolumes++
			}
		}
		Expect(tokenVolumes).To(Equal(1), "token-claim and sidecar share one projected token volume")
		for _, c := range pod.Containers {
			if c.Name == sidecarContainer {
				continue
			}
			for _, m := range c.VolumeMounts {
				Expect(m.Name).NotTo(Equal(internalTokenVolume), "only token-claim and sidecar see the projected token (%s)", c.Name)
			}
		}
		Expect(pod.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: SteamTokenEnv, Value: "required"}))

		By("the controller default applies to templates without their own value")
		r.Config.SteamToken = spawnpointv1alpha1.SteamTokenRequired
		other := createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) { t.Name = "other" })
		reconcileTemplate(r, other)
		Expect(getFleet(ns, "other").Spec.Template.Spec.Template.Spec.InitContainers).To(HaveLen(2))

		By("the fake server gets the token file")
		r.Config.FakeServer = true
		fakeTpl := createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) { t.Name = "fake" })
		reconcileTemplate(r, fakeTpl)
		fakePod := getFleet(ns, "fake").Spec.Template.Spec.Template.Spec
		Expect(fakePod.Containers[0].Args).To(ContainElement("--steam-token-file=" + SteamTokenFile))

		By("disabled removes the init container again")
		tpl = getTemplate(tpl)
		tpl.Spec.SteamToken = spawnpointv1alpha1.SteamTokenDisabled
		Expect(k8sClient.Update(ctx, tpl)).To(Succeed())
		reconcileTemplate(r, tpl)
		pod = getFleet(ns, tpl.Name).Spec.Template.Spec.Template.Spec
		Expect(pod.InitContainers).To(HaveLen(1))
		Expect(pod.Containers[0].Env).NotTo(ContainElement(HaveField("Name", SteamTokenEnv)))
	})

	It("rolls the Fleet when the image pull secrets change", func() {
		createVerifiedBuild(ns, "1000", nil)
		tpl := createTemplate(ns, nil)
		reconcileTemplate(r, tpl)
		before := getFleet(ns, tpl.Name).Annotations[AnnotationSpecHash]
		r.Config.ImagePullSecrets = []corev1.LocalObjectReference{testPullSecrets[0], {Name: "second"}}
		reconcileTemplate(r, tpl)
		fleet := getFleet(ns, tpl.Name)
		Expect(fleet.Annotations[AnnotationSpecHash]).NotTo(Equal(before))
		Expect(fleet.Spec.Template.Spec.Template.Spec.ImagePullSecrets).To(HaveLen(2))
	})

	It("follows a new Verified build and keeps the replicas of the autoscaler", func() {
		first := createVerifiedBuild(ns, "100", nil)
		tpl := createTemplate(ns, nil)
		reconcileTemplate(r, tpl)
		fleet := getFleet(ns, tpl.Name)
		Expect(cloneOf(fleet).Spec.Resources.Requests[corev1.ResourceStorage]).
			To(Equal(resource.MustParse("1Gi")), "without restore size the golden PVC's size")
		drainEvents(recorder)

		By("letting the autoscaler scale up")
		fleet.Spec.Replicas = 5
		Expect(k8sClient.Update(ctx, fleet)).To(Succeed())
		expectTemplateNoChange(r, tpl)

		By("verifying a newer build")
		second := createVerifiedBuild(ns, "200", nil)
		reconcileTemplate(r, tpl)
		tpl = getTemplate(tpl)
		Expect(tpl.Status.ActiveBuild).To(Equal(second.Name))
		fleet = getFleet(ns, tpl.Name)
		Expect(cloneOf(fleet).Spec.DataSource.Name).To(Equal(second.Name))
		Expect(fleet.Spec.Template.Labels).To(HaveKeyWithValue(spawnpointv1alpha1.LabelGameBuild, second.Name))
		Expect(fleet.Spec.Replicas).To(Equal(int32(5)), "replicas belong to the autoscaler")
		events := drainEvents(recorder)
		Expect(events).To(ContainElement(And(ContainSubstring(EventFleetUpdated), ContainSubstring(first.Name), ContainSubstring(second.Name))))
		Expect(events).To(ContainElement(ContainSubstring(EventActiveBuildChanged)))
		expectTemplateNoChange(r, tpl)

		By("changing the template")
		tpl.Spec.Resources.CPU = resource.MustParse("4")
		tpl.Spec.BufferSize = new(int32(3))
		Expect(k8sClient.Update(ctx, tpl)).To(Succeed())
		reconcileTemplate(r, tpl)
		fleet = getFleet(ns, tpl.Name)
		Expect(fleet.Spec.Template.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU]).To(Equal(resource.MustParse("4")))
		Expect(getAutoscaler(ns, tpl.Name).Spec.Policy.Buffer.BufferSize).To(Equal(intstr.FromInt32(3)))
		expectTemplateNoChange(r, tpl)
	})

	It("runs no fleet while there is no Verified build", func() {
		building := createBuild(ns, "300")
		setBuildPhase(building, spawnpointv1alpha1.GameBuildPhaseVerifying, building.Name)
		tpl := createTemplate(ns, nil)
		reconcileTemplate(r, tpl)
		tpl = getTemplate(tpl)
		Expect(tpl.Status.ActiveBuild).To(BeEmpty())
		Expect(tpl.Status.FleetRef).To(BeEmpty())
		expectTemplateCondition(tpl, spawnpointv1alpha1.ServerTemplateConditionBuildSelected, metav1.ConditionFalse, ReasonNoVerifiedBuild)
		expectTemplateCondition(tpl, spawnpointv1alpha1.ServerTemplateConditionReady, metav1.ConditionFalse, ReasonNoActiveBuild)
		expectNoFleet(ns, tpl.Name)
		expectTemplateNoChange(r, tpl)

		By("creating the fleet once the build is Verified")
		setBuildPhase(building, spawnpointv1alpha1.GameBuildPhaseVerified, building.Name)
		createSnapshot(ns, building.Name, nil)
		reconcileTemplate(r, tpl)
		Expect(getTemplate(tpl).Status.ActiveBuild).To(Equal(building.Name))
		getFleet(ns, tpl.Name)
	})

	It("switches builds only on promote with buildPolicy manual", func() {
		old := createVerifiedBuild(ns, "400", nil)
		newer := createVerifiedBuild(ns, "500", nil)
		pending := createBuild(ns, "600")
		tpl := createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) {
			t.Spec.BuildPolicy = spawnpointv1alpha1.BuildPolicyManual
		})

		By("waiting without a promoted build")
		reconcileTemplate(r, tpl)
		tpl = getTemplate(tpl)
		Expect(tpl.Status.ActiveBuild).To(BeEmpty())
		expectTemplateCondition(tpl, spawnpointv1alpha1.ServerTemplateConditionBuildSelected, metav1.ConditionFalse, ReasonNoPromotedBuild)
		expectTemplateCondition(tpl, spawnpointv1alpha1.ServerTemplateConditionReady, metav1.ConditionFalse, ReasonNoActiveBuild)
		expectNoFleet(ns, tpl.Name)

		By("promoting the older build (rollback is allowed)")
		tpl.Spec.PromotedBuild = old.Name
		Expect(k8sClient.Update(ctx, tpl)).To(Succeed())
		reconcileTemplate(r, tpl)
		tpl = getTemplate(tpl)
		Expect(tpl.Status.ActiveBuild).To(Equal(old.Name))
		expectTemplateCondition(tpl, spawnpointv1alpha1.ServerTemplateConditionBuildSelected, metav1.ConditionTrue, ReasonPromoted)
		Expect(cloneOf(getFleet(ns, tpl.Name)).Spec.DataSource.Name).To(Equal(old.Name))
		expectTemplateNoChange(r, tpl)

		By("promoting a build that is not Verified yet")
		tpl.Spec.PromotedBuild = pending.Name
		Expect(k8sClient.Update(ctx, tpl)).To(Succeed())
		reconcileTemplate(r, tpl)
		tpl = getTemplate(tpl)
		Expect(tpl.Status.ActiveBuild).To(Equal(old.Name), "the current build stays active")
		c := expectTemplateCondition(tpl, spawnpointv1alpha1.ServerTemplateConditionBuildSelected, metav1.ConditionFalse, ReasonPromotedBuildNotVerified)
		Expect(c.Message).To(ContainSubstring(old.Name))
		expectTemplateCondition(tpl, spawnpointv1alpha1.ServerTemplateConditionReady, metav1.ConditionTrue, ReasonFleetUpToDate)
		Expect(cloneOf(getFleet(ns, tpl.Name)).Spec.DataSource.Name).To(Equal(old.Name))

		By("promoting the newer build")
		tpl.Spec.PromotedBuild = newer.Name
		Expect(k8sClient.Update(ctx, tpl)).To(Succeed())
		reconcileTemplate(r, tpl)
		Expect(getTemplate(tpl).Status.ActiveBuild).To(Equal(newer.Name))
		Expect(cloneOf(getFleet(ns, tpl.Name)).Spec.DataSource.Name).To(Equal(newer.Name))
	})

	It("holds a floor of servers with minReplicas and only bufferSize above it", func() {
		createVerifiedBuild(ns, "650", nil)
		tpl := createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) {
			t.Spec.BufferSize = new(int32(1))
			t.Spec.MinReplicas = new(int32(6))
		})
		reconcileTemplate(r, tpl)
		Expect(getFleet(ns, tpl.Name).Spec.Replicas).To(Equal(int32(6)), "a new Fleet starts at the floor")
		buf := getAutoscaler(ns, tpl.Name).Spec.Policy.Buffer
		Expect(buf.BufferSize).To(Equal(intstr.FromInt32(1)))
		Expect(buf.MinReplicas).To(Equal(int32(6)))
		Expect(buf.MaxReplicas).To(Equal(int32(40)))
		expectTemplateNoChange(r, tpl)

		By("raising the floor above --fleet-max-replicas")
		tpl = getTemplate(tpl)
		tpl.Spec.MinReplicas = new(int32(50))
		Expect(k8sClient.Update(ctx, tpl)).To(Succeed())
		reconcileTemplate(r, tpl)
		buf = getAutoscaler(ns, tpl.Name).Spec.Policy.Buffer
		Expect(buf.MinReplicas).To(Equal(int32(50)))
		Expect(buf.MaxReplicas).To(Equal(int32(50)), "maxReplicas grows to the floor")
		Expect(getFleet(ns, tpl.Name).Spec.Replicas).To(Equal(int32(6)), "the autoscaler, not the template controller, scales an existing Fleet")

		By("dropping the floor")
		tpl = getTemplate(tpl)
		tpl.Spec.MinReplicas = nil
		Expect(k8sClient.Update(ctx, tpl)).To(Succeed())
		reconcileTemplate(r, tpl)
		buf = getAutoscaler(ns, tpl.Name).Spec.Policy.Buffer
		Expect(buf.MinReplicas).To(BeZero())
		Expect(buf.MaxReplicas).To(Equal(int32(40)))
		expectTemplateNoChange(r, tpl)
	})

	It("keeps no warm servers with bufferSize 0", func() {
		createVerifiedBuild(ns, "700", nil)
		tpl := createTemplate(ns, nil)
		reconcileTemplate(r, tpl)
		getAutoscaler(ns, tpl.Name)

		tpl = getTemplate(tpl)
		tpl.Spec.BufferSize = new(int32(0))
		Expect(k8sClient.Update(ctx, tpl)).To(Succeed())
		reconcileTemplate(r, tpl)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key(ns, tpl.Name), &autoscalingv1.FleetAutoscaler{}))).To(BeTrue())
		Expect(getFleet(ns, tpl.Name).Spec.Replicas).To(BeZero())
		expectTemplateNoChange(r, tpl)
	})

	It("never takes over a foreign Fleet", func() {
		createVerifiedBuild(ns, "800", nil)
		foreign := &agonesv1.Fleet{
			ObjectMeta: metav1.ObjectMeta{Name: testTemplate, Namespace: ns},
			Spec: agonesv1.FleetSpec{Scheduling: "Packed", Template: agonesv1.GameServerTemplateSpec{Spec: agonesv1.GameServerSpec{
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "x", Image: "x:1"}}}},
			}}},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		tpl := createTemplate(ns, nil)
		reconcileTemplate(r, tpl)
		tpl = getTemplate(tpl)
		expectTemplateCondition(tpl, spawnpointv1alpha1.ServerTemplateConditionReady, metav1.ConditionFalse, ReasonFleetConflict)
		Expect(getFleet(ns, tpl.Name).ResourceVersion).To(Equal(foreign.ResourceVersion))
	})

	It("gives every GameServer a LoadBalancer Service and publishes its IP", func() {
		createVerifiedBuild(ns, "900", nil)
		tpl := createTemplate(ns, nil)
		reconcileTemplate(r, tpl)
		gs1 := createGameServer(ns, tpl.Name, tpl.Name+"-abcde-11111")
		gs2 := createGameServer(ns, tpl.Name, tpl.Name+"-abcde-22222")
		other := createGameServer(ns, "other-fleet", "other-fleet-abcde-33333")

		By("creating one Service per GameServer of the fleet")
		res := reconcileTemplate(r, tpl)
		Expect(res.RequeueAfter).To(BeNumerically("~", time.Minute, 2*time.Second), "look again when the IP wait times out")
		svc := getService(ns, gs1.Name)
		Expect(svc.Annotations).To(HaveKeyWithValue(AnnotationMetalLBPool, "gameserver"))
		Expect(svc.Labels).To(HaveKeyWithValue(spawnpointv1alpha1.LabelTemplate, tpl.Name))
		Expect(svc.Labels).To(HaveKeyWithValue(LabelGameServer, gs1.Name))
		Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeLoadBalancer))
		Expect(svc.Spec.ExternalTrafficPolicy).To(Equal(corev1.ServiceExternalTrafficPolicyLocal))
		Expect(svc.Spec.Selector).To(Equal(map[string]string{agonesv1.GameServerPodLabel: gs1.Name}))
		Expect(svc.Spec.Ports).To(HaveLen(3))
		Expect(svc.Spec.Ports[0]).To(And(HaveField("Port", int32(27015)), HaveField("Protocol", corev1.ProtocolUDP)))
		Expect(svc.Spec.Ports[1]).To(And(HaveField("Port", int32(27015)), HaveField("Protocol", corev1.ProtocolTCP)))
		Expect(svc.Spec.Ports[2]).To(And(HaveField("Port", int32(27020)), HaveField("Protocol", corev1.ProtocolUDP)))
		Expect(svc.OwnerReferences).To(ConsistOf(HaveField("UID", gs1.UID)))
		getService(ns, gs2.Name)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key(ns, other.Name), &corev1.Service{}))).To(BeTrue())
		expectTemplateCondition(getTemplate(tpl), spawnpointv1alpha1.ServerTemplateConditionPoolExhausted,
			metav1.ConditionFalse, ReasonAddressesAssigned)
		expectTemplateNoChange(r, tpl)

		By("publishing the IP MetalLB assigned")
		setServiceIP(svc, "10.99.142.111")
		reconcileTemplate(r, tpl)
		Expect(getGameServer(gs1).Annotations).To(HaveKeyWithValue(spawnpointv1alpha1.AnnotationPublicAddress, "10.99.142.111"))
		Expect(getGameServer(gs2).Annotations).NotTo(HaveKey(spawnpointv1alpha1.AnnotationPublicAddress))
		expectTemplateNoChange(r, tpl)

		By("reporting PoolExhausted once a Service waits too long")
		r.Now = func() time.Time { return time.Now().Add(2 * time.Minute) }
		res = reconcileTemplate(r, tpl)
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		c := expectTemplateCondition(getTemplate(tpl), spawnpointv1alpha1.ServerTemplateConditionPoolExhausted,
			metav1.ConditionTrue, ReasonPoolExhausted)
		Expect(c.Message).To(ContainSubstring(gs2.Name))
		Expect(c.Message).NotTo(ContainSubstring(gs1.Name))

		setServiceIP(getService(ns, gs2.Name), "10.99.142.112")
		reconcileTemplate(r, tpl)
		expectTemplateCondition(getTemplate(tpl), spawnpointv1alpha1.ServerTemplateConditionPoolExhausted,
			metav1.ConditionFalse, ReasonAddressesAssigned)
		Expect(getGameServer(gs2).Annotations).To(HaveKeyWithValue(spawnpointv1alpha1.AnnotationPublicAddress, "10.99.142.112"))

		By("resetting a drifted Service")
		svc = getService(ns, gs1.Name)
		svc.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster
		svc.Annotations[AnnotationMetalLBPool] = "default"
		Expect(k8sClient.Update(ctx, svc)).To(Succeed())
		reconcileTemplate(r, tpl)
		svc = getService(ns, gs1.Name)
		Expect(svc.Spec.ExternalTrafficPolicy).To(Equal(corev1.ServiceExternalTrafficPolicyLocal))
		Expect(svc.Annotations).To(HaveKeyWithValue(AnnotationMetalLBPool, "gameserver"))
		expectTemplateNoChange(r, tpl)
	})
})

var _ = Describe("Build ordering", func() {
	It("compares build IDs numerically", func() {
		Expect(compareBuildIDs("1000", "900")).To(Equal(1))
		Expect(compareBuildIDs("900", "1000")).To(Equal(-1))
		Expect(compareBuildIDs("0042", "42")).To(Equal(0))
		Expect(compareBuildIDs("99999999999999999999", "99999999999999999998")).To(Equal(1))
	})
})

func newTestTemplateReconciler(recorder *events.FakeRecorder) *ServerTemplateReconciler {
	return &ServerTemplateReconciler{
		Client:    k8sClient,
		APIReader: k8sClient,
		Scheme:    scheme.Scheme,
		Recorder:  recorder,
		Config: FleetConfig{
			GoldenPVC:        testGoldenPVC,
			CS2Image:         testCS2Image,
			SpawnpointImage:  testSpawnpointImage,
			StorageClass:     "ceph-rbd",
			MaxReplicas:      40,
			AddressPool:      "gameserver",
			ServiceIPTimeout: time.Minute,
			// The pod layout before M8; "runs servers with a claimed Steam token" covers required.
			SteamToken:       spawnpointv1alpha1.SteamTokenDisabled,
			InternalAPIURL:   "http://spawnpoint-api.spawnpoint.svc:8082",
			ImagePullSecrets: testPullSecrets,
			LogArgs:          testLogArgs,
		},
	}
}

func createTemplate(ns string, mutate func(*spawnpointv1alpha1.ServerTemplate)) *spawnpointv1alpha1.ServerTemplate {
	tpl := &spawnpointv1alpha1.ServerTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: testTemplate, Namespace: ns},
		Spec: spawnpointv1alpha1.ServerTemplateSpec{
			Game: spawnpointv1alpha1.GameCS2,
			Resources: spawnpointv1alpha1.ServerResources{
				CPU: resource.MustParse("2"), Memory: resource.MustParse("4Gi"),
			},
		},
	}
	if mutate != nil {
		mutate(tpl)
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, tpl)).To(Succeed())
	return tpl
}

// createVerifiedBuild creates a GameBuild in phase Verified with a ready snapshot of its name.
func createVerifiedBuild(ns, buildID string, restoreSize *resource.Quantity) *spawnpointv1alpha1.GameBuild {
	gb := createBuild(ns, buildID)
	createSnapshot(ns, gb.Name, restoreSize)
	setBuildPhase(gb, spawnpointv1alpha1.GameBuildPhaseVerified, gb.Name)
	return gb
}

func createSnapshot(ns, name string, restoreSize *resource.Quantity) {
	snap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: snapshotv1.VolumeSnapshotSpec{
			Source:                  snapshotv1.VolumeSnapshotSource{PersistentVolumeClaimName: new(testGoldenPVC)},
			VolumeSnapshotClassName: new("csi-rbd-snap"),
		},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, snap)).To(Succeed())
	snap.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true), RestoreSize: restoreSize}
	ExpectWithOffset(1, k8sClient.Status().Update(ctx, snap)).To(Succeed())
}

func setBuildPhase(gb *spawnpointv1alpha1.GameBuild, phase spawnpointv1alpha1.GameBuildPhase, snapshot string) {
	got := getBuild(gb)
	got.Status.Phase = phase
	got.Status.SnapshotName = snapshot
	ExpectWithOffset(1, k8sClient.Status().Update(ctx, got)).To(Succeed())
}

// createGameServer creates a GameServer as the Agones Fleet controller would, with the fleet label.
func createGameServer(ns, fleet, name string) *agonesv1.GameServer {
	gs := &agonesv1.GameServer{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{agonesv1.FleetNameLabel: fleet}},
		Spec: agonesv1.GameServerSpec{
			Container: cs2Container,
			Template:  corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: cs2Container, Image: testCS2Image}}}},
		},
		Status: agonesv1.GameServerStatus{State: agonesv1.GameServerStateScheduled},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, gs)).To(Succeed())
	return gs
}

func setServiceIP(svc *corev1.Service, ip string) {
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: ip, IPMode: new(corev1.LoadBalancerIPModeVIP)}}
	ExpectWithOffset(1, k8sClient.Status().Update(ctx, svc)).To(Succeed())
}

func reconcileTemplate(r *ServerTemplateReconciler, tpl *spawnpointv1alpha1.ServerTemplate) ctrl.Result {
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tpl)})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return res
}

func getTemplate(tpl *spawnpointv1alpha1.ServerTemplate) *spawnpointv1alpha1.ServerTemplate {
	got := &spawnpointv1alpha1.ServerTemplate{}
	ExpectWithOffset(1, k8sClient.Get(ctx, client.ObjectKeyFromObject(tpl), got)).To(Succeed())
	return got
}

func getFleet(ns, name string) *agonesv1.Fleet {
	f := &agonesv1.Fleet{}
	ExpectWithOffset(1, k8sClient.Get(ctx, key(ns, name), f)).To(Succeed())
	return f
}

func expectNoFleet(ns, name string) {
	ExpectWithOffset(1, apierrors.IsNotFound(k8sClient.Get(ctx, key(ns, name), &agonesv1.Fleet{}))).To(BeTrue(), "fleet exists")
}

func getAutoscaler(ns, name string) *autoscalingv1.FleetAutoscaler {
	f := &autoscalingv1.FleetAutoscaler{}
	ExpectWithOffset(1, k8sClient.Get(ctx, key(ns, name), f)).To(Succeed())
	return f
}

func getService(ns, name string) *corev1.Service {
	svc := &corev1.Service{}
	ExpectWithOffset(1, k8sClient.Get(ctx, key(ns, name), svc)).To(Succeed())
	return svc
}

func getGameServer(gs *agonesv1.GameServer) *agonesv1.GameServer {
	got := &agonesv1.GameServer{}
	ExpectWithOffset(1, k8sClient.Get(ctx, client.ObjectKeyFromObject(gs), got)).To(Succeed())
	return got
}

func cloneOf(f *agonesv1.Fleet) *corev1.PersistentVolumeClaimTemplate {
	for _, v := range f.Spec.Template.Spec.Template.Spec.Volumes {
		if v.Name == cs2DataVolume {
			return v.Ephemeral.VolumeClaimTemplate
		}
	}
	Fail("fleet has no clone volume")
	return nil
}

func expectTemplateCondition(tpl *spawnpointv1alpha1.ServerTemplate, condType string, status metav1.ConditionStatus, reason string) *metav1.Condition {
	c := meta.FindStatusCondition(tpl.Status.Conditions, condType)
	ExpectWithOffset(1, c).NotTo(BeNil(), "condition %s missing", condType)
	ExpectWithOffset(1, c.Status).To(Equal(status), "condition %s: %s", condType, c.Message)
	ExpectWithOffset(1, c.Reason).To(Equal(reason), "condition %s: %s", condType, c.Message)
	ExpectWithOffset(1, c.ObservedGeneration).To(Equal(tpl.Generation))
	return c
}

// expectTemplateNoChange reconciles once more and checks that neither the template nor any of its
// children changed (spec §16 rule 3).
func expectTemplateNoChange(r *ServerTemplateReconciler, tpl *spawnpointv1alpha1.ServerTemplate) {
	versions := func() map[string]string {
		out := map[string]string{"template": getTemplate(tpl).ResourceVersion}
		lists := map[string]client.ObjectList{
			"fleet": &agonesv1.FleetList{}, "autoscaler": &autoscalingv1.FleetAutoscalerList{},
			"service": &corev1.ServiceList{}, "gameserver": &agonesv1.GameServerList{}, "configmap": &corev1.ConfigMapList{},
		}
		for kind, list := range lists {
			ExpectWithOffset(2, k8sClient.List(ctx, list, client.InNamespace(tpl.Namespace))).To(Succeed())
			items, err := meta.ExtractList(list)
			ExpectWithOffset(2, err).NotTo(HaveOccurred())
			for _, item := range items {
				obj := item.(client.Object)
				out[kind+"/"+obj.GetName()] = obj.GetResourceVersion()
			}
		}
		return out
	}
	recorder := r.Recorder.(*events.FakeRecorder)
	drainEvents(recorder)
	before := versions()
	reconcileTemplate(r, tpl)
	ExpectWithOffset(1, versions()).To(Equal(before), "objects changed on a second reconcile")
	ExpectWithOffset(1, drainEvents(recorder)).To(BeEmpty(), "events on a second reconcile")
}
