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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/gen"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/internalgen"
)

const (
	testGameServerSA = "agones-sdk"
	testAudience     = "spawnpoint-internal"
)

var (
	internalRouterOnce sync.Once
	internalRouter     routers.Router
)

func internalContractRouter(t *testing.T) routers.Router {
	t.Helper()
	internalRouterOnce.Do(func() {
		doc, err := LoadInternalContract()
		if err != nil {
			t.Fatal(err)
		}
		if internalRouter, err = legacy.NewRouter(doc); err != nil {
			t.Fatal(err)
		}
	})
	return internalRouter
}

type internalHarness struct {
	t      *testing.T
	server *InternalServer
	http   *httptest.Server
	logs   *logBuffer
}

func newInternalHarness(t *testing.T, opts ...func(*InternalServer)) *internalHarness {
	t.Helper()
	logs := &logBuffer{}
	s := &InternalServer{
		Client:         k8s,
		APIReader:      k8s,
		Namespace:      testNamespace,
		ServiceAccount: testGameServerSA,
		Audience:       testAudience,
		Reviewer:       KubeTokenReviewer{Client: k8s},
		Log:            logs.logger("internal"),
		Audit:          logs.logger("audit"),
	}
	for _, o := range opts {
		o(s)
	}
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return &internalHarness{t: t, server: s, http: ts, logs: logs}
}

// claim posts a claim with the bearer token and validates the answer against internal.yaml.
func (h *internalHarness) claim(token string, body string) *response {
	h.t.Helper()
	return h.request(http.MethodPost, "/internal/v1/tokens/claim", token, body)
}

func (h *internalHarness) request(method, path, token, body string) *response {
	h.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.http.URL+path, reader)
	if err != nil {
		h.t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	out := &response{code: resp.StatusCode, header: resp.Header, body: data}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/problem+json") {
		out.problem = &gen.Problem{}
		out.decode(h.t, out.problem)
		if int(out.problem.Status) != resp.StatusCode {
			h.t.Errorf("problem status %d, HTTP status %d", out.problem.Status, resp.StatusCode)
		}
	}
	// Contract validation (status documented, headers, body schema).
	if route, params, err := internalContractRouter(h.t).FindRoute(req); err == nil {
		vreq, _ := http.NewRequest(method, h.http.URL+path, bytes.NewReader([]byte(body)))
		input := &openapi3filter.ResponseValidationInput{
			RequestValidationInput: &openapi3filter.RequestValidationInput{Request: vreq, PathParams: params, Route: route},
			Status:                 out.code,
			Header:                 out.header,
			Options:                &openapi3filter.Options{IncludeResponseStatus: true, MultiError: true},
		}
		input.SetBodyBytes(data)
		if err := openapi3filter.ValidateResponse(context.Background(), input); err != nil {
			h.t.Errorf("%s %s: response %d violates internal.yaml: %v\nbody: %s", method, path, out.code, err, data)
		}
	}
	return out
}

func expectInternal(t *testing.T, resp *response, code int, problemType string) {
	t.Helper()
	if resp.code != code {
		t.Fatalf("status %d, want %d; body %s", resp.code, code, resp.body)
	}
	if problemType == "" {
		return
	}
	if resp.problem == nil {
		t.Fatalf("no problem body: %s", resp.body)
	}
	want := problemType
	if problemType != "about:blank" {
		want = ProblemTypeBase + problemType
	}
	if resp.problem.Type != want {
		t.Fatalf("problem type %q, want %q; body %s", resp.problem.Type, want, resp.body)
	}
}

// Fixtures: ServiceAccounts, GameServers with their pods as Agones creates them, pod-bound tokens.

func ensureServiceAccount(t *testing.T, name string) {
	t.Helper()
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}}
	if err := k8s.Create(ctx(), sa); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
}

