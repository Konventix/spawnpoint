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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/notify"
)

const testWebhookSecret = "webhook-secret"

// webhookReceiver plays Konventix: it checks the signature and answers with a settable status.
type webhookReceiver struct {
	mu     sync.Mutex
	status int
	events []notify.Event
	bodies []string
}

func (w *webhookReceiver) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	defer GinkgoRecover()
	body, _ := io.ReadAll(req.Body)
	Expect(notify.Verify([]byte(testWebhookSecret), body, req.Header.Get(notify.HeaderSignature))).To(BeTrue())
	var ev notify.Event
	Expect(json.Unmarshal(body, &ev)).To(Succeed())
	Expect(req.Header.Get(notify.HeaderEventID)).To(Equal(ev.ID))
	w.mu.Lock()
	w.events = append(w.events, ev)
	w.bodies = append(w.bodies, string(body))
	status := w.status
	w.mu.Unlock()
	rw.WriteHeader(status)
}

func (w *webhookReceiver) setStatus(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.status = status
}

func (w *webhookReceiver) received() []notify.Event {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]notify.Event(nil), w.events...)
}

func newWebhook(giveUp time.Duration) (*webhookReceiver, *notify.Notifier) {
	recv := &webhookReceiver{status: http.StatusOK}
	srv := httptest.NewServer(recv)
	DeferCleanup(srv.Close)
	n, err := notify.New(notify.Config{URL: srv.URL, Secret: []byte(testWebhookSecret), GiveUp: giveUp, Timeout: 2 * time.Second})
	Expect(err).NotTo(HaveOccurred())
	return recv, n
}

