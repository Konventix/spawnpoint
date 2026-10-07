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
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/steam"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/versionwatch"
)

// fakeSteamVersions accepts only current and counts the calls; err makes every call fail.
type fakeSteamVersions struct {
	current string
	err     error
	calls   atomic.Int32
}

func (f *fakeSteamVersions) UpToDateCheck(_ context.Context, appID int32, version string) (steam.VersionStatus, error) {
	f.calls.Add(1)
	if f.err != nil {
		return steam.VersionStatus{}, f.err
	}
	if appID != 730 {
		return steam.VersionStatus{}, fmt.Errorf("unexpected app %d", appID)
	}
	if version == f.current {
		return steam.VersionStatus{UpToDate: true}, nil
	}
	return steam.VersionStatus{RequiredVersion: f.current, Message: "Server version required: " + f.current}, nil
}

var _ = Describe("Steam version check", func() {
	var ns string

	BeforeEach(func() {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "vcheck-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		ns = namespace.Name
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })
	})

	verifiedWithVersion := func(buildID, version string) *spawnpointv1alpha1.GameBuild {
		gb := createBuild(ns, buildID)
		got := getBuild(gb)
		got.Status.Phase = spawnpointv1alpha1.GameBuildPhaseVerified
		got.Status.ReportedVersion = version
		got.Status.Conditions = []metav1.Condition{{Type: spawnpointv1alpha1.GameBuildConditionVerified,
			Status: metav1.ConditionTrue, Reason: "VerificationSucceeded", LastTransitionTime: metav1.Now()}}
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, got)).To(Succeed())
		return got
	}
	activate := func(name, build string) {
		tpl := createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) { t.Name = name })
		tpl.Status.ActiveBuild = build
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, tpl)).To(Succeed())
	}
	upToDate := func(gb *spawnpointv1alpha1.GameBuild) *metav1.Condition {
		return meta.FindStatusCondition(getBuild(gb).Status.Conditions, spawnpointv1alpha1.GameBuildConditionUpToDate)
	}

	It("records Steam's answer on the active builds and reports it per template", func() {
		old := verifiedWithVersion("25738535", "1.41.8.8")
		cur := verifiedWithVersion("25738536", "1.41.8.9")
		unused := verifiedWithVersion("25738000", "1.41.8.7")
		unverified := createBuild(ns, "25738537")
		activate("cs2-old", old.Name)
		activate("cs2-old-2", old.Name)
		activate("cs2-new", cur.Name)
		activate("cs2-pending", unverified.Name)
		activate("cs2-gone", "cs2-1")

		fake := &fakeSteamVersions{current: "1.41.8.9"}
		checker := &BuildVersionChecker{Client: k8sClient, Namespace: ns, Steam: fake, Interval: time.Minute, Log: logr.Discard()}
		Expect(checker.CheckOnce(ctx)).To(Succeed())
		// One call per version: the build of two templates is asked once, unverified and missing
		// builds and builds no template runs are not asked.
		Expect(fake.calls.Load()).To(Equal(int32(2)))

		c := upToDate(old)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(ReasonSteamRequiresNewer))
		Expect(c.Message).To(Equal("Steam requires version 1.41.8.9, this build reports 1.41.8.8"))
		c = upToDate(cur)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(upToDate(unused)).To(BeNil())
		Expect(upToDate(unverified)).To(BeNil())
		// The build controller's conditions stay.
		Expect(meta.IsStatusConditionTrue(getBuild(old).Status.Conditions, spawnpointv1alpha1.GameBuildConditionVerified)).To(BeTrue())

		// Idempotent: a second run with the same answers writes nothing.
		rv := getBuild(old).ResourceVersion
		Expect(checker.CheckOnce(ctx)).To(Succeed())
		Expect(getBuild(old).ResourceVersion).To(Equal(rv))

		// Steam down: the error is returned, the conditions keep their value.
		fake.err = &steam.Error{Method: steam.MethodUpToDateCheck, Msg: "dial tcp: i/o timeout"}
		fake.calls.Store(0)
		Expect(checker.CheckOnce(ctx)).To(MatchError(ContainSubstring("i/o timeout")))
		Expect(fake.calls.Load()).To(Equal(int32(1)))
		Expect(upToDate(old).Status).To(Equal(metav1.ConditionFalse))
		Expect(upToDate(cur).Status).To(Equal(metav1.ConditionTrue))

		Expect(testutil.CollectAndCompare(NewTemplateCollector(k8sClient, ns, 3), strings.NewReader(`
# HELP spawnpoint_template_build_up_to_date 1 if Steam accepts the reportedVersion of the template's active build, 0 if Steam requires a newer version (condition UpToDate of the GameBuild, --steam-version-check-interval); absent while unchecked.
# TYPE spawnpoint_template_build_up_to_date gauge
spawnpoint_template_build_up_to_date{build="cs2-25738535",template="cs2-old"} 0
spawnpoint_template_build_up_to_date{build="cs2-25738535",template="cs2-old-2"} 0
spawnpoint_template_build_up_to_date{build="cs2-25738536",template="cs2-new"} 1
`), "spawnpoint_template_build_up_to_date")).To(Succeed())
	})

	It("runs right away and stops with its context", func() {
		cur := verifiedWithVersion("25738536", "1.41.8.9")
		activate("cs2-new", cur.Name)
		fake := &fakeSteamVersions{err: errors.New("offline")}
		checker := &BuildVersionChecker{Client: k8sClient, Namespace: ns, Steam: fake, Interval: time.Hour, Log: logr.Discard()}
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error)
		go func() { done <- checker.Start(runCtx) }()
		Eventually(fake.calls.Load).Should(Equal(int32(1)))
		cancel()
		Eventually(done).Should(Receive(BeNil()))
		Expect(upToDate(cur)).To(BeNil())
	})

	It("reports the version watcher's last successful run", func() {
		collector := NewVersionWatcherCollector(k8sClient, ns)
		Expect(testutil.CollectAndCompare(collector, strings.NewReader(`
# HELP spawnpoint_version_watcher_last_success_timestamp_seconds Unix time of the version watcher's last successful run (ConfigMap spawnpoint-version-watcher in the game namespace); 0 if it never ran there (versionWatcher.enabled false).
# TYPE spawnpoint_version_watcher_last_success_timestamp_seconds gauge
spawnpoint_version_watcher_last_success_timestamp_seconds 0
`))).To(Succeed())

		at := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
		Expect(versionwatch.RecordHeartbeat(ctx, k8sClient, ns, versionwatch.Heartbeat{LastSuccess: at,
			Game: spawnpointv1alpha1.GameCS2, AppID: 730, Branch: "public", BuildID: "25738536"})).To(Succeed())
		Expect(testutil.CollectAndCompare(collector, strings.NewReader(fmt.Sprintf(`
# HELP spawnpoint_version_watcher_last_success_timestamp_seconds Unix time of the version watcher's last successful run (ConfigMap spawnpoint-version-watcher in the game namespace); 0 if it never ran there (versionWatcher.enabled false).
# TYPE spawnpoint_version_watcher_last_success_timestamp_seconds gauge
spawnpoint_version_watcher_last_success_timestamp_seconds %d
`, at.Unix())))).To(Succeed())
	})
})
