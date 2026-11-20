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
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/steam"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/steam/steamtest"
)

const testSteamKey = "FEEDFACEFEEDFACEFEEDFACEFEEDFACE"

var _ = Describe("SteamServerAccount Controller (token pool)", func() {
	var (
		ns       string
		recorder *events.FakeRecorder
		fake     *steamtest.Fake
		clock    time.Time
		r        *SteamServerAccountReconciler
	)

	BeforeEach(func() {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "ssa-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		ns = namespace.Name
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })
		fake = steamtest.Start(testSteamKey)
		DeferCleanup(fake.Close)
		client, err := steam.New(steam.Config{BaseURL: fake.URL(), Key: testSteamKey, Rate: 1000, Burst: 1000})
		Expect(err).NotTo(HaveOccurred())
		recorder = events.NewFakeRecorder(200)
		clock = time.Now().Truncate(time.Second)
		r = &SteamServerAccountReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    scheme.Scheme,
			Recorder:  recorder,
			Steam:     client,
			Config: TokenPoolConfig{
				AppID: 730, Min: 0, Reserve: 1, Max: 10,
				ShrinkDelay: time.Hour, SyncInterval: 10 * time.Minute,
				FleetMaxReplicas: 3, SteamToken: spawnpointv1alpha1.SteamTokenRequired,
			},
			Now: func() time.Time { return clock },
		}
	})

	reconcile := func() ctrl.Result {
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(ns, poolKeyName)})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return res
	}
	accounts := func() []spawnpointv1alpha1.SteamServerAccount {
		list := &spawnpointv1alpha1.SteamServerAccountList{}
		ExpectWithOffset(1, k8sClient.List(ctx, list, client.InNamespace(ns))).To(Succeed())
		slices.SortFunc(list.Items, func(a, b spawnpointv1alpha1.SteamServerAccount) int { return strings.Compare(a.Name, b.Name) })
		return list.Items
	}
	account := func(name string) *spawnpointv1alpha1.SteamServerAccount {
		a := &spawnpointv1alpha1.SteamServerAccount{}
		ExpectWithOffset(1, k8sClient.Get(ctx, key(ns, name), a)).To(Succeed())
		return a
	}
	secretToken := func(name string) string {
		s := &corev1.Secret{}
		ExpectWithOffset(1, k8sClient.Get(ctx, key(ns, spawnpointv1alpha1.SteamTokenSecretName(name)), s)).To(Succeed())
		return string(s.Data[spawnpointv1alpha1.SteamTokenSecretKey])
	}
	fakeToken := func(steamID string) string {
		a, ok := fake.Get(steamID)
		ExpectWithOffset(1, ok).To(BeTrue(), "Steam account %s", steamID)
		return a.Token
	}
	assign := func(name, gs string) {
		a := account(name)
		a.Status.Phase = spawnpointv1alpha1.SteamAccountPhaseAssigned
		a.Status.AssignedTo = gs
		a.Status.AssignedAt = &metav1.Time{Time: clock}
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, a)).To(Succeed())
	}
	// pool creates a token template (bufferSize 2: target 3 + reserve 1 = 4) and fills the pool.
	pool := func() []spawnpointv1alpha1.SteamServerAccount {
		createTemplate(ns, nil)
		reconcile() // CRs
		reconcile() // Steam accounts
		got := accounts()
		ExpectWithOffset(1, got).To(HaveLen(4))
		drainEvents(recorder)
		return got
	}
	gameServer := func(name string) *agonesv1.GameServer {
		return createGameServer(ns, testTemplate, name)
	}

	It("grows the pool to its target with Steam accounts and token Secrets, idempotently", func() {
		createTemplate(ns, nil)
		reconcile()
		got := accounts()
		Expect(got).To(HaveLen(4), "max(fleet max 3, bufferSize 2) + reserve 1")
		for i, a := range got {
			Expect(a.Name).To(Equal(fmt.Sprintf("gslt-730-%04d", i+1)))
			Expect(a.Spec.AppID).To(Equal(int32(730)))
			Expect(a.Spec.Memo).To(Equal("spawnpoint/" + ns + "/" + a.Name))
			Expect(a.Labels).To(HaveKeyWithValue(spawnpointv1alpha1.LabelSteamAppID, "730"))
			Expect(a.Finalizers).To(ContainElement(spawnpointv1alpha1.SteamAccountFinalizer))
		}
		Expect(fake.Accounts()).To(BeEmpty(), "Steam accounts follow in the next pass")

		res := reconcile()
		Expect(res.RequeueAfter).To(BeNumerically("~", 10*time.Minute, time.Second), "next sync")
		Expect(fake.Live()).To(HaveLen(4))
		for _, a := range accounts() {
			Expect(a.Status.Phase).To(Equal(spawnpointv1alpha1.SteamAccountPhaseFree))
			Expect(a.Status.SteamID).NotTo(BeEmpty())
			Expect(a.Status.TokenSecretRef).To(Equal(a.Name + "-token"))
			Expect(a.Status.LastCheckedAt.Time).To(BeTemporally("==", clock))
			Expect(meta.IsStatusConditionTrue(a.Status.Conditions, spawnpointv1alpha1.SteamAccountConditionTokenReady)).To(BeTrue())
			Expect(meta.IsStatusConditionTrue(a.Status.Conditions, spawnpointv1alpha1.SteamAccountConditionSynced)).To(BeTrue())
			Expect(secretToken(a.Name)).To(Equal(fakeToken(a.Status.SteamID)))
			sa, _ := fake.Get(a.Status.SteamID)
			Expect(sa.Memo).To(Equal(a.Spec.Memo))
			s := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, key(ns, a.Name+"-token"), s)).To(Succeed())
			Expect(metav1.IsControlledBy(s, &a)).To(BeTrue())
		}
		events := drainEvents(recorder)
		Expect(events).To(HaveLen(4))
		for _, e := range events {
			Expect(e).To(ContainSubstring(EventSteamAccountCreated))
			for _, a := range fake.Live() {
				Expect(e).NotTo(ContainSubstring(a.Token), "token in an event")
			}
		}

		By("reconciling again without changes")
		before := map[string]string{}
		for _, a := range accounts() {
			before[a.Name] = a.ResourceVersion
		}
		calls := fake.Calls(steam.MethodGetAccountList)
		reconcile()
		after := map[string]string{}
		for _, a := range accounts() {
			after[a.Name] = a.ResourceVersion
		}
		Expect(after).To(Equal(before))
		Expect(fake.Calls(steam.MethodGetAccountList)).To(Equal(calls), "no sync before the interval")
		Expect(drainEvents(recorder)).To(BeEmpty())
	})

	It("sizes the pool for a template's floor above --fleet-max-replicas", func() {
		createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) {
			t.Spec.BufferSize = new(int32(1))
			t.Spec.MinReplicas = new(int32(5))
		})
		reconcile()
		Expect(accounts()).To(HaveLen(6), "max(fleet max 3, bufferSize 1, minReplicas 5) + reserve 1")
	})

	It("does not count templates with steamToken disabled and honours min and max", func() {
		createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) { t.Spec.SteamToken = spawnpointv1alpha1.SteamTokenDisabled })
		reconcile()
		Expect(accounts()).To(BeEmpty())

		r.Config.Min = 2
		reconcile()
		Expect(accounts()).To(HaveLen(2))

		r.Config.Min = 0
		r.Config.Max = 3
		r.Config.SteamToken = spawnpointv1alpha1.SteamTokenDisabled
		createTemplateNamed(ns, "other", nil) // no own value: the default (disabled) applies
		reconcile()
		Expect(accounts()).To(HaveLen(2), "still no token template")
		other := &spawnpointv1alpha1.ServerTemplate{}
		Expect(k8sClient.Get(ctx, key(ns, "other"), other)).To(Succeed())
		other.Spec.SteamToken = spawnpointv1alpha1.SteamTokenRequired
		Expect(k8sClient.Update(ctx, other)).To(Succeed())
		reconcile()
		Expect(accounts()).To(HaveLen(3), "target 3+1 capped at max 3")
	})

	It("shrinks surplus accounts only after the shrink delay and deletes their Steam accounts", func() {
		got := pool()
		tpl := &spawnpointv1alpha1.ServerTemplate{}
		Expect(k8sClient.Get(ctx, key(ns, testTemplate), tpl)).To(Succeed())
		tpl.Spec.BufferSize = new(int32(0))
		Expect(k8sClient.Update(ctx, tpl)).To(Succeed())
		assign(got[0].Name, gameServer("gs-keep").Name)

		res := reconcile()
		Expect(res.RequeueAfter).To(BeNumerically("<=", time.Hour))
		// target = max(0, 1 assigned) + reserve 1 = 2: one free account is surplus, the largest name.
		surplus := func() []string {
			var out []string
			for _, a := range accounts() {
				if meta.IsStatusConditionTrue(a.Status.Conditions, spawnpointv1alpha1.SteamAccountConditionSurplus) {
					out = append(out, a.Name)
				}
			}
			return out
		}
		Expect(surplus()).To(ConsistOf("gslt-730-0004", "gslt-730-0003"))

		clock = clock.Add(30 * time.Minute)
		reconcile()
		Expect(accounts()).To(HaveLen(4), "not before the delay")

		clock = clock.Add(31 * time.Minute)
		reconcile()
		deleted := map[string]bool{}
		for _, a := range accounts() {
			if !a.DeletionTimestamp.IsZero() {
				deleted[a.Name] = true
			}
		}
		Expect(deleted).To(HaveLen(2))
		reconcile() // finalizer
		Expect(accounts()).To(HaveLen(2))
		for _, a := range got[2:] {
			sa, ok := fake.Get(a.Status.SteamID)
			Expect(ok).To(BeTrue())
			Expect(sa.Deleted).To(BeTrue(), "Steam account of %s deleted", a.Name)
		}
		Expect(account(got[0].Name).Status.AssignedTo).To(Equal("gs-keep"), "the assigned account stays")
	})

	It("releases an account only once its GameServer is gone", func() {
		got := pool()
		gs := gameServer("gs-a")
		assign(got[1].Name, gs.Name)

		reconcile()
		Expect(account(got[1].Name).Status.AssignedTo).To(Equal(gs.Name))

		By("a GameServer in deletion keeps its account")
		gs.Finalizers = []string{"test/hold"}
		Expect(k8sClient.Update(ctx, gs)).To(Succeed())
		Expect(k8sClient.Delete(ctx, gs)).To(Succeed())
		reconcile()
		Expect(account(got[1].Name).Status.Phase).To(Equal(spawnpointv1alpha1.SteamAccountPhaseAssigned))

		By("the GameServer is gone")
		current := &agonesv1.GameServer{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gs), current)).To(Succeed())
		current.Finalizers = nil
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(gs), &agonesv1.GameServer{}))
		}).Should(BeTrue())
		reconcile()
		a := account(got[1].Name)
		Expect(a.Status.Phase).To(Equal(spawnpointv1alpha1.SteamAccountPhaseFree))
		Expect(a.Status.AssignedTo).To(BeEmpty())
		Expect(a.Status.AssignedAt).To(BeNil())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring(EventSteamAccountReleased)))
	})

	It("resets expired tokens of free accounts, and of assigned ones only after their release", func() {
		got := pool()
		gs := gameServer("gs-b")
		assign(got[1].Name, gs.Name)
		oldFree, oldAssigned := secretToken(got[0].Name), secretToken(got[1].Name)
		fake.Expire(got[0].Status.SteamID)
		fake.Expire(got[1].Status.SteamID)

		clock = clock.Add(11 * time.Minute)
		reconcile()
		free := account(got[0].Name)
		Expect(free.Status.Phase).To(Equal(spawnpointv1alpha1.SteamAccountPhaseFree))
		Expect(secretToken(free.Name)).NotTo(Equal(oldFree))
		Expect(secretToken(free.Name)).To(Equal(fakeToken(free.Status.SteamID)))
		Expect(meta.IsStatusConditionTrue(free.Status.Conditions, spawnpointv1alpha1.SteamAccountConditionTokenReady)).To(BeTrue())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring(EventTokenReset)))

		assigned := account(got[1].Name)
		Expect(assigned.Status.Phase).To(Equal(spawnpointv1alpha1.SteamAccountPhaseAssigned))
		Expect(secretToken(assigned.Name)).To(Equal(oldAssigned), "the running server keeps its token")
		c := meta.FindStatusCondition(assigned.Status.Conditions, spawnpointv1alpha1.SteamAccountConditionTokenReady)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(ReasonTokenExpired))

		Expect(k8sClient.Delete(ctx, gs)).To(Succeed())
		reconcile() // release -> Expired, and the reset (Expired forces a sync)
		assigned = account(got[1].Name)
		Expect(assigned.Status.Phase).To(Equal(spawnpointv1alpha1.SteamAccountPhaseFree))
		Expect(secretToken(assigned.Name)).NotTo(Equal(oldAssigned))
		Expect(secretToken(assigned.Name)).To(Equal(fakeToken(assigned.Status.SteamID)))
	})

	It("follows tokens Steam regenerated (password reset of the Steam account)", func() {
		got := pool()
		fake.RegenerateAll()
		clock = clock.Add(11 * time.Minute)
		reconcile()
		for _, a := range got {
			Expect(secretToken(a.Name)).To(Equal(fakeToken(a.Status.SteamID)))
		}
	})

	It("deletes orphaned Steam accounts with its memo prefix and nothing else", func() {
		pool()
		orphan := fake.AddAccount(730, spawnpointv1alpha1.SteamAccountMemo(ns, "gslt-730-0099"))
		otherNamespace := fake.AddAccount(730, spawnpointv1alpha1.SteamAccountMemo("cs2-dev", "gslt-730-0001"))
		foreign := fake.AddAccount(730, "konventix test server")
		clock = clock.Add(11 * time.Minute)
		reconcile()
		for id, wantDeleted := range map[string]bool{orphan.SteamID: true, otherNamespace.SteamID: false, foreign.SteamID: false} {
			a, _ := fake.Get(id)
			Expect(a.Deleted).To(Equal(wantDeleted), "account %s (%s)", id, a.Memo)
		}
		Expect(fake.Live()).To(HaveLen(6))
	})

	It("adopts a Steam account with the memo of a CR that has no SteamID yet", func() {
		createTemplate(ns, nil)
		reconcile()
		existing := fake.AddAccount(730, spawnpointv1alpha1.SteamAccountMemo(ns, "gslt-730-0002"))
		reconcile()
		Expect(account("gslt-730-0002").Status.SteamID).To(Equal(existing.SteamID))
		Expect(secretToken("gslt-730-0002")).To(Equal(existing.Token))
		Expect(fake.Calls(steam.MethodCreateAccount)).To(Equal(3))
		Expect(fake.Live()).To(HaveLen(4))
	})

	It("marks an account Failed when Steam no longer knows it and replaces it", func() {
		got := pool()
		fake.Remove(got[2].Status.SteamID)
		clock = clock.Add(11 * time.Minute)
		reconcile()
		failed := account(got[2].Name)
		Expect(failed.Status.Phase).To(Equal(spawnpointv1alpha1.SteamAccountPhaseFailed))
		c := meta.FindStatusCondition(failed.Status.Conditions, spawnpointv1alpha1.SteamAccountConditionSynced)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(ReasonSteamAccountMissing))
		Expect(meta.IsStatusConditionTrue(failed.Status.Conditions, spawnpointv1alpha1.SteamAccountConditionSurplus)).To(BeTrue())
		Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring(EventSteamAccountFailed)))
		Expect(accounts()).To(HaveLen(5), "a replacement for the failed account")
		reconcile()
		Expect(fake.Live()).To(HaveLen(4))
	})

	It("backs off on Steam errors and counts them", func() {
		createTemplate(ns, nil)
		reconcile()
		before := steamErrors(steam.MethodCreateAccount)
		fake.FailNext(steam.MethodCreateAccount, http.StatusServiceUnavailable, 1)
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(ns, poolKeyName)})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring(testSteamKey))
		Expect(steamErrors(steam.MethodCreateAccount)).To(Equal(before + 1))
		first := account("gslt-730-0001")
		c := meta.FindStatusCondition(first.Status.Conditions, spawnpointv1alpha1.SteamAccountConditionTokenReady)
		Expect(c).NotTo(BeNil())
		Expect(c.Reason).To(Equal(ReasonSteamError))
		Expect(fake.Live()).To(BeEmpty(), "the pass stops at the first Steam error")

		fake.FailNext(steam.MethodGetAccountList, http.StatusTooManyRequests, 1)
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key(ns, poolKeyName)})
		Expect(err).To(HaveOccurred())
		Expect(steamErrors(steam.MethodGetAccountList)).To(BeNumerically(">=", 1))
	})

	It("deletes the Steam account with the CR, but waits while its GameServer exists", func() {
		got := pool()
		gs := gameServer("gs-c")
		assign(got[0].Name, gs.Name)
		Expect(k8sClient.Delete(ctx, account(got[0].Name))).To(Succeed())
		Expect(k8sClient.Delete(ctx, account(got[1].Name))).To(Succeed())
		res := reconcile()
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		sa, _ := fake.Get(got[1].Status.SteamID)
		Expect(sa.Deleted).To(BeTrue())
		sa, _ = fake.Get(got[0].Status.SteamID)
		Expect(sa.Deleted).To(BeFalse(), "assigned to an existing GameServer")
		Expect(account(got[0].Name).DeletionTimestamp).NotTo(BeNil())

		Expect(k8sClient.Delete(ctx, gs)).To(Succeed())
		reconcile()
		sa, _ = fake.Get(got[0].Status.SteamID)
		Expect(sa.Deleted).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key(ns, got[0].Name), &spawnpointv1alpha1.SteamServerAccount{}))).To(BeTrue())
	})

	It("reports spawnpoint_steam_accounts by phase", func() {
		got := pool()
		assign(got[0].Name, "gs-x")
		Expect(testutil.CollectAndCompare(NewSteamAccountCollector(k8sClient, ns), strings.NewReader(`
# HELP spawnpoint_steam_accounts Number of SteamServerAccounts by phase (Pending: no Steam account yet).
# TYPE spawnpoint_steam_accounts gauge
spawnpoint_steam_accounts{phase="Assigned"} 1
spawnpoint_steam_accounts{phase="Expired"} 0
spawnpoint_steam_accounts{phase="Failed"} 0
spawnpoint_steam_accounts{phase="Free"} 3
spawnpoint_steam_accounts{phase="Pending"} 0
`), "spawnpoint_steam_accounts")).To(Succeed())
	})
})

func createTemplateNamed(ns, name string, mutate func(*spawnpointv1alpha1.ServerTemplate)) {
	createTemplate(ns, func(t *spawnpointv1alpha1.ServerTemplate) {
		t.Name = name
		if mutate != nil {
			mutate(t)
		}
	})
}

// steamErrors reads spawnpoint_steam_api_errors_total{method}.
func steamErrors(method string) float64 {
	families, err := metrics.Registry.Gather()
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	for _, f := range families {
		if f.GetName() != "spawnpoint_steam_api_errors_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "method" && l.GetValue() == method {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}