// createGameServerPod creates a GameServer and its pod (same name, controller reference, the
// GameServer service account) and returns the pod.
func createGameServerPod(t *testing.T, name, serviceAccount string) *corev1.Pod {
	t.Helper()
	ensureServiceAccount(t, serviceAccount)
	gs := &agonesv1.GameServer{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: agonesv1.GameServerSpec{
			Container: "cs2",
			Template:  corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "cs2", Image: "cs2:test"}}}},
		},
		Status: agonesv1.GameServerStatus{State: agonesv1.GameServerStateScheduled},
	}
	if err := k8s.Create(ctx(), gs); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), gs) })
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: agonesv1.SchemeGroupVersion.String(), Kind: "GameServer", Name: gs.Name, UID: gs.UID,
				Controller: new(true), BlockOwnerDeletion: new(true),
			}},
		},
		Spec: corev1.PodSpec{
			ServiceAccountName: serviceAccount,
			Containers:         []corev1.Container{{Name: "cs2", Image: "cs2:test"}},
		},
	}
	if err := k8s.Create(ctx(), pod); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), pod) })
	return pod
}

// podToken requests a token of the pod's ServiceAccount, bound to the pod (like the projected
// volume), for the audience. A nil pod gives an unbound token of serviceAccount.
func podToken(t *testing.T, serviceAccount string, pod *corev1.Pod, audience string) string {
	t.Helper()
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: serviceAccount, Namespace: testNamespace}}
	tr := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
		Audiences: []string{audience}, ExpirationSeconds: new(int64(600)),
	}}
	if pod != nil {
		tr.Spec.BoundObjectRef = &authenticationv1.BoundObjectReference{Kind: "Pod", APIVersion: "v1", Name: pod.Name, UID: pod.UID}
	}
	if err := k8s.SubResource("token").Create(ctx(), sa, tr); err != nil {
		t.Fatal(err)
	}
	return tr.Status.Token
}

// createPoolAccount creates a SteamServerAccount with its token Secret in the given phase.
func createPoolAccount(t *testing.T, name, token string, phase spawnpointv1alpha1.SteamAccountPhase, assignedTo string) *spawnpointv1alpha1.SteamServerAccount {
	t.Helper()
	a := &spawnpointv1alpha1.SteamServerAccount{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec:       spawnpointv1alpha1.SteamServerAccountSpec{AppID: 730, Memo: spawnpointv1alpha1.SteamAccountMemo(testNamespace, name)},
	}
	if err := k8s.Create(ctx(), a); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), a) })
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: spawnpointv1alpha1.SteamTokenSecretName(name), Namespace: testNamespace,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: spawnpointv1alpha1.GroupVersion.String(),
				Kind: "SteamServerAccount", Name: name, UID: a.UID, Controller: new(true)}}},
		Data: map[string][]byte{spawnpointv1alpha1.SteamTokenSecretKey: []byte(token)},
	}
	if err := k8s.Create(ctx(), secret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), secret) })
	a.Status = spawnpointv1alpha1.SteamServerAccountStatus{
		Phase: phase, SteamID: "8556839292" + name[len(name)-4:], TokenSecretRef: secret.Name, AssignedTo: assignedTo,
		Conditions: []metav1.Condition{{Type: spawnpointv1alpha1.SteamAccountConditionTokenReady, Status: metav1.ConditionTrue,
			Reason: "TokenValid", LastTransitionTime: metav1.Now()}},
	}
	if err := k8s.Status().Update(ctx(), a); err != nil {
		t.Fatal(err)
	}
	return a
}

func getAccount(t *testing.T, name string) *spawnpointv1alpha1.SteamServerAccount {
	t.Helper()
	a := &spawnpointv1alpha1.SteamServerAccount{}
	if err := k8s.Get(ctx(), client.ObjectKey{Namespace: testNamespace, Name: name}, a); err != nil {
		t.Fatal(err)
	}
	return a
}

// cleanPool removes all accounts of earlier tests (claims list the whole namespace).
func cleanPool(t *testing.T) {
	t.Helper()
	if err := k8s.DeleteAllOf(ctx(), &spawnpointv1alpha1.SteamServerAccount{}, client.InNamespace(testNamespace)); err != nil {
		t.Fatal(err)
	}
}