var _ = Describe("Webhooks", func() {
	var (
		ns       string
		recorder *events.FakeRecorder
		clock    time.Time
		r        *ServerLeaseReconciler
		recv     *webhookReceiver
	)

	BeforeEach(func() {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "wh-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		ns = namespace.Name
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })
		recorder = events.NewFakeRecorder(100)
		clock = time.Now()
		var n *notify.Notifier
		recv, n = newWebhook(time.Hour)
		r = &ServerLeaseReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    scheme.Scheme,
			Recorder:  recorder,
			Allocator: &fakeAllocator{},
			Notifier:  n,
			Now:       func() time.Time { return clock },
		}
	})

	readyLease := func() *spawnpointv1alpha1.ServerLease {
		createTemplate(ns, withMaxTTL(3600))
		createFleetGameServer(ns, "gs-a", agonesv1.GameServerStateReady, true)
		lease := createLease(ns, "match-1", 600, func(l *spawnpointv1alpha1.ServerLease) {
			l.Spec.Labels = map[string]spawnpointv1alpha1.LabelValue{"konventix.match-id": "1"}
		})
		reconcileLease(r, lease)
		return getLease(lease)
	}

	It("delivers lease.ready once and records notifiedPhase", func() {
		lease := readyLease()
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseReady))
		Expect(lease.Status.NotifiedPhase).To(Equal(spawnpointv1alpha1.LeasePhaseReady))
		got := recv.received()
		Expect(got).To(HaveLen(1))
		Expect(got[0]).To(Equal(notify.Event{
			ID:         notify.EventID(lease.Name, string(lease.UID), "Ready"),
			Type:       notify.LeaseReady,
			OccurredAt: lease.Status.AllocatedAt.UTC().Format(time.RFC3339),
			Lease:      lease.Name,
			Labels:     map[string]string{"konventix.match-id": "1"},
		}))
		expectLeaseNoChange(r, lease)
		Expect(recv.received()).To(HaveLen(1), "no second delivery")
	})

	It("retries with growing waits until a 2xx, with identical bodies", func() {
		recv.setStatus(http.StatusInternalServerError)
		lease := readyLease()
		Expect(lease.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseReady))
		Expect(lease.Status.NotifiedPhase).To(BeEmpty())

		clock = clock.Add(8 * time.Second)
		res := reconcileLease(r, lease)
		Expect(res.RequeueAfter).To(BeNumerically("~", 8*time.Second, time.Second), "waits as long as since the transition")
		clock = clock.Add(res.RequeueAfter)
		res = reconcileLease(r, lease)
		Expect(res.RequeueAfter).To(BeNumerically("~", 16*time.Second, time.Second), "doubles")
		Expect(getLease(lease).Status.NotifiedPhase).To(BeEmpty())

		recv.setStatus(http.StatusNoContent)
		reconcileLease(r, lease)
		Expect(getLease(lease).Status.NotifiedPhase).To(Equal(spawnpointv1alpha1.LeasePhaseReady))
		recv.mu.Lock()
		bodies := recv.bodies
		recv.mu.Unlock()
		Expect(len(bodies)).To(BeNumerically(">=", 4))
		for _, b := range bodies {
			Expect(b).To(Equal(bodies[0]))
		}
	})

	It("keeps the finalizer of a released lease until lease.released is delivered", func() {
		lease := readyLease()
		gs := &agonesv1.GameServer{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: lease.Status.GameServerName}}
		recv.setStatus(http.StatusBadGateway)
		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())

		res := reconcileLease(r, lease)
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		held := getLease(lease)
		Expect(held.Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseReleased))
		Expect(held.Finalizers).To(ContainElement(spawnpointv1alpha1.LeaseFinalizer))
		expectGameServerGone(gs)
		expectSecretGone(ns, spawnpointv1alpha1.CredentialsSecretName(lease.Name))

		recv.setStatus(http.StatusOK)
		clock = clock.Add(res.RequeueAfter)
		reconcileLease(r, lease)
		expectLeaseGone(lease)
		got := recv.received()
		Expect(got[len(got)-1].Type).To(Equal(notify.LeaseReleased))
		Expect(got[len(got)-1].ID).To(Equal(notify.EventID(lease.Name, string(lease.UID), "Released")))
	})

	It("gives up after --webhook-give-up with a Warning event", func() {
		lease := readyLease()
		recv.setStatus(http.StatusServiceUnavailable)
		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())
		reconcileLease(r, lease)
		held := getLease(lease)
		Expect(held.Finalizers).To(ContainElement(spawnpointv1alpha1.LeaseFinalizer))
		drainEvents(recorder)

		clock = held.Status.FinishedAt.Add(time.Hour)
		reconcileLease(r, lease)
		expectLeaseGone(lease)
		Expect(drainEvents(recorder)).To(ConsistOf(And(HavePrefix(corev1.EventTypeWarning), ContainSubstring(EventWebhookGaveUp),
			ContainSubstring("lease.released"))))
	})

	It("delivers lease.failed and holds the retention until it is delivered", func() {
		r.Retention = 30 * time.Minute
		recv.setStatus(http.StatusServiceUnavailable)
		lease := createLease(ns, "match-1", 600, nil) // no template: Failed
		res := reconcileLease(r, lease)
		Expect(getLease(lease).Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseFailed))
		Expect(res.RequeueAfter).To(Equal(time.Second))

		clock = clock.Add(31 * time.Minute)
		reconcileLease(r, lease)
		Expect(getLease(lease).DeletionTimestamp).To(BeNil(), "retention waits for the webhook")

		recv.setStatus(http.StatusOK)
		reconcileLease(r, lease)
		Expect(getLease(lease).DeletionTimestamp).NotTo(BeNil(), "deleted once lease.failed is delivered")
		reconcileLease(r, lease)
		expectLeaseGone(lease)
		received := recv.received()
		types := make([]notify.EventType, 0, len(received))
		for _, e := range received {
			types = append(types, e.Type)
		}
		Expect(types).To(HaveEach(notify.LeaseFailed), "no lease.released for a Failed lease")
	})

	It("skips an unacknowledged event when the lease moves on", func() {
		lease := readyLease()
		Expect(lease.Status.NotifiedPhase).To(Equal(spawnpointv1alpha1.LeasePhaseReady))
		recv.setStatus(http.StatusInternalServerError)
		clock = lease.Status.ExpiresAt.Time
		reconcileLease(r, lease)
		Expect(getLease(lease).Status.Phase).To(Equal(spawnpointv1alpha1.LeasePhaseExpired))
		recv.setStatus(http.StatusOK)
		reconcileLease(r, lease)
		lease = getLease(lease)
		Expect(lease.Status.NotifiedPhase).To(Equal(spawnpointv1alpha1.LeasePhaseExpired))
		last := recv.received()[len(recv.received())-1]
		Expect(last.Type).To(Equal(notify.LeaseExpired))
		Expect(last.OccurredAt).To(Equal(lease.Status.FinishedAt.UTC().Format(time.RFC3339)))
	})

	It("delivers build.verified and build.failed", func() {
		builds, n := newWebhook(time.Hour)
		br := &GameBuildReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: scheme.Scheme, Recorder: recorder}
		// Without a notifier nothing is sent.
		for i, phase := range []spawnpointv1alpha1.GameBuildPhase{spawnpointv1alpha1.GameBuildPhaseVerified, spawnpointv1alpha1.GameBuildPhaseFailed} {
			gb := &spawnpointv1alpha1.GameBuild{
				ObjectMeta: metav1.ObjectMeta{Name: spawnpointv1alpha1.GameBuildName(spawnpointv1alpha1.GameCS2, []string{"7001", "7002"}[i]), Namespace: ns},
				Spec:       spawnpointv1alpha1.GameBuildSpec{Game: spawnpointv1alpha1.GameCS2, SteamAppID: 730, BuildID: []string{"7001", "7002"}[i]},
			}
			Expect(k8sClient.Create(ctx, gb)).To(Succeed())
			finished := metav1.NewTime(time.Now().Truncate(time.Second))
			gb.Status.Phase = phase
			gb.Status.FinishedAt = &finished
			Expect(k8sClient.Status().Update(ctx, gb)).To(Succeed())

			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gb)}
			br.Notifier = nil
			_, err := br.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(getBuild(gb).Status.NotifiedPhase).To(BeEmpty())

			br.Notifier = n
			_, err = br.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(getBuild(gb).Status.NotifiedPhase).To(Equal(phase))
			_, err = br.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
		}
		got := builds.received()
		Expect(got).To(HaveLen(2), "one delivery per build")
		Expect(got[0].Type).To(Equal(notify.BuildVerified))
		Expect(got[0].Build).To(Equal("cs2-7001"))
		Expect(got[1].Type).To(Equal(notify.BuildFailed))
		Expect(got[1].Labels).To(BeNil())
	})
})
