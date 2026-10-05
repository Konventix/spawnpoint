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
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	allocationv1 "agones.dev/agones/pkg/apis/allocation/v1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

const (
	testLeaseIP       = "10.99.142.111"
	testLeasePassword = "0123456789abcdef0123456789abcdef"
	testLeaseBuild    = "cs2-1000"
)

// fakeAllocator does what Agones does for a GameServerAllocation: it picks a Ready GameServer of
// the Fleet, sets the requested labels and annotations and marks it Allocated in one update.
// envtest has no Agones API server to serve allocation.agones.dev.
type fakeAllocator struct {
	calls      int
	contention bool
}

func (f *fakeAllocator) Allocate(ctx context.Context, req AllocationRequest) (AllocationResult, error) {
	f.calls++
	if f.contention {
		return AllocationResult{State: allocationv1.GameServerAllocationContention}, nil
	}
	list := &agonesv1.GameServerList{}
	if err := k8sClient.List(ctx, list, client.InNamespace(req.Namespace),
		client.MatchingLabels{agonesv1.FleetNameLabel: req.Fleet}); err != nil {
		return AllocationResult{}, err
	}
	slices.SortFunc(list.Items, func(a, b agonesv1.GameServer) int { return strings.Compare(a.Name, b.Name) })
	for i := range list.Items {
		gs := &list.Items[i]
		if gs.Status.State != agonesv1.GameServerStateReady || !gs.DeletionTimestamp.IsZero() {
			continue
		}
		if gs.Labels == nil {
			gs.Labels = map[string]string{}
		}
		if gs.Annotations == nil {
			gs.Annotations = map[string]string{}
		}
		maps.Copy(gs.Labels, req.Labels)
		maps.Copy(gs.Annotations, req.Annotations)
		gs.Status.State = agonesv1.GameServerStateAllocated
		if err := k8sClient.Update(ctx, gs); err != nil {
			if apierrors.IsConflict(err) {
				return AllocationResult{State: allocationv1.GameServerAllocationContention}, nil
			}
			return AllocationResult{}, err
		}
		return AllocationResult{State: allocationv1.GameServerAllocationAllocated, GameServerName: gs.Name}, nil
	}
	return AllocationResult{State: allocationv1.GameServerAllocationUnAllocated}, nil
}