func claimBody(gs string) string { return fmt.Sprintf(`{"gameServer":%q}`, gs) }

func TestInternalProblemTypesMatchTheContract(t *testing.T) {
	data, err := os.ReadFile("../../api/openapi/internal.yaml")
	if err != nil {
		t.Fatal(err)
	}
	inContract := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?:\.\.\./|problems/)([a-z][a-z-]+)`).FindAllStringSubmatch(string(data), -1) {
		inContract[m[1]] = true
	}
	ours := map[string]bool{ptGameServerMismatch.name: true, ptTokenPoolExhausted.name: true, ptRCONPasswordConflict.name: true}
	if len(inContract) != len(ours) {
		t.Fatalf("contract problem types %v, implemented %v", inContract, ours)
	}
	for name := range inContract {
		if !ours[name] {
			t.Errorf("problem type %s of internal.yaml is not implemented", name)
		}
	}
}

func TestClaimAuthentication(t *testing.T) {
	cleanPool(t)
	h := newInternalHarness(t)
	pod := createGameServerPod(t, "gs-auth", testGameServerSA)
	createPoolAccount(t, "gslt-730-0101", "TOKENAUTH", spawnpointv1alpha1.SteamAccountPhaseFree, "")

	resp := h.claim("", claimBody(pod.Name))
	expectInternal(t, resp, http.StatusUnauthorized, "about:blank")
	if !strings.HasPrefix(resp.header.Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("WWW-Authenticate %q", resp.header.Get("WWW-Authenticate"))
	}
	expectInternal(t, h.claim("garbage", claimBody(pod.Name)), http.StatusUnauthorized, "about:blank")
	expectInternal(t, h.claim(podToken(t, testGameServerSA, pod, "kubernetes"), claimBody(pod.Name)),
		http.StatusUnauthorized, "about:blank")

	other := createGameServerPod(t, "gs-other-sa", "default")
	expectInternal(t, h.claim(podToken(t, "default", other, testAudience), claimBody(other.Name)),
		http.StatusForbidden, "about:blank")
	expectInternal(t, h.claim(podToken(t, testGameServerSA, nil, testAudience), claimBody(pod.Name)),
		http.StatusForbidden, "about:blank")

	token := podToken(t, testGameServerSA, pod, testAudience)
	resp = h.claim(token, claimBody("gs-someone-else"))
	expectInternal(t, resp, http.StatusForbidden, ptGameServerMismatch.name)

	if got := getAccount(t, "gslt-730-0101"); got.Status.AssignedTo != "" {
		t.Fatalf("a rejected claim assigned the account to %q", got.Status.AssignedTo)
	}

	t.Log("a pod that is not a GameServer's pod")
	ensureServiceAccount(t, testGameServerSA)
	stray := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "stray", Namespace: testNamespace},
		Spec:       corev1.PodSpec{ServiceAccountName: testGameServerSA, Containers: []corev1.Container{{Name: "c", Image: "x:1"}}},
	}
	if err := k8s.Create(ctx(), stray); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), stray) })
	expectInternal(t, h.claim(podToken(t, testGameServerSA, stray, testAudience), claimBody("stray")),
		http.StatusForbidden, "about:blank")

	t.Log("a deleted pod: its bound token no longer authenticates")
	gone := createGameServerPod(t, "gs-gone", testGameServerSA)
	goneToken := podToken(t, testGameServerSA, gone, testAudience)
	if err := k8s.Delete(ctx(), gone, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	resp = h.claim(goneToken, claimBody(gone.Name))
	if resp.code != http.StatusUnauthorized && resp.code != http.StatusForbidden {
		t.Fatalf("claim of a deleted pod: %d %s", resp.code, resp.body)
	}
}

func TestClaimRequestValidation(t *testing.T) {
	cleanPool(t)
	h := newInternalHarness(t)
	pod := createGameServerPod(t, "gs-validate", testGameServerSA)
	token := podToken(t, testGameServerSA, pod, testAudience)
	for name, body := range map[string]string{
		"not json":      `{`,
		"missing":       `{}`,
		"extra":         `{"gameServer":"gs-validate","x":1}`,
		"invalid name":  `{"gameServer":"GS_Upper"}`,
		"no body":       ``,
		"wrong type":    `{"gameServer":42}`,
		"empty name":    `{"gameServer":""}`,
		"array instead": `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			expectInternal(t, h.claim(token, body), http.StatusBadRequest, "about:blank")
		})
	}
	expectInternal(t, h.request(http.MethodGet, "/internal/v1/tokens/claim", token, ""), http.StatusMethodNotAllowed, "about:blank")
	expectInternal(t, h.request(http.MethodPost, "/v1/leases", token, `{}`), http.StatusNotFound, "about:blank")
}

