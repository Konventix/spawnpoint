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

package api

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/internalgen"
)

const (
	rconPathTest  = "/internal/v1/rcon-password"
	rconPassword1 = "0123456789abcdef0123456789abcdef"
	rconPassword2 = "fedcba9876543210fedcba9876543210"
)

func rconBody(gs, password string) string {
	return fmt.Sprintf(`{"gameServer":%q,"password":%q}`, gs, password)
}

func (h *internalHarness) storeRCON(token, body string) *response {
	h.t.Helper()
	return h.request(http.MethodPost, rconPathTest, token, body)
}

func getRCONSecret(t *testing.T, gs string) (*corev1.Secret, bool) {
	t.Helper()
	secret := &corev1.Secret{}
	err := k8s.Get(ctx(), client.ObjectKey{Namespace: testNamespace, Name: spawnpointv1alpha1.RCONSecretName(gs)}, secret)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), secret) })
	return secret, true
}

// expectNoSecretLeak checks that neither the answer nor any log line carries a password.
func expectNoSecretLeak(t *testing.T, h *internalHarness, resp *response, passwords ...string) {
	t.Helper()
	text := h.logs.text()
	for _, pw := range passwords {
		if strings.Contains(string(resp.body), pw) {
			t.Fatalf("the answer contains a password: %s", resp.body)
		}
		if strings.Contains(text, pw) {
			t.Fatalf("a password was logged:\n%s", text)
		}
	}
}

func TestRCONPasswordAuthentication(t *testing.T) {
	h := newInternalHarness(t)
	pod := createGameServerPod(t, "gs-rcon-auth", testGameServerSA)
	body := rconBody(pod.Name, rconPassword1)

	resp := h.storeRCON("", body)
	expectInternal(t, resp, http.StatusUnauthorized, "about:blank")
	if !strings.HasPrefix(resp.header.Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("WWW-Authenticate %q", resp.header.Get("WWW-Authenticate"))
	}
	expectInternal(t, h.storeRCON("garbage", body), http.StatusUnauthorized, "about:blank")
	expectInternal(t, h.storeRCON(podToken(t, testGameServerSA, pod, "kubernetes"), body), http.StatusUnauthorized, "about:blank")

	other := createGameServerPod(t, "gs-rcon-other-sa", "default")
	expectInternal(t, h.storeRCON(podToken(t, "default", other, testAudience), rconBody(other.Name, rconPassword1)),
		http.StatusForbidden, "about:blank")
	expectInternal(t, h.storeRCON(podToken(t, testGameServerSA, nil, testAudience), body), http.StatusForbidden, "about:blank")

	t.Log("a pod can only store the password of its own GameServer")
	victim := createGameServerPod(t, "gs-rcon-victim", testGameServerSA)
	resp = h.storeRCON(podToken(t, testGameServerSA, pod, testAudience), rconBody(victim.Name, rconPassword2))
	expectInternal(t, resp, http.StatusForbidden, ptGameServerMismatch.name)

	t.Log("a pod that is not a GameServer's pod")
	stray := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "stray-rcon", Namespace: testNamespace},
		Spec:       corev1.PodSpec{ServiceAccountName: testGameServerSA, Containers: []corev1.Container{{Name: "c", Image: "x:1"}}},
	}
	if err := k8s.Create(ctx(), stray); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), stray) })
	expectInternal(t, h.storeRCON(podToken(t, testGameServerSA, stray, testAudience), rconBody(stray.Name, rconPassword1)),
		http.StatusForbidden, "about:blank")

	for _, gs := range []string{pod.Name, other.Name, victim.Name, stray.Name} {
		if _, ok := getRCONSecret(t, gs); ok {
			t.Fatalf("a rejected call created the RCON Secret of %s", gs)
		}
	}
	expectNoSecretLeak(t, h, resp, rconPassword1, rconPassword2)
}