var _ = Describe("ServerLease Controller", func() {
	var (
		ns       string
		recorder *events.FakeRecorder
		alloc    *fakeAllocator
		clock    time.Time
		r        *ServerLeaseReconciler
	)

	BeforeEach(func() {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "sl-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		ns = namespace.Name
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })
		recorder = events.NewFakeRecorder(100)
		alloc = &fakeAllocator{}
		clock = time.Now()
		r = &ServerLeaseReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    scheme.Scheme,
			Recorder:  recorder,
			Allocator: alloc,
			Now:       func() time.Time { return clock },
		}
	})

	// readyLease creates a template with maxTTLSeconds 3600, a Ready GameServer and a lease with
	// the given TTL, and reconciles the lease to Ready.
	readyLease := func(ttl int32) (*spawnpointv1alpha1.ServerLease, *agonesv1.GameServer) {
		createTemplate(ns, withMaxTTL(3600))
		gs := createFleetGameServer(ns, "gs-a", agonesv1.GameServerStateReady, true)
		lease := createLease(ns, "match-1", ttl, nil)
		reconcileLease(r, lease)
		lease = getLease(lease)
		ExpectWithOffset(1, lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseReady))
		drainEvents(recorder)
		return lease, gs
	}

	It("allocates a Ready GameServer and publishes endpoint and credentials", func() {
		createTemplate(ns, nil)
		createFleetGameServer(ns, "gs-a", agonesv1.GameServerStateReady, true)
		other := createFleetGameServer(ns, "gs-b", agonesv1.GameServerStateReady, true)
		lease := createLease(ns, "match-4711", 600, func(l *spawnpointv1alpha1.ServerLease) {
			l.Spec.Labels = map[string]spawnpointv1alpha1.LabelValue{"konventix.match-id": "4711"}
		})

		res := reconcileLease(r, lease)
		Expect(res.RequeueAfter).To(Equal(600*time.Second), "wakes up at expiresAt")
		Expect(alloc.calls).To(Equal(1))

		lease = getLease(lease)
		Expect(lease.Finalizers).To(ContainElement(spawnpointv1alpha1.LeaseFinalizer))
		st := lease.Status
		Expect(st.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseReady))
		Expect(st.GameServerName).To(Equal("gs-a"))
		Expect(st.Build).To(Equal(testLeaseBuild))
		Expect(st.Endpoint).To(Equal(&spawnpointv1alpha1.LeaseEndpoint{Host: testLeaseIP, Port: 27015, TVPort: 27020}))
		Expect(st.CredentialsRef).To(Equal(lease.Name + "-credentials"))
		Expect(st.AllocatedAt.Time).To(Equal(clock.Truncate(time.Second)))
		Expect(st.ExpiresAt.Time).To(Equal(st.AllocatedAt.Add(600 * time.Second)))
		Expect(st.ObservedGeneration).To(Equal(lease.Generation))
		Expect(st.NotifiedPhase).To(BeEmpty(), "webhooks are disabled here, see webhook_test.go")
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionAllocated, metav1.ConditionTrue, ReasonAllocated)
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionTrue, ReasonLeaseReady)

		gs := getGameServer(&agonesv1.GameServer{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gs-a"}})
		Expect(gs.Status.State).To(Equal(agonesv1.GameServerStateAllocated))
		Expect(gs.Labels).To(HaveKeyWithValue(spawnpointv1alpha1.LabelLease, lease.Name))
		Expect(gs.Labels).To(HaveKeyWithValue("konventix.match-id", "4711"))
		Expect(gs.Annotations).To(HaveKeyWithValue(spawnpointv1alpha1.AnnotationLeaseUID, string(lease.UID)))
		Expect(getGameServer(other).Status.State).To(Equal(agonesv1.GameServerStateReady))
		expectNoPasswordAnnotation(gs, testLeasePassword)
		Expect(fmt.Sprintf("%+v", lease.Status)).NotTo(ContainSubstring(testLeasePassword))

		secret := getSecret(ns, st.CredentialsRef)
		Expect(metav1.IsControlledBy(secret, lease)).To(BeTrue())
		Expect(*secret.Immutable).To(BeTrue())
		Expect(secret.Labels).To(HaveKeyWithValue(spawnpointv1alpha1.LabelLease, lease.Name))
		Expect(secret.Data).To(HaveLen(2))
		Expect(secret.Data).To(HaveKeyWithValue("rconPassword", []byte(testLeasePassword)))
		Expect(secret.Data).To(HaveKeyWithValue("serverPassword", BeEmpty()))

		evs := drainEvents(recorder)
		Expect(evs).To(ConsistOf(ContainSubstring(EventLeaseReady)))
		for _, e := range evs {
			Expect(e).NotTo(ContainSubstring(testLeasePassword))
		}
		Expect(testutil.CollectAndCount(allocationDuration, "spawnpoint_allocation_duration_seconds")).To(BeNumerically(">=", 1))
		Expect(testutil.CollectAndCompare(NewLeaseCollector(k8sClient, ns), strings.NewReader(`
# HELP spawnpoint_leases Number of ServerLeases by phase and template.
# TYPE spawnpoint_leases gauge
spawnpoint_leases{phase="Allocating",template="cs2-competitive"} 0
spawnpoint_leases{phase="Expired",template="cs2-competitive"} 0
spawnpoint_leases{phase="Failed",template="cs2-competitive"} 0
spawnpoint_leases{phase="Pending",template="cs2-competitive"} 0
spawnpoint_leases{phase="Ready",template="cs2-competitive"} 1
spawnpoint_leases{phase="Released",template="cs2-competitive"} 0
`), "spawnpoint_leases")).To(Succeed())

		By("reconciling again without changes")
		expectLeaseNoChange(r, lease)
		Expect(alloc.calls).To(Equal(1))
	})

	DescribeTable("fails a lease that does not fit its template",
		func(withTemplate bool, ttl int32, reason string) {
			if withTemplate {
				createTemplate(ns, withMaxTTL(3600))
			}
			createFleetGameServer(ns, "gs-a", agonesv1.GameServerStateReady, true)
			lease := createLease(ns, "match-1", ttl, nil)
			reconcileLease(r, lease)

			lease = getLease(lease)
			Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseFailed))
			expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionAllocated, metav1.ConditionFalse, reason)
			expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, reason)
			Expect(alloc.calls).To(BeZero())
			Expect(drainEvents(recorder)).To(ConsistOf(And(HavePrefix(corev1.EventTypeWarning), ContainSubstring(EventLeaseFailed))))
			expectLeaseNoChange(r, lease)
		},
		Entry("missing template", false, int32(600), ReasonTemplateNotFound),
		Entry("ttlSeconds above maxTTLSeconds", true, int32(3601), ReasonTTLExceedsMax),
	)

	DescribeTable("deletes finished leases after the retention",
		func(retention time.Duration, expire bool) {
			r.Retention = retention
			var lease *spawnpointv1alpha1.ServerLease
			if expire {
				lease, _ = readyLease(60)
				clock = lease.Status.ExpiresAt.Time
				res := reconcileLease(r, lease)
				Expect(getLease(lease).Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseExpired))
				Expect(res.RequeueAfter).To(Equal(retention))
			} else {
				lease = createLease(ns, "match-1", 600, nil) // no template: Failed
				res := reconcileLease(r, lease)
				Expect(getLease(lease).Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseFailed))
				Expect(res.RequeueAfter).To(Equal(retention), "requeued until finishedAt + retention")
			}
			lease = getLease(lease)
			Expect(lease.Status.FinishedAt.Time).To(Equal(clock.Truncate(time.Second)))
			expectLeaseNoChange(r, lease)

			clock = lease.Status.FinishedAt.Add(retention - time.Second)
			Expect(reconcileLease(r, lease).RequeueAfter).To(Equal(time.Second))
			Expect(getLease(lease).DeletionTimestamp).To(BeNil())

			clock = lease.Status.FinishedAt.Add(retention)
			Expect(reconcileLease(r, lease).RequeueAfter).To(BeZero())
			Expect(getLease(lease).DeletionTimestamp).NotTo(BeNil(), "deleted after the retention")
			reconcileLease(r, lease)
			expectLeaseGone(lease)
			Expect(drainEvents(recorder)).To(BeEmpty(), "no release event for a finished lease")
		},
		Entry("Failed", time.Hour, false),
		Entry("Expired", 72*time.Hour, true),
	)

	It("keeps finished leases with retention 0", func() {
		r.Retention = 0
		lease := createLease(ns, "match-1", 600, nil)
		Expect(reconcileLease(r, lease).RequeueAfter).To(BeZero())
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseFailed))
		clock = clock.Add(1000 * time.Hour)
		expectLeaseNoChange(r, lease)
		Expect(getLease(lease).DeletionTimestamp).To(BeNil())
	})

	It("sets finishedAt on a finished lease that lacks it", func() {
		r.Retention = time.Hour
		lease := createLease(ns, "match-1", 600, nil)
		reconcileLease(r, lease)
		lease = getLease(lease)
		lease.Status.FinishedAt = nil
		Expect(k8sClient.Status().Update(ctx, lease)).To(Succeed())
		clock = clock.Add(10 * time.Hour)
		Expect(reconcileLease(r, lease).RequeueAfter).To(Equal(time.Hour))
		Expect(getLease(lease).Status.FinishedAt.Time).To(Equal(clock.Truncate(time.Second)))
	})

	It("retries without capacity and fails after allocationDeadlineSeconds", func() {
		createTemplate(ns, nil)
		lease := createLease(ns, "match-1", 600, func(l *spawnpointv1alpha1.ServerLease) {
			l.Spec.AllocationDeadlineSeconds = new(int32(30))
		})
		created := getLease(lease).CreationTimestamp.Time

		res := reconcileLease(r, lease)
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseAllocating))
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionAllocated, metav1.ConditionFalse, ReasonNoCapacity)
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, ReasonAllocating)
		Expect(res.RequeueAfter).To(Equal(allocationRetryMin))
		Expect(drainEvents(recorder)).To(BeEmpty())
		expectLeaseNoChange(r, lease)

		By("hitting contention later, the wait grows with the time waited")
		alloc.contention = true
		clock = created.Add(20 * time.Second)
		res = reconcileLease(r, lease)
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseAllocating))
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionAllocated, metav1.ConditionFalse, ReasonContention)
		Expect(res.RequeueAfter).To(BeNumerically(">=", 4*time.Second))
		Expect(res.RequeueAfter).To(BeNumerically("<=", 11*time.Second), "not past the deadline")

		By("passing the deadline")
		calls := alloc.calls
		clock = created.Add(31 * time.Second)
		res = reconcileLease(r, lease)
		Expect(res.RequeueAfter).To(BeZero())
		Expect(alloc.calls).To(Equal(calls), "no allocation after the deadline")
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseFailed))
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, ReasonNoCapacity)
		Expect(drainEvents(recorder)).To(ConsistOf(ContainSubstring(EventLeaseFailed)))
		expectLeaseNoChange(r, lease)

		By("deleting the Failed lease removes it without a release event")
		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())
		reconcileLease(r, lease)
		expectLeaseGone(lease)
		Expect(drainEvents(recorder)).To(BeEmpty())
	})

	It("adopts a GameServer allocated before a restart instead of allocating again", func() {
		createTemplate(ns, nil)
		lease := createLease(ns, "match-1", 600, nil)
		reconcileLease(r, lease)
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseAllocating))
		Expect(alloc.calls).To(Equal(1))

		By("finding a GameServer that an allocation before the restart labelled for the lease")
		adopted := createFleetGameServer(ns, "gs-z", agonesv1.GameServerStateAllocated, true)
		adopted.Labels[spawnpointv1alpha1.LabelLease] = lease.Name
		adopted.Annotations[spawnpointv1alpha1.AnnotationLeaseUID] = string(lease.UID)
		Expect(k8sClient.Update(ctx, adopted)).To(Succeed())
		free := createFleetGameServer(ns, "gs-a", agonesv1.GameServerStateReady, true)

		reconcileLease(r, lease)
		Expect(alloc.calls).To(Equal(1), "no second allocation")
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseReady))
		Expect(lease.Status.GameServerName).To(Equal(adopted.Name))
		Expect(getGameServer(free).Status.State).To(Equal(agonesv1.GameServerStateReady))
		Expect(getGameServer(free).Labels).NotTo(HaveKey(spawnpointv1alpha1.LabelLease))
		expectLeaseNoChange(r, lease)
	})

	It("never allocates twice when the status update after an allocation is lost", func() {
		createTemplate(ns, nil)
		createFleetGameServer(ns, "gs-a", agonesv1.GameServerStateReady, true)
		second := createFleetGameServer(ns, "gs-b", agonesv1.GameServerStateReady, true)
		lease := createLease(ns, "match-1", 600, nil)

		By("allocating while every status update fails")
		watching, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		failing := *r
		failing.Client = interceptor.NewClient(watching, interceptor.Funcs{
			SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
				return apierrors.NewConflict(spawnpointv1alpha1.GroupVersion.WithResource("serverleases").GroupResource(),
					lease.Name, nil)
			},
		})
		res := reconcileLease(&failing, lease)
		Expect(res.RequeueAfter).To(Equal(conflictRetry))
		Expect(alloc.calls).To(Equal(1))
		Expect(getLease(lease).Status.Phase).To(BeEmpty(), "status was not written")
		Expect(drainEvents(recorder)).To(BeEmpty(), "no event for an unwritten phase")

		By("reconciling again")
		reconcileLease(r, lease)
		Expect(alloc.calls).To(Equal(1), "the labelled GameServer is found, no second allocation")
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseReady))
		Expect(lease.Status.GameServerName).To(Equal("gs-a"))
		Expect(getGameServer(second).Status.State).To(Equal(agonesv1.GameServerStateReady))
		Expect(countLeaseGameServers(ns, lease.Name)).To(Equal(1))
		Expect(drainEvents(recorder)).To(ConsistOf(ContainSubstring(EventLeaseReady)))
		expectLeaseNoChange(r, lease)
	})

	It("releases a GameServer from an unrecorded allocation when the lease is deleted", func() {
		createTemplate(ns, nil)
		createFleetGameServer(ns, "gs-a", agonesv1.GameServerStateReady, true)
		lease := createLease(ns, "match-1", 600, nil)
		// Allocate the way an earlier run would have, without a status.
		_, err := alloc.Allocate(ctx, AllocationRequest{Namespace: ns, Fleet: testTemplate,
			Labels: map[string]string{spawnpointv1alpha1.LabelLease: lease.Name}})
		Expect(err).NotTo(HaveOccurred())
		lease = getLease(lease)
		lease.Finalizers = append(lease.Finalizers, spawnpointv1alpha1.LeaseFinalizer)
		Expect(k8sClient.Update(ctx, lease)).To(Succeed())

		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())
		reconcileLease(r, lease)
		expectLeaseGone(lease)
		Expect(countLeaseGameServers(ns, lease.Name)).To(BeZero())
		Expect(drainEvents(recorder)).To(ConsistOf(ContainSubstring(EventLeaseReleased)))
	})

	It("does not adopt the GameServer of an earlier lease with the same name", func() {
		createTemplate(ns, nil)
		stale := createFleetGameServer(ns, "gs-a", agonesv1.GameServerStateAllocated, true)
		lease := createLease(ns, "match-1", 600, nil)
		stale.Labels[spawnpointv1alpha1.LabelLease] = lease.Name
		stale.Annotations[spawnpointv1alpha1.AnnotationLeaseUID] = "uid-of-a-released-lease"
		Expect(k8sClient.Update(ctx, stale)).To(Succeed())
		createFleetGameServer(ns, "gs-b", agonesv1.GameServerStateReady, true)

		reconcileLease(r, lease)
		Expect(alloc.calls).To(Equal(1))
		Expect(getLease(lease).Status.GameServerName).To(Equal("gs-b"))
	})

	It("expires the lease at expiresAt and deletes GameServer and Secret", func() {
		lease, gs := readyLease(120)
		expectLeaseNoChange(r, lease)

		clock = lease.Status.ExpiresAt.Add(-time.Second)
		res := reconcileLease(r, lease)
		Expect(res.RequeueAfter).To(Equal(time.Second))
		Expect(getLease(lease).Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseReady))

		clock = lease.Status.ExpiresAt.Time
		res = reconcileLease(r, lease)
		Expect(res.RequeueAfter).To(BeZero())
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseExpired))
		Expect(lease.Status.Endpoint).NotTo(BeNil(), "kept for reference")
		Expect(lease.Status.CredentialsRef).To(BeEmpty())
		Expect(lease.Status.GameServerName).To(Equal(gs.Name), "kept for tracing")
		Expect(lease.Status.FinishedAt.Time).To(Equal(clock.Truncate(time.Second)))
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionAllocated, metav1.ConditionFalse, ReasonLeaseExpired)
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, ReasonLeaseExpired)
		expectGameServerGone(gs)
		expectSecretGone(ns, lease.Name+"-credentials")
		Expect(drainEvents(recorder)).To(ConsistOf(ContainSubstring(EventLeaseExpired)))
		expectLeaseNoChange(r, lease)

		By("deleting the Expired lease removes it without a release event")
		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())
		reconcileLease(r, lease)
		expectLeaseGone(lease)
		Expect(drainEvents(recorder)).To(BeEmpty())
	})

	It("extends expiresAt on renew, from allocatedAt and capped by maxTTLSeconds", func() {
		lease, _ := readyLease(600)
		allocated := lease.Status.AllocatedAt.Time
		clock = allocated.Add(500 * time.Second)

		lease.Spec.TTLSeconds = 1200
		Expect(k8sClient.Update(ctx, lease)).To(Succeed())
		res := reconcileLease(r, lease)
		Expect(res.RequeueAfter).To(Equal(700 * time.Second))
		lease = getLease(lease)
		Expect(lease.Status.ExpiresAt.Time).To(Equal(allocated.Add(1200 * time.Second)))
		Expect(lease.Status.ObservedGeneration).To(Equal(lease.Generation))
		Expect(drainEvents(recorder)).To(ConsistOf(ContainSubstring(EventLeaseRenewed)))
		expectLeaseNoChange(r, lease)

		By("renewing past the template's maxTTLSeconds")
		lease.Spec.TTLSeconds = 7200
		Expect(k8sClient.Update(ctx, lease)).To(Succeed())
		reconcileLease(r, lease)
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseReady))
		Expect(lease.Status.ExpiresAt.Time).To(Equal(allocated.Add(3600 * time.Second)))
		c := expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionTrue, ReasonLeaseReady)
		Expect(c.Message).To(ContainSubstring("capped"))
		Expect(drainEvents(recorder)).To(ConsistOf(ContainSubstring(EventLeaseRenewed),
			And(HavePrefix(corev1.EventTypeWarning), ContainSubstring(EventTTLCapped))))
		expectLeaseNoChange(r, lease)
	})

	It("releases a Ready lease on delete: GameServer and Secret go, then the finalizer", func() {
		lease, gs := readyLease(600)
		secret := lease.Status.CredentialsRef
		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())

		reconcileLease(r, lease)
		expectLeaseGone(lease)
		expectGameServerGone(gs)
		expectSecretGone(ns, secret)
		Expect(drainEvents(recorder)).To(ConsistOf(ContainSubstring(EventLeaseReleased)))
	})

	It("recreates a deleted credentials Secret while Ready", func() {
		lease, _ := readyLease(600)
		Expect(k8sClient.Delete(ctx, getSecret(ns, lease.Status.CredentialsRef))).To(Succeed())
		reconcileLease(r, lease)
		Expect(getSecret(ns, lease.Status.CredentialsRef).Data).To(HaveKeyWithValue("rconPassword", []byte(testLeasePassword)))
		Expect(getLease(lease).ResourceVersion).To(Equal(lease.ResourceVersion))
	})

	DescribeTable("fails a Ready lease whose GameServer is lost",
		func(lose func(*agonesv1.GameServer)) {
			lease, gs := readyLease(600)
			lose(getGameServer(gs))

			reconcileLease(r, lease)
			lease = getLease(lease)
			Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseFailed))
			Expect(lease.Status.Endpoint).NotTo(BeNil(), "kept for reference")
			Expect(lease.Status.CredentialsRef).To(BeEmpty())
			expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionAllocated, metav1.ConditionFalse, ReasonGameServerLost)
			expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, ReasonGameServerLost)
			expectGameServerGone(gs)
			expectSecretGone(ns, lease.Name+"-credentials")
			Expect(drainEvents(recorder)).To(ConsistOf(ContainSubstring(EventLeaseFailed)))
			expectLeaseNoChange(r, lease)
		},
		Entry("deleted", func(gs *agonesv1.GameServer) { Expect(k8sClient.Delete(ctx, gs)).To(Succeed()) }),
		Entry("unhealthy", func(gs *agonesv1.GameServer) {
			gs.Status.State = agonesv1.GameServerStateUnhealthy
			Expect(k8sClient.Update(ctx, gs)).To(Succeed())
		}),
	)

	It("waits for the server's address and password, then fails with ServerNotReady", func() {
		createTemplate(ns, nil)
		gs := createFleetGameServer(ns, "gs-a", agonesv1.GameServerStateReady, false)
		lease := createLease(ns, "match-1", 600, nil)

		res := reconcileLease(r, lease)
		Expect(res.RequeueAfter).To(Equal(serverDataPoll))
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseAllocating))
		Expect(lease.Status.GameServerName).To(Equal(gs.Name))
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionAllocated, metav1.ConditionTrue, ReasonAllocated)
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, ReasonWaitingForServer)
		expectLeaseNoChange(r, lease)

		clock = lease.Status.AllocatedAt.Add(serverDataTimeout)
		reconcileLease(r, lease)
		Expect(alloc.calls).To(Equal(1))
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseFailed))
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, ReasonServerNotReady)
		expectGameServerGone(gs)
	})

	It("waits for the RCON password Secret of the GameServer", func() {
		createTemplate(ns, nil)
		gs := createFleetGameServer(ns, "gs-a", agonesv1.GameServerStateReady, false)
		gs.Annotations = map[string]string{spawnpointv1alpha1.AnnotationPublicAddress: testLeaseIP}
		Expect(k8sClient.Update(ctx, gs)).To(Succeed())
		lease := createLease(ns, "match-1", 600, nil)

		reconcileLease(r, lease)
		lease = getLease(lease)
		cond := expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, ReasonWaitingForServer)
		Expect(cond.Message).To(ContainSubstring("RCON password Secret gs-a-rcon"))
		Expect(cond.Message).NotTo(ContainSubstring(spawnpointv1alpha1.AnnotationPublicAddress))

		By("a Secret of that name that does not belong to the GameServer is ignored")
		createRCONSecret(gs, "ffffffffffffffffffffffffffffffff", false)
		reconcileLease(r, lease)
		Expect(getLease(lease).Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseAllocating))
		Expect(k8sClient.Delete(ctx, getSecret(ns, "gs-a-rcon"))).To(Succeed())

		By("the sidecar stored the password")
		createRCONSecret(getGameServer(gs), testLeasePassword, true)
		reconcileLease(r, lease)
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseReady))
		Expect(getSecret(ns, lease.Status.CredentialsRef).Data).To(HaveKeyWithValue("rconPassword", []byte(testLeasePassword)))
		expectNoPasswordAnnotation(getGameServer(gs), testLeasePassword)
	})

	It("ignores the legacy password annotation of a GameServer without RCON Secret", func() {
		createTemplate(ns, nil)
		gs := createFleetGameServer(ns, "gs-a", agonesv1.GameServerStateReady, false)
		gs.Annotations = map[string]string{spawnpointv1alpha1.AnnotationPublicAddress: testLeaseIP}
		gs.Annotations[spawnpointv1alpha1.AnnotationRCONPassword] = testLeasePassword
		Expect(k8sClient.Update(ctx, gs)).To(Succeed())
		lease := createLease(ns, "match-1", 600, nil)

		reconcileLease(r, lease)
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseAllocating))
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, ReasonWaitingForServer)
		Expect(lease.Status.CredentialsRef).To(BeEmpty())

		clock = lease.Status.AllocatedAt.Add(serverDataTimeout)
		reconcileLease(r, lease)
		lease = getLease(lease)
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseFailed))
		expectLeaseCondition(lease, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, ReasonServerNotReady)
		expectGameServerGone(gs)
	})
})