func TestClaimAssignsAndIsIdempotent(t *testing.T) {
	cleanPool(t)
	h := newInternalHarness(t)
	pod := createGameServerPod(t, "gs-claim", testGameServerSA)
	token := podToken(t, testGameServerSA, pod, testAudience)

	t.Log("an empty pool")
	resp := h.claim(token, claimBody(pod.Name))
	expectInternal(t, resp, http.StatusServiceUnavailable, ptTokenPoolExhausted.name)
	if resp.header.Get("Retry-After") != "10" {
		t.Fatalf("Retry-After %q", resp.header.Get("Retry-After"))
	}

	createPoolAccount(t, "gslt-730-0203", "TOKEN0203", spawnpointv1alpha1.SteamAccountPhaseFree, "")
	createPoolAccount(t, "gslt-730-0202", "TOKEN0202", spawnpointv1alpha1.SteamAccountPhaseFree, "")
	createPoolAccount(t, "gslt-730-0201", "TOKEN0201", spawnpointv1alpha1.SteamAccountPhaseAssigned, "gs-elsewhere")
	notReady := createPoolAccount(t, "gslt-730-0200", "TOKEN0200", spawnpointv1alpha1.SteamAccountPhaseFree, "")
	notReady.Status.Conditions[0].Status = metav1.ConditionFalse
	if err := k8s.Status().Update(ctx(), notReady); err != nil {
		t.Fatal(err)
	}

	resp = h.claim(token, claimBody(pod.Name))
	expectInternal(t, resp, http.StatusOK, "")
	var got internalgen.ClaimResponse
	resp.decode(t, &got)
	other := map[string]string{"gslt-730-0202": "gslt-730-0203", "gslt-730-0203": "gslt-730-0202"}[got.Account]
	if other == "" || got.Token != "TOKEN"+strings.TrimPrefix(got.Account, "gslt-730-") || got.AppId != 730 || got.GameServer != pod.Name {
		t.Fatalf("claim %+v", got)
	}
	if resp.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control %q", resp.header.Get("Cache-Control"))
	}
	a := getAccount(t, got.Account)
	if a.Status.Phase != spawnpointv1alpha1.SteamAccountPhaseAssigned || a.Status.AssignedTo != pod.Name || a.Status.AssignedAt == nil {
		t.Fatalf("account status %+v", a.Status)
	}

	t.Log("a repeated claim returns the same account")
	resp = h.claim(podToken(t, testGameServerSA, pod, testAudience), claimBody(pod.Name))
	expectInternal(t, resp, http.StatusOK, "")
	var again internalgen.ClaimResponse
	resp.decode(t, &again)
	if again != got {
		t.Fatalf("repeated claim %+v, first %+v", again, got)
	}
	if free := getAccount(t, other); free.Status.Phase != spawnpointv1alpha1.SteamAccountPhaseFree {
		t.Fatal("a repeated claim took a second account")
	}

	text := h.logs.text()
	if strings.Contains(text, got.Token) {
		t.Fatalf("the token was logged:\n%s", text)
	}
	if !strings.Contains(text, "Token claimed") || !strings.Contains(text, got.Account) {
		t.Fatalf("no audit line:\n%s", text)
	}

	t.Log("the GameServer is gone")
	gs := &agonesv1.GameServer{}
	if err := k8s.Get(ctx(), client.ObjectKey{Namespace: testNamespace, Name: pod.Name}, gs); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(ctx(), gs); err != nil {
		t.Fatal(err)
	}
	expectInternal(t, h.claim(token, claimBody(pod.Name)), http.StatusNotFound, "about:blank")
}