func TestRCONPasswordRequestValidation(t *testing.T) {
	h := newInternalHarness(t)
	pod := createGameServerPod(t, "gs-rcon-validate", testGameServerSA)
	token := podToken(t, testGameServerSA, pod, testAudience)
	for name, body := range map[string]string{
		"not json":         `{`,
		"no body":          ``,
		"missing password": fmt.Sprintf(`{"gameServer":%q}`, pod.Name),
		"missing name":     fmt.Sprintf(`{"password":%q}`, rconPassword1),
		"short password":   rconBody(pod.Name, "abc123"),
		"long password":    rconBody(pod.Name, strings.Repeat("a", 129)),
		"bad characters":   rconBody(pod.Name, "0123456789abcdef'; rcon_password x"),
		"extra":            fmt.Sprintf(`{"gameServer":%q,"password":%q,"x":1}`, pod.Name, rconPassword1),
		"wrong type":       fmt.Sprintf(`{"gameServer":%q,"password":42}`, pod.Name),
	} {
		t.Run(name, func(t *testing.T) {
			resp := h.storeRCON(token, body)
			expectInternal(t, resp, http.StatusBadRequest, "about:blank")
			expectNoSecretLeak(t, h, resp, rconPassword1, "0123456789abcdef'; rcon_password x")
		})
	}
	expectInternal(t, h.request(http.MethodGet, rconPathTest, token, ""), http.StatusMethodNotAllowed, "about:blank")
	if _, ok := getRCONSecret(t, pod.Name); ok {
		t.Fatal("an invalid request created the RCON Secret")
	}
}

func TestRCONPasswordStoresAndIsIdempotent(t *testing.T) {
	h := newInternalHarness(t)
	pod := createGameServerPod(t, "gs-rcon-store", testGameServerSA)
	gs := &agonesv1.GameServer{}
	if err := k8s.Get(ctx(), client.ObjectKey{Namespace: testNamespace, Name: pod.Name}, gs); err != nil {
		t.Fatal(err)
	}
	token := podToken(t, testGameServerSA, pod, testAudience)

	resp := h.storeRCON(token, rconBody(pod.Name, rconPassword1))
	expectInternal(t, resp, http.StatusOK, "")
	var got internalgen.RconPasswordResponse
	resp.decode(t, &got)
	if got.GameServer != pod.Name || got.Secret != pod.Name+"-rcon" {
		t.Fatalf("answer %+v", got)
	}
	if resp.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control %q", resp.header.Get("Cache-Control"))
	}
	secret, ok := getRCONSecret(t, pod.Name)
	if !ok {
		t.Fatal("no RCON Secret")
	}
	if !metav1.IsControlledBy(secret, gs) || secret.OwnerReferences[0].Kind != "GameServer" {
		t.Errorf("owner references %+v, want the GameServer as controller", secret.OwnerReferences)
	}
	if secret.Immutable == nil || !*secret.Immutable || secret.Type != corev1.SecretTypeOpaque {
		t.Errorf("Secret not an immutable Opaque Secret: %v %s", secret.Immutable, secret.Type)
	}
	if len(secret.Data) != 1 || string(secret.Data[spawnpointv1alpha1.RCONSecretKey]) != rconPassword1 {
		t.Errorf("Secret data keys %d, password stored: %t", len(secret.Data), string(secret.Data["rconPassword"]) == rconPassword1)
	}
	if secret.Labels[spawnpointv1alpha1.LabelGameServer] != pod.Name {
		t.Errorf("labels %v", secret.Labels)
	}

	t.Log("the same password again (sidecar retry or restart)")
	expectInternal(t, h.storeRCON(podToken(t, testGameServerSA, pod, testAudience), rconBody(pod.Name, rconPassword1)), http.StatusOK, "")

	t.Log("another password: a server never changes its password")
	resp = h.storeRCON(token, rconBody(pod.Name, rconPassword2))
	expectInternal(t, resp, http.StatusConflict, ptRCONPasswordConflict.name)
	if again, _ := getRCONSecret(t, pod.Name); string(again.Data[spawnpointv1alpha1.RCONSecretKey]) != rconPassword1 {
		t.Fatal("the stored password changed")
	}
	if gsNow := getGS(t, pod.Name); len(gsNow.Annotations) != 0 {
		for k, v := range gsNow.Annotations {
			if strings.Contains(v, rconPassword1) || strings.Contains(v, rconPassword2) {
				t.Fatalf("annotation %s holds the password", k)
			}
		}
	}

	text := h.logs.text()
	if !strings.Contains(text, "RCON password stored") || !strings.Contains(text, pod.Name+"-rcon") {
		t.Fatalf("no audit line:\n%s", text)
	}
	expectNoSecretLeak(t, h, resp, rconPassword1, rconPassword2)

	t.Log("the GameServer is being deleted")
	if err := k8s.Delete(ctx(), gs); err != nil {
		t.Fatal(err)
	}
	expectInternal(t, h.storeRCON(token, rconBody(pod.Name, rconPassword1)), http.StatusNotFound, "about:blank")
}