func TestAllocationRetry(t *testing.T) {
	for _, tc := range []struct {
		waited, remaining, want time.Duration
	}{
		{0, time.Minute, time.Second},
		{2 * time.Second, time.Minute, time.Second},
		{20 * time.Second, time.Minute, 5 * time.Second},
		{10 * time.Minute, time.Hour, 15 * time.Second},
		{20 * time.Second, 2 * time.Second, 2100 * time.Millisecond},
	} {
		if got := allocationRetry(tc.waited, tc.remaining); got != tc.want {
			t.Errorf("allocationRetry(%s, %s) = %s, want %s", tc.waited, tc.remaining, got, tc.want)
		}
	}
}

func TestNewGameServerAllocation(t *testing.T) {
	gsa := newGameServerAllocation(AllocationRequest{Namespace: "cs2", Fleet: "tpl",
		Labels: map[string]string{"a": "b"}, Annotations: map[string]string{"c": "d"}})
	if gsa.Namespace != "cs2" || len(gsa.Spec.Selectors) != 1 {
		t.Fatalf("unexpected allocation %+v", gsa)
	}
	sel := gsa.Spec.Selectors[0]
	if sel.MatchLabels[agonesv1.FleetNameLabel] != "tpl" || *sel.GameServerState != agonesv1.GameServerStateReady {
		t.Errorf("unexpected selector %+v", sel)
	}
	if gsa.Spec.MetaPatch.Labels["a"] != "b" || gsa.Spec.MetaPatch.Annotations["c"] != "d" {
		t.Errorf("unexpected metadata patch %+v", gsa.Spec.MetaPatch)
	}
}