// Parallel claims of many GameServers never hand one account to two of them (spec §15).
func TestParallelClaims(t *testing.T) {
	cleanPool(t)
	h := newInternalHarness(t)
	const servers, accounts = 12, 7
	for i := range accounts {
		createPoolAccount(t, fmt.Sprintf("gslt-730-03%02d", i), fmt.Sprintf("TOKEN03%02d", i), spawnpointv1alpha1.SteamAccountPhaseFree, "")
	}
	type result struct {
		gs   string
		code int
		resp internalgen.ClaimResponse
	}
	tokens := make([]string, 0, servers)
	names := make([]string, 0, servers)
	for i := range servers {
		pod := createGameServerPod(t, fmt.Sprintf("gs-par-%02d", i), testGameServerSA)
		names = append(names, pod.Name)
		tokens = append(tokens, podToken(t, testGameServerSA, pod, testAudience))
	}
	results := make(chan result, servers*2)
	var wg sync.WaitGroup
	// Every GameServer claims twice at the same time (an init container retry racing its first try).
	for i := range servers {
		for range 2 {
			wg.Go(func() {
				resp := h.claim(tokens[i], claimBody(names[i]))
				r := result{gs: names[i], code: resp.code}
				if resp.code == http.StatusOK {
					resp.decode(t, &r.resp)
				}
				results <- r
			})
		}
	}
	wg.Wait()
	close(results)

	owner := map[string]string{}
	granted := map[string]bool{}
	for r := range results {
		switch r.code {
		case http.StatusOK:
			if prev, ok := owner[r.resp.Account]; ok && prev != r.gs {
				t.Fatalf("account %s handed to %s and %s", r.resp.Account, prev, r.gs)
			}
			owner[r.resp.Account] = r.gs
			granted[r.gs] = true
			if r.resp.Token != "TOKEN"+strings.TrimPrefix(r.resp.Account, "gslt-730-") {
				t.Fatalf("token of %s does not match", r.resp.Account)
			}
		case http.StatusServiceUnavailable:
		default:
			t.Fatalf("claim of %s: %d", r.gs, r.code)
		}
	}
	list := &spawnpointv1alpha1.SteamServerAccountList{}
	if err := k8s.List(ctx(), list, client.InNamespace(testNamespace)); err != nil {
		t.Fatal(err)
	}
	assigned := 0
	for _, a := range list.Items {
		if a.Status.AssignedTo == "" {
			continue
		}
		assigned++
		if o, ok := owner[a.Name]; ok && o != a.Status.AssignedTo {
			t.Fatalf("account %s answered to %s but assigned to %s", a.Name, o, a.Status.AssignedTo)
		}
	}
	if len(granted) == 0 || assigned < len(granted) || assigned > accounts {
		t.Fatalf("granted %d GameServers, %d accounts assigned", len(granted), assigned)
	}
	if len(granted) < accounts && assigned < accounts {
		t.Fatalf("free accounts left (%d assigned) while GameServers got 503", assigned)
	}
}

type failingReviewer struct{}

func (failingReviewer) Review(context.Context, string, []string) (*authenticationv1.TokenReviewStatus, error) {
	return nil, errors.New("apiserver down")
}

func TestClaimTokenReviewUnavailable(t *testing.T) {
	h := newInternalHarness(t, func(s *InternalServer) { s.Reviewer = failingReviewer{} })
	resp := h.claim("some-token", claimBody("gs-x"))
	expectInternal(t, resp, http.StatusServiceUnavailable, "about:blank")
	if resp.header.Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
}