func getGS(t *testing.T, name string) *agonesv1.GameServer {
	t.Helper()
	gs := &agonesv1.GameServer{}
	if err := k8s.Get(ctx(), client.ObjectKey{Namespace: testNamespace, Name: name}, gs); err != nil {
		t.Fatal(err)
	}
	return gs
}

func TestRCONPasswordForeignAndStaleSecrets(t *testing.T) {
	h := newInternalHarness(t)

	t.Log("a Secret of that name that does not belong to the GameServer is never overwritten")
	pod := createGameServerPod(t, "gs-rcon-foreign", testGameServerSA)
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: pod.Name + "-rcon", Namespace: testNamespace},
		Data:       map[string][]byte{spawnpointv1alpha1.RCONSecretKey: []byte(rconPassword1)},
	}
	if err := k8s.Create(ctx(), foreign); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), foreign) })
	resp := h.storeRCON(podToken(t, testGameServerSA, pod, testAudience), rconBody(pod.Name, rconPassword1))
	expectInternal(t, resp, http.StatusConflict, ptRCONPasswordConflict.name)

	t.Log("the Secret of an earlier GameServer of the same name waits for the garbage collector")
	first := createGameServerPod(t, "gs-rcon-stale", testGameServerSA)
	expectInternal(t, h.storeRCON(podToken(t, testGameServerSA, first, testAudience), rconBody(first.Name, rconPassword1)), http.StatusOK, "")
	if _, ok := getRCONSecret(t, first.Name); !ok {
		t.Fatal("no RCON Secret")
	}
	if err := k8s.Delete(ctx(), getGS(t, first.Name)); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(ctx(), first, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	// envtest has no garbage collector: the Secret stays.
	second := createGameServerPod(t, "gs-rcon-stale", testGameServerSA)
	resp = h.storeRCON(podToken(t, testGameServerSA, second, testAudience), rconBody(second.Name, rconPassword2))
	expectInternal(t, resp, http.StatusServiceUnavailable, "about:blank")
	if resp.header.Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
	expectNoSecretLeak(t, h, resp, rconPassword1, rconPassword2)
}

// Concurrent calls of the same sidecar (a retry racing the first try) all succeed.
func TestRCONPasswordConcurrentStores(t *testing.T) {
	h := newInternalHarness(t)
	pod := createGameServerPod(t, "gs-rcon-par", testGameServerSA)
	token := podToken(t, testGameServerSA, pod, testAudience)
	codes := make(chan int, 6)
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() { codes <- h.storeRCON(token, rconBody(pod.Name, rconPassword1)).code })
	}
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusOK {
			t.Fatalf("concurrent store answered %d", code)
		}
	}
	if s, ok := getRCONSecret(t, pod.Name); !ok || string(s.Data[spawnpointv1alpha1.RCONSecretKey]) != rconPassword1 {
		t.Fatal("RCON Secret missing or wrong")
	}
}