// createFleetGameServer creates a GameServer of the test template's Fleet in the given state. With
// published it carries what the template controller and the sidecar set before Ready.
func createFleetGameServer(ns, name string, state agonesv1.GameServerState, published bool) *agonesv1.GameServer {
	gs := &agonesv1.GameServer{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns,
			Labels: map[string]string{
				agonesv1.FleetNameLabel:           testTemplate,
				spawnpointv1alpha1.LabelTemplate:  testTemplate,
				spawnpointv1alpha1.LabelGameBuild: testLeaseBuild,
			},
			Annotations: map[string]string{},
		},
		Spec: agonesv1.GameServerSpec{
			Container: cs2Container,
			Template:  corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: cs2Container, Image: testCS2Image}}}},
		},
		Status: agonesv1.GameServerStatus{State: state, Address: "172.18.0.4"},
	}
	if published {
		gs.Annotations[spawnpointv1alpha1.AnnotationPublicAddress] = testLeaseIP
		gs.Annotations[spawnpointv1alpha1.AnnotationSDKPublicAddress] = testLeaseIP + ":27015"
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, gs)).To(Succeed())
	if published {
		createRCONSecret(gs, testLeasePassword, true)
	}
	return gs
}

// createRCONSecret creates the Secret "<gameserver>-rcon" as the api role's internal endpoint does
// for the sidecar (spec §7, §9); owned says whether it is controlled by the GameServer.
func createRCONSecret(gs *agonesv1.GameServer, password string, owned bool) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: spawnpointv1alpha1.RCONSecretName(gs.Name), Namespace: gs.Namespace},
		Immutable:  new(true),
		Data:       map[string][]byte{spawnpointv1alpha1.RCONSecretKey: []byte(password)},
	}
	if owned {
		secret.OwnerReferences = []metav1.OwnerReference{{APIVersion: agonesv1.SchemeGroupVersion.String(), Kind: "GameServer",
			Name: gs.Name, UID: gs.UID, Controller: new(true)}}
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, secret)).To(Succeed())
}