// TestPodOfAnEarlierGameServer: a pod whose controller reference names a GameServer that has been
// replaced by a new one of the same name (other UID) may neither claim a token nor store an RCON
// password for the new GameServer.
func TestPodOfAnEarlierGameServer(t *testing.T) {
	cleanPool(t)
	h := newInternalHarness(t)
	pod := createGameServerPod(t, "gs-replaced", testGameServerSA)
	createPoolAccount(t, "gslt-730-0201", "TOKENREPLACED", spawnpointv1alpha1.SteamAccountPhaseFree, "")
	token := podToken(t, testGameServerSA, pod, testAudience)

	earlier := &agonesv1.GameServer{}
	if err := k8s.Get(ctx(), client.ObjectKey{Namespace: testNamespace, Name: pod.Name}, earlier); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(ctx(), earlier); err != nil {
		t.Fatal(err)
	}
	replacement := &agonesv1.GameServer{
		ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: testNamespace},
		Spec:       earlier.Spec,
		Status:     agonesv1.GameServerStatus{State: agonesv1.GameServerStateScheduled},
	}
	if err := k8s.Create(ctx(), replacement); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), replacement) })
	if replacement.UID == earlier.UID {
		t.Fatal("same UID")
	}

	expectInternal(t, h.claim(token, claimBody(pod.Name)), http.StatusForbidden, "about:blank")
	if got := getAccount(t, "gslt-730-0201"); got.Status.AssignedTo != "" {
		t.Fatalf("the pod of the earlier GameServer got the account for the new one")
	}
	expectInternal(t, h.storeRCON(token, rconBody(pod.Name, "pwOfTheEarlierPod1234")), http.StatusForbidden, "about:blank")
	if _, ok := getRCONSecret(t, pod.Name); ok {
		t.Fatal("the pod of the earlier GameServer stored the new GameServer's RCON password")
	}
}

// audienceReviewer authenticates every token as the pod's game server ServiceAccount, but with the
// given status.audiences.
type audienceReviewer struct {
	pod       *corev1.Pod
	audiences []string
}

func (r audienceReviewer) Review(context.Context, string, []string) (*authenticationv1.TokenReviewStatus, error) {
	return &authenticationv1.TokenReviewStatus{
		Authenticated: true,
		Audiences:     r.audiences,
		User: authenticationv1.UserInfo{
			Username: "system:serviceaccount:" + testNamespace + ":" + testGameServerSA,
			Extra: map[string]authenticationv1.ExtraValue{
				extraPodName: {r.pod.Name},
				extraPodUID:  {string(r.pod.UID)},
			},
		},
	}, nil
}

// TestClaimRequiresTheReviewedAudience: a TokenReview that authenticates the token but does not
// confirm the configured audience (empty or other audiences) is 401.
func TestClaimRequiresTheReviewedAudience(t *testing.T) {
	cleanPool(t)
	pod := createGameServerPod(t, "gs-audience", testGameServerSA)
	createPoolAccount(t, "gslt-730-0301", "TOKENAUDIENCE", spawnpointv1alpha1.SteamAccountPhaseFree, "")
	for _, audiences := range [][]string{nil, {"kubernetes"}} {
		h := newInternalHarness(t, func(s *InternalServer) { s.Reviewer = audienceReviewer{pod: pod, audiences: audiences} })
		expectInternal(t, h.claim("any-token", claimBody(pod.Name)), http.StatusUnauthorized, "about:blank")
	}
	if got := getAccount(t, "gslt-730-0301"); got.Status.AssignedTo != "" {
		t.Fatalf("a token without the audience got the account")
	}
	// With the audience confirmed the same review is accepted.
	h := newInternalHarness(t, func(s *InternalServer) { s.Reviewer = audienceReviewer{pod: pod, audiences: []string{testAudience}} })
	expectInternal(t, h.claim("any-token", claimBody(pod.Name)), http.StatusOK, "")
}