// expectNoPasswordAnnotation checks that no annotation of the GameServer holds the RCON password
// (spec §19: it is never an annotation).
func expectNoPasswordAnnotation(gs *agonesv1.GameServer, password string) {
	for k, v := range gs.Annotations {
		ExpectWithOffset(1, v).NotTo(ContainSubstring(password), "annotation %s holds the RCON password", k)
	}
}

// withMaxTTL sets the template's maxTTLSeconds (and a defaultTTLSeconds below it).
func withMaxTTL(seconds int32) func(*spawnpointv1alpha1.ServerTemplate) {
	return func(t *spawnpointv1alpha1.ServerTemplate) {
		t.Spec.MaxTTLSeconds = new(seconds)
		t.Spec.DefaultTTLSeconds = new(int32(60))
	}
}

func createLease(ns, key string, ttl int32, mutate func(*spawnpointv1alpha1.ServerLease)) *spawnpointv1alpha1.ServerLease {
	lease := &spawnpointv1alpha1.ServerLease{
		ObjectMeta: metav1.ObjectMeta{Name: spawnpointv1alpha1.LeaseNameForIdempotencyKey(key), Namespace: ns},
		Spec: spawnpointv1alpha1.ServerLeaseSpec{
			TemplateRef:    testTemplate,
			IdempotencyKey: key,
			TTLSeconds:     ttl,
		},
	}
	if mutate != nil {
		mutate(lease)
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, lease)).To(Succeed())
	return lease
}

func reconcileLease(r *ServerLeaseReconciler, lease *spawnpointv1alpha1.ServerLease) ctrl.Result {
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(lease)})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return res
}

func getLease(lease *spawnpointv1alpha1.ServerLease) *spawnpointv1alpha1.ServerLease {
	got := &spawnpointv1alpha1.ServerLease{}
	ExpectWithOffset(1, k8sClient.Get(ctx, client.ObjectKeyFromObject(lease), got)).To(Succeed())
	return got
}

func getSecret(ns, name string) *corev1.Secret {
	s := &corev1.Secret{}
	ExpectWithOffset(1, k8sClient.Get(ctx, key(ns, name), s)).To(Succeed())
	return s
}

func expectLeaseGone(lease *spawnpointv1alpha1.ServerLease) {
	err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lease), &spawnpointv1alpha1.ServerLease{})
	ExpectWithOffset(1, apierrors.IsNotFound(err)).To(BeTrue(), "lease still exists: %v", err)
}

func expectGameServerGone(gs *agonesv1.GameServer) {
	err := k8sClient.Get(ctx, client.ObjectKeyFromObject(gs), &agonesv1.GameServer{})
	ExpectWithOffset(1, apierrors.IsNotFound(err)).To(BeTrue(), "GameServer %s still exists: %v", gs.Name, err)
}

func expectSecretGone(ns, name string) {
	err := k8sClient.Get(ctx, key(ns, name), &corev1.Secret{})
	ExpectWithOffset(1, apierrors.IsNotFound(err)).To(BeTrue(), "Secret %s still exists: %v", name, err)
}

func countLeaseGameServers(ns, lease string) int {
	list := &agonesv1.GameServerList{}
	ExpectWithOffset(1, k8sClient.List(ctx, list, client.InNamespace(ns),
		client.MatchingLabels{spawnpointv1alpha1.LabelLease: lease})).To(Succeed())
	return len(list.Items)
}

func expectLeaseCondition(lease *spawnpointv1alpha1.ServerLease, condType string, status metav1.ConditionStatus, reason string) *metav1.Condition {
	c := meta.FindStatusCondition(lease.Status.Conditions, condType)
	ExpectWithOffset(1, c).NotTo(BeNil(), "condition %s missing", condType)
	ExpectWithOffset(1, c.Status).To(Equal(status), "condition %s: %s", condType, c.Message)
	ExpectWithOffset(1, c.Reason).To(Equal(reason), "condition %s: %s", condType, c.Message)
	ExpectWithOffset(1, c.ObservedGeneration).To(Equal(lease.Generation))
	return c
}

// expectLeaseNoChange reconciles once more and checks that neither the lease nor any GameServer or
// Secret changed and no event was emitted (spec §16 rule 3).
func expectLeaseNoChange(r *ServerLeaseReconciler, lease *spawnpointv1alpha1.ServerLease) {
	versions := func() map[string]string {
		out := map[string]string{"lease": getLease(lease).ResourceVersion}
		lists := map[string]client.ObjectList{"gameservers": &agonesv1.GameServerList{}, "secrets": &corev1.SecretList{}}
		for kind, list := range lists {
			ExpectWithOffset(2, k8sClient.List(ctx, list, client.InNamespace(lease.Namespace))).To(Succeed())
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
	reconcileLease(r, lease)
	ExpectWithOffset(1, versions()).To(Equal(before), "objects changed on a second reconcile")
	ExpectWithOffset(1, drainEvents(recorder)).To(BeEmpty(), "events on a second reconcile")
}
